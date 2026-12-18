package redact

import (
	"regexp"
	"strconv"
	"strings"
)

// Transcript text is redacted before it is written to SQLite (or, later, sent
// to the stenographer) and clipped to small sizes. Redaction is pattern based
// and deliberately over-eager: a false positive costs a few characters of
// context, a false negative leaks a credential into the head's database.

const Redacted = "[REDACTED]"

var (
	privateKeyBlock = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----[\s\S]*?(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|$)`)
	authHeader      = regexp.MustCompile(`(?i)(\b(?:proxy-)?authorization\b["']?\s*[:=]\s*["']?)(?:(?:bearer|basic|token|digest)\s+)?[^\s"',;]+`)
	bearerToken     = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{12,}`)
	// NAME_TOKEN=value, api_key: value, "secret": "value", --password value.
	secretAssign = regexp.MustCompile(`(?i)(\b(?:[A-Z0-9]+[_.-])*(?:TOKEN|KEY|SECRET|PASSWORD|PASSWD|CREDENTIALS?|AUTH)\b["']?\s*(?:=|:)\s*)("[^"\n]*"|'[^'\n]*'|[^\s"',;&|)]+)`)
	secretFlag   = regexp.MustCompile(`(?i)(--(?:[a-z0-9-]*-)?(?:token|password|passwd|secret|api-key|key)(?:=|\s+))("[^"\n]*"|'[^'\n]*'|[^\s"']+)`)
	urlPassword  = regexp.MustCompile(`([a-z][a-z0-9+.-]*://[^/\s:@]+:)[^@\s/]+@`)
	keyPatterns  = regexp.MustCompile(strings.Join([]string{
		`\bsk-[A-Za-z0-9_-]{16,}`,                                         // OpenAI / Anthropic style
		`\bgh[pousr]_[A-Za-z0-9]{30,}`,                                    // GitHub
		`\bgithub_pat_[A-Za-z0-9_]{20,}`,                                  // GitHub fine-grained
		`\bglpat-[A-Za-z0-9_-]{20,}`,                                      // GitLab
		`\bxox[abposr]-[A-Za-z0-9-]{10,}`,                                 // Slack
		`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`,                                   // AWS access key id
		`\bAIza[0-9A-Za-z_-]{35}`,                                         // Google API key
		`\bhf_[A-Za-z0-9]{30,}`,                                           // Hugging Face
		`\bnpm_[A-Za-z0-9]{36}`,                                           // npm
		`\b(?:sk|rk|pk)_(?:live|test)_[A-Za-z0-9]{16,}`,                   // Stripe
		`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`, // JWT
	}, "|"))
)

// RedactSecrets replaces secret-looking substrings with [REDACTED].
func RedactSecrets(s string) string {
	if s == "" {
		return s
	}
	s = privateKeyBlock.ReplaceAllString(s, "[REDACTED PRIVATE KEY]")
	s = authHeader.ReplaceAllString(s, "${1}"+Redacted)
	s = bearerToken.ReplaceAllString(s, "Bearer "+Redacted)
	s = secretAssign.ReplaceAllStringFunc(s, func(m string) string {
		sub := secretAssign.FindStringSubmatch(m)
		if sub[2] == Redacted || strings.Trim(sub[2], `"'`) == "" || strings.HasPrefix(sub[2], "$") || strings.HasPrefix(sub[2], `"$`) {
			return m // already redacted, empty, or a variable reference
		}
		return sub[1] + Redacted
	})
	s = secretFlag.ReplaceAllString(s, "${1}"+Redacted)
	s = urlPassword.ReplaceAllString(s, "${1}"+Redacted+"@")
	s = keyPatterns.ReplaceAllString(s, Redacted)
	return s
}

// ClipHeadTail limits s to about n bytes, keeping its start and end (where
// commands and errors carry the most information), cut at rune boundaries.
func ClipHeadTail(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	marker := " … [" + strconv.Itoa(len(s)-n) + " bytes clipped] … "
	keep := n - len(marker)
	if keep < 8 {
		return ClipHead(s, n)
	}
	head := keep * 2 / 3
	tail := keep - head
	for head > 0 && !IsRuneStart(s[head]) {
		head--
	}
	start := len(s) - tail
	for start < len(s) && !IsRuneStart(s[start]) {
		start++
	}
	return s[:head] + marker + s[start:]
}

// ClipHead keeps the first n bytes of s, cut at a rune boundary.
func ClipHead(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !IsRuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Clip sizes from the spec.
const (
	ClipPrompt  = 4 << 10
	ClipCommand = 1 << 10
	ClipSummary = 4 << 10
	ClipError   = 1 << 10
	ClipTarget  = 1 << 10
)

func IsRuneStart(b byte) bool { return b&0xC0 != 0x80 }
