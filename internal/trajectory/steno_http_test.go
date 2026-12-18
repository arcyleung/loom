package trajectory_test

import (
	"loom/internal/trajectory"
	"net/http"
	"strings"
	"testing"
)

func TestStenoHTTPAndMCP(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = false
	code, body := doJSON(t, h, http.MethodGet, "/api/v1/steno/status", "")
	st, _ := body["status"].(map[string]any)
	if code != 200 || st["enabled"] != false || st["state"] != "disabled" {
		t.Fatalf("disabled status: %d %v", code, body)
	}
	out := callTool(t, h, "transcribe_now", map[string]any{"agent_id": "agent-1"})
	if out["isError"] != true || !strings.Contains(mustJSON(out), "not available") {
		t.Fatalf("transcribe_now while disabled: %s", mustJSON(out))
	}
	llm := trajectory.NewFakeLLM(t)
	steno, err := trajectory.NewStenographer(s.Events, trajectory.StenoOptions{Backend: "chat", Host: llm.Srv.URL + "/v1", Key: trajectory.TestStenoKey, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	s.Steno = steno
	out = callTool(t, h, "steno_status", map[string]any{})
	if !strings.Contains(mustJSON(out), `"state":"idle"`) || strings.Contains(mustJSON(out), llm.Srv.URL) {
		t.Fatalf("steno_status = %s", mustJSON(out))
	}
	out = callTool(t, h, "transcribe_now", map[string]any{"agent_id": "agent-0123"})
	if out["isError"] == true || !strings.Contains(mustJSON(out), "nothing to transcribe") {
		t.Fatalf("transcribe_now = %s", mustJSON(out))
	}
	if code, _ := doJSON(t, h, http.MethodPost, "/api/v1/steno/transcribe", `{"agent_id":"nope"}`); code != 400 {
		t.Fatalf("bad agent id: %d", code)
	}
	s.MCP.ReadOnly = true
	_, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, bearer)
	if list := mustJSON(resp.Result); strings.Contains(list, `"transcribe_now"`) || !strings.Contains(list, `"steno_status"`) {
		t.Fatal("transcribe_now must be a write tool, steno_status a read tool")
	}
}

func TestStenoBacklogHTTP(t *testing.T) {
	s, h := liveLayoutServer(t)
	if code, body := doJSON(t, h, http.MethodPost, "/api/v1/steno/backlog", `{}`); code != 400 || !strings.Contains(mustJSON(body), "not available") {
		t.Fatalf("without a stenographer: %d %v", code, body)
	}
	llm := trajectory.NewFakeLLM(t)
	steno, err := trajectory.NewStenographer(s.Events, trajectory.StenoOptions{Backend: "chat", Host: llm.Srv.URL + "/v1", Key: trajectory.TestStenoKey, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	s.Steno = steno
	code, body := doJSON(t, h, http.MethodPost, "/api/v1/steno/backlog", `{}`)
	if code != 202 || body["turns"] != float64(0) || !strings.Contains(mustJSON(body), "nothing to start") {
		t.Fatalf("empty backlog: %d %v", code, body)
	}
	if code, _ := doJSON(t, h, http.MethodGet, "/api/v1/steno/backlog", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", code)
	}
}
