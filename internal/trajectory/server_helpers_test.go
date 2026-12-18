package trajectory_test

import (
	"context"
	"encoding/json"
	"loom/internal/fleet"
	"loom/internal/server"
	"loom/internal/trajectory"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Copies of the server package's HTTP/MCP test helpers, for the integration
// tests in this external test package (test helpers cannot be imported
// across packages). jsonrpcResponse/jsonrpcError mirror the server's wire
// types for decoding responses.

type jsonrpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type captureRunner struct{ screens map[string]string }

var captureCmd = regexp.MustCompile(`printf '(LOOMCAP[0-9a-f]+\|\d+)\\n'; tmux -S '[^']*' capture-pane -p -J -S -\d+ -t '(%\d+)'`)

func (r captureRunner) Run(_ context.Context, _ fleet.Site, cmd string) ([]byte, error) {
	var b strings.Builder
	for _, m := range captureCmd.FindAllStringSubmatch(cmd, -1) {
		b.WriteString(m[1] + "\n" + r.screens[m[2]] + "\n\n\n")
	}
	return []byte(b.String()), nil
}

const liveSock = "/tmp/tmux-1000/default"

var bearer = map[string]string{"Authorization": "Bearer test-token"}

func testServer(t *testing.T) (*server.Server, http.Handler) {
	t.Helper()
	t.Setenv("LOOM_TOKEN", "test-token")
	m := &fleet.Manager{States: map[string]*fleet.SiteState{}}
	s, err := server.NewServer(m, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, s.Handler()
}

func liveLayoutServer(t *testing.T) (*server.Server, http.Handler) {
	t.Helper()
	s, _ := testServer(t)
	now := time.Now().UTC()
	site := func(port, cwd, title, agent string) *fleet.SiteState {
		id := "bmc-" + port
		pane := fleet.Pane{Socket: liveSock, SessionID: "$0", SessionName: "0", WindowID: "@0", PaneID: map[string]string{"40002": "%0", "40003": "%2", "40004": "%0"}[port], Agent: agent, CurrentCommand: agent, CWD: cwd, Title: title}
		return &fleet.SiteState{Site: fleet.Site{ID: id, Name: id, Host: "203.0.113.10", User: "bmc", Port: 40000 + int(port[4]-'0')}, Status: "healthy", LastScan: now,
			Discovery: fleet.Discovery{Sockets: []string{liveSock}, Panes: []fleet.Pane{pane}},
			Activity:  map[string]fleet.PaneActivity{fleet.ActivityKey(liveSock, pane.PaneID): {State: fleet.ActivityIdle, Since: now.Add(-3 * time.Minute)}}}
	}
	s.Manager = &fleet.Manager{DisableFwd: true, Runner: captureRunner{screens: map[string]string{
		"%2": "● Loaded the SDXL base 1.0 checkpoint\n  torch.float16 VAE patched; serving on :7860",
		"%0": "› running iperf3 between nodes",
	}}, States: map[string]*fleet.SiteState{
		"bmc-40002": site("40002", "/shared_workspace_mfs/arthur/network-tests", "", "codex"),
		"bmc-40003": site("40003", "/shared_workspace_mfs/arthur/sdxl", "SDXL inference server deployment", "claude"),
		"bmc-40004": site("40004", "/shared_workspace_mfs/slurm", "", "codex"),
	}}
	l, err := trajectory.OpenEventLog("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s.Events = l
	return s, s.Handler()
}

func mcpPost(t *testing.T, h http.Handler, body string, header map[string]string) (*httptest.ResponseRecorder, jsonrpcResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp jsonrpcResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec, resp
}

func callTool(t *testing.T, h http.Handler, name string, args any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	rec, resp := mcpPost(t, h, string(b), bearer)
	if rec.Code != 200 || resp.Error != nil {
		t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
	}
	return resp.Result.(map[string]any)
}

func doJSON(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
