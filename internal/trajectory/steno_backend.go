package trajectory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"loom/internal/redact"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Stenographer backends. Both send the same strict JSON schema; neither puts
// the API key on a command line or in a log.

// codexBackend runs `codex exec` against the stenographer endpoint through a
// custom model provider (codex's built-in openai provider does not work
// with it), with a private CODEX_HOME so it never touches the Notes chat's
// or the user's Codex config. The key reaches codex only through the
// LOOM_STENOGRAPHER_KEY environment variable (provider env_key).
type codexBackend struct {
	path, host, key, model string
	websocket              bool
}

func (b *codexBackend) name() string { return "codex" }

// maxCodexArgPrompt keeps the prompt argument well below Linux's 128 KiB
// per-argument limit; longer prompts go through stdin ("-").
const maxCodexArgPrompt = 96 << 10

// codexEnvAllow lists the environment variables codex inherits (network,
// proxy and CA settings); everything else, including LOOM_TOKEN and other
// credentials, is withheld.
var codexEnvAllow = map[string]bool{
	"PATH": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TZ": true, "TMPDIR": true, "USER": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "NODE_EXTRA_CA_CERTS": true, "CODEX_CA_CERTIFICATE": true, "REQUESTS_CA_BUNDLE": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
}

// tomlString quotes s as a TOML basic string for a codex -c override.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// codexArgs builds the codex exec command line (without the program name).
func (b *codexBackend) codexArgs(schemaPath, outPath, prompt string) []string {
	args := []string{"exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only",
		"-c", "model_provider=steno",
		"-c", "model_providers.steno.name=steno",
		"-c", "model_providers.steno.base_url=" + tomlString(b.host),
		"-c", "model_providers.steno.env_key=LOOM_STENOGRAPHER_KEY",
		"-c", "model_providers.steno.wire_api=responses",
		"-c", "model_providers.steno.supports_websockets=" + strconv.FormatBool(b.websocket),
		"--model", b.model, "--output-schema", schemaPath, "-o", outPath}
	if len(prompt) > maxCodexArgPrompt {
		return append(args, "-")
	}
	return append(args, prompt)
}

func (b *codexBackend) complete(ctx context.Context, req stenoRequest) (stenoReply, error) {
	var reply stenoReply
	dir, err := os.MkdirTemp("", "loom-steno-")
	if err != nil {
		return reply, err
	}
	defer os.RemoveAll(dir)
	home, work := filepath.Join(dir, "codex-home"), filepath.Join(dir, "work")
	for _, d := range []string{home, work} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return reply, err
		}
	}
	schemaPath, outPath := filepath.Join(dir, "schema.json"), filepath.Join(dir, "out.json")
	schema, _ := json.Marshal(stenoOutputSchema())
	if err := os.WriteFile(schemaPath, schema, 0o600); err != nil {
		return reply, err
	}
	prompt := req.System + "\n\n" + req.User
	cmd := exec.CommandContext(ctx, b.path, b.codexArgs(schemaPath, outPath, prompt)...)
	if len(prompt) > maxCodexArgPrompt {
		cmd.Stdin = strings.NewReader(prompt)
	}
	// An empty working directory: codex has nothing of the head's to read.
	cmd.Dir = work
	env := []string{"CODEX_HOME=" + home, "HOME=" + dir, "LOOM_STENOGRAPHER_KEY=" + b.key}
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && codexEnvAllow[k] {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	out, runErr := cmd.CombinedOutput()
	reply.TokensUsed = parseCodexTokens(out)
	if runErr != nil {
		return reply, fmt.Errorf("codex exec: %v: %s", runErr, redact.ClipHeadTail(RedactCredentials(strings.TrimSpace(string(out)), b.key, b.host), 600))
	}
	content, err := os.ReadFile(outPath)
	if err != nil {
		return reply, fmt.Errorf("codex exec wrote no output: %s", redact.ClipHeadTail(RedactCredentials(strings.TrimSpace(string(out)), b.key, b.host), 600))
	}
	reply.Content = content
	return reply, nil
}

var codexTokensRe = regexp.MustCompile(`(?i)tokens used\s*:?\s*([0-9][0-9,_]*)?`)

// parseCodexTokens reads codex's "tokens used" report: the number is on the
// same line or on the next non-empty one, e.g. "tokens used\n10,331". The
// last report wins.
func parseCodexTokens(out []byte) int64 {
	lines := strings.Split(string(out), "\n")
	var n int64
	for i, line := range lines {
		m := codexTokensRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		num := m[1]
		if num == "" {
			for _, next := range lines[i+1:] {
				if next = strings.TrimSpace(next); next != "" {
					num = leadingNumber(next)
					break
				}
			}
		}
		if v, err := strconv.ParseInt(strings.NewReplacer(",", "", "_", "").Replace(num), 10, 64); err == nil {
			n = v
		}
	}
	return n
}

func leadingNumber(s string) string {
	end := 0
	for end < len(s) && (s[end] >= '0' && s[end] <= '9' || s[end] == ',' || s[end] == '_') {
		end++
	}
	return s[:end]
}

// chatBackend calls POST {host}/chat/completions with a strict json_schema
// response_format and reads usage for the budget.
type chatBackend struct {
	host, key, model string
	client           *http.Client
	// schemaName/schema override the strict output schema (default: the
	// stenographer's).
	schemaName string
	schema     map[string]any
}

func (b *chatBackend) name() string { return "chat" }

// chatRequestBody is the request sent to /chat/completions.
func (b *chatBackend) chatRequestBody(req stenoRequest) map[string]any {
	return map[string]any{
		"model": b.model,
		"messages": []map[string]string{
			{"role": "system", "content": req.System},
			{"role": "user", "content": req.User},
		},
		"response_format": map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   b.schemaNameOr(),
				"strict": true,
				"schema": b.schemaOr(),
			},
		},
	}
}

func (b *chatBackend) schemaNameOr() string {
	if b.schemaName != "" {
		return b.schemaName
	}
	return "loom_stenographer"
}

func (b *chatBackend) schemaOr() map[string]any {
	if b.schema != nil {
		return b.schema
	}
	return stenoOutputSchema()
}

func (b *chatBackend) complete(ctx context.Context, req stenoRequest) (stenoReply, error) {
	var reply stenoReply
	body, err := json.Marshal(b.chatRequestBody(req))
	if err != nil {
		return reply, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(b.host, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return reply, fmt.Errorf("chat request: %s", RedactCredentials(err.Error(), b.key, b.host))
	}
	hreq.Header.Set("Content-Type", "application/json")
	if b.key != "" {
		hreq.Header.Set("Authorization", "Bearer "+b.key)
	}
	resp, err := b.client.Do(hreq)
	if err != nil {
		return reply, fmt.Errorf("chat request: %s", RedactCredentials(err.Error(), b.key, b.host))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return reply, fmt.Errorf("chat response: %v", err)
	}
	var cr struct {
		Choices []struct {
			Message struct {
				Content any    `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(data, &cr)
	reply.TokensIn, reply.TokensOut, reply.TokensUsed = cr.Usage.PromptTokens, cr.Usage.CompletionTokens, cr.Usage.TotalTokens
	if resp.StatusCode != http.StatusOK {
		return reply, fmt.Errorf("chat completions: HTTP %d: %s", resp.StatusCode, redact.ClipHeadTail(RedactCredentials(strings.TrimSpace(string(data)), b.key, b.host), 600))
	}
	if len(cr.Choices) == 0 {
		return reply, fmt.Errorf("chat completions: no choices in reply")
	}
	msg := cr.Choices[0].Message
	if msg.Refusal != "" {
		return reply, fmt.Errorf("chat completions: model refused: %s", redact.ClipHeadTail(msg.Refusal, 300))
	}
	switch c := msg.Content.(type) {
	case string:
		reply.Content = []byte(c)
	case []any: // content parts
		var sb strings.Builder
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					sb.WriteString(t)
				}
			}
		}
		reply.Content = []byte(sb.String())
	}
	if len(bytes.TrimSpace(reply.Content)) == 0 {
		return reply, fmt.Errorf("chat completions: empty reply (finish_reason %q)", cr.Choices[0].FinishReason)
	}
	return reply, nil
}
