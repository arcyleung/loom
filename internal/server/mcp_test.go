package server

import (
	"context"
	"encoding/json"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/trajectory"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// captureRunner answers Loom's capture-pane scripts with canned screens.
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

// liveLayoutServer mirrors the real deployment: codex on 40002, claude on
// 40003 (sdxl), codex on 40004 (slurm).
func liveLayoutServer(t *testing.T) (*Server, http.Handler) {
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

var bearer = map[string]string{"Authorization": "Bearer test-token"}

func callTool(t *testing.T, h http.Handler, name string, args any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	rec, resp := mcpPost(t, h, string(b), bearer)
	if rec.Code != 200 || resp.Error != nil {
		t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
	}
	return resp.Result.(map[string]any)
}

func TestMCPAuthAndHandshake(t *testing.T) {
	_, h := liveLayoutServer(t)
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"2"}}}`
	if rec, _ := mcpPost(t, h, init, nil); rec.Code != 401 {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec, _ := mcpPost(t, h, init, map[string]string{"Cookie": "loom_session=test-token"}); rec.Code != 401 {
		t.Fatalf("cookie must not authenticate MCP: %d", rec.Code)
	}
	rec, resp := mcpPost(t, h, init, bearer)
	result, _ := resp.Result.(map[string]any)
	if rec.Code != 200 || result["protocolVersion"] != "2025-06-18" || rec.Header().Get("Mcp-Session-Id") == "" {
		t.Fatalf("initialize: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := mcpPost(t, h, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, bearer); rec.Code != http.StatusAccepted {
		t.Fatalf("notification: %d", rec.Code)
	}
	if _, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":2,"method":"resources/list"}`, bearer); resp.Error == nil || resp.Error.Code != -32601 {
		t.Fatalf("unknown method: %+v", resp)
	}
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	r := httptest.NewRecorder()
	h.ServeHTTP(r, req)
	if r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", r.Code)
	}
}

func TestMCPReadOnlyHidesWriteTools(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = true
	_, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, bearer)
	list := mustJSON(resp.Result)
	for _, name := range []string{"list_agents", "find_agents", "read_agent_screen", "get_notes_graph", "query_events", "query_events_sql"} {
		if !strings.Contains(list, `"name":"`+name+`"`) {
			t.Fatalf("missing read tool %s", name)
		}
	}
	for _, name := range []string{"send_to_agent", "ask_agent", "add_note"} {
		if strings.Contains(list, `"name":"`+name+`"`) {
			t.Fatalf("write tool %s listed in read-only mode", name)
		}
	}
}

func TestMCPFindAgentsStableDiffusion(t *testing.T) {
	_, h := liveLayoutServer(t)
	res := callTool(t, h, "find_agents", map[string]any{"query": "which agent is looking into my stablediffusion setup"})
	sc := res["structuredContent"].(map[string]any)
	agents := sc["agents"].([]any)
	if len(agents) != 3 {
		t.Fatalf("all agents must be returned, got %d", len(agents))
	}
	// Lexically "stablediffusion" does not occur anywhere, so ranking cannot
	// decide; the claude entry must still carry the cwd/title evidence the
	// calling LLM needs to pick it.
	var claude map[string]any
	for _, a := range agents {
		if m := a.(map[string]any); m["site_id"] == "bmc-40003" {
			claude = m
		}
	}
	if claude == nil || claude["cwd"] != "/shared_workspace_mfs/arthur/sdxl" || claude["title"] != "SDXL inference server deployment" || !strings.Contains(claude["screen_tail"].(string), "SDXL") {
		t.Fatalf("claude entry lacks evidence: %s", mustJSON(claude))
	}
	if terms := mustJSON(sc["terms"]); terms != `["stablediffusion"]` {
		t.Fatalf("stopwords not removed: %s", terms)
	}
}

func TestMCPListAgentsAndScreen(t *testing.T) {
	_, h := liveLayoutServer(t)
	sc := callTool(t, h, "list_agents", map[string]any{})["structuredContent"].(map[string]any)
	agents := sc["agents"].([]any)
	if len(agents) != 3 || !strings.Contains(mustJSON(agents), `"cwd":"/shared_workspace_mfs/arthur/sdxl"`) || !strings.Contains(mustJSON(agents), `"state":"idle"`) {
		t.Fatalf("list_agents: %s", mustJSON(sc))
	}
	id := fleet.SessionNodeID("bmc-40003", liveSock, "0")
	screen := callTool(t, h, "read_agent_screen", map[string]any{"agent_id": id})["structuredContent"].(map[string]any)
	if !strings.Contains(screen["screen"].(string), "serving on :7860") {
		t.Fatalf("screen: %s", mustJSON(screen))
	}
	bad := callTool(t, h, "read_agent_screen", map[string]any{"agent_id": "agent-nope"})
	if bad["isError"] != true || !strings.Contains(mustJSON(bad), id) {
		t.Fatalf("unknown agent should error and list valid ids: %s", mustJSON(bad))
	}
	typo := callTool(t, h, "read_agent_screen", map[string]any{"agentid": id})
	if typo["isError"] != true {
		t.Fatalf("unknown argument accepted: %s", mustJSON(typo))
	}
}

func TestMCPQueryEventsSQL(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.RecordEvents([]event.Event{{Kind: "git_push", AgentID: "agent-10", Repo: "sdxl"}, {Kind: "ci", Repo: "sdxl", Text: "pipeline started"}, {Kind: event.EventCWD, AgentID: "agent-20", Text: "/tmp/ws"}})
	res := callTool(t, h, "query_events_sql", map[string]any{"sql": "SELECT seq, kind FROM events WHERE seq > (SELECT seq FROM events WHERE kind='git_push') ORDER BY seq"})
	if got := mustJSON(res["structuredContent"].(map[string]any)["rows"]); got != `[[2,"ci"],[3,"cwd"]]` {
		t.Fatalf("sql rows: %s", got)
	}
	if bad := callTool(t, h, "query_events_sql", map[string]any{"sql": "DELETE FROM events"}); bad["isError"] != true {
		t.Fatalf("delete accepted: %s", mustJSON(bad))
	}
}

func TestMCPFindAgentsMatchesIgnoringPunctuation(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.Manager.Runner = captureRunner{screens: map[string]string{"%2": "Downloading stabilityai/stable-diffusion-xl-base-1.0", "%0": "idle"}}
	sc := callTool(t, h, "find_agents", map[string]any{"query": "stablediffusion"})["structuredContent"].(map[string]any)
	top := sc["agents"].([]any)[0].(map[string]any)
	if top["site_id"] != "bmc-40003" || top["score"].(float64) < 1 {
		t.Fatalf("expected bmc-40003 first: %s", mustJSON(top))
	}
}

func TestCompactScreen(t *testing.T) {
	in := "──────────\n\n● Done\n   \n│ > prompt      │\n  status left        right side\n╰──────╯"
	if got := fleet.CompactScreen(in); got != "● Done\n│ > prompt   │\n  status left   right side" {
		t.Fatalf("compactScreen = %q", got)
	}
}
