package trajectory_test

import (
	"context"
	"loom/internal/trajectory"
	"net/http"
	"strings"
	"testing"
)

func TestTurnsHTTPAndMCP(t *testing.T) {
	s, h := liveLayoutServer(t)
	ing, runner, st := trajectory.CheckerIngest(t, s.Events)
	runner.Append(trajectory.CheckerPath, trajectory.WriteTurn(1, "add a serve script", "/w/sdxl/serve.sh", "make"))
	if err := ing.ScanSite(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	code, body := doJSON(t, h, http.MethodGet, "/api/v1/turns?limit=5&order=asc", "")
	turns, _ := body["turns"].([]any)
	if code != 200 || len(turns) != 1 {
		t.Fatalf("turns: %d %v", code, body)
	}
	id := turns[0].(map[string]any)["turn_id"].(string)
	code, body = doJSON(t, h, http.MethodGet, "/api/v1/turns/"+id, "")
	if code != 200 || !strings.Contains(mustJSON(body), `"inputs":[]`) {
		t.Fatalf("turn: %d %s", code, mustJSON(body))
	}
	if code, _ := doJSON(t, h, http.MethodGet, "/api/v1/turns/missing", ""); code != 404 {
		t.Fatalf("missing turn: %d", code)
	}
	if code, _ := doJSON(t, h, http.MethodGet, "/api/v1/turns?since=yesterday", ""); code != 400 {
		t.Fatalf("bad since: %d", code)
	}
	code, body = doJSON(t, h, http.MethodGet, "/api/v1/artifacts?path=serve.sh", "")
	if arts, _ := body["artifacts"].([]any); code != 200 || len(arts) != 1 {
		t.Fatalf("artifacts: %d %v", code, body)
	}
	if code, _ := doJSON(t, h, http.MethodGet, "/api/v1/artifacts?kind=bogus", ""); code != 400 {
		t.Fatalf("bad kind: %d", code)
	}
	out := callTool(t, h, "agent_timeline", map[string]any{"limit": 5})
	if !strings.Contains(mustJSON(out), "add a serve script") {
		t.Fatalf("agent_timeline = %s", mustJSON(out))
	}
	out = callTool(t, h, "get_turn", map[string]any{"turn_id": id})
	if out["isError"] == true || !strings.Contains(mustJSON(out), `serve.sh`) {
		t.Fatalf("get_turn = %s", mustJSON(out))
	}
	out = callTool(t, h, "list_artifacts", map[string]any{"path": "serve.sh", "limit": 1})
	if !strings.Contains(mustJSON(out), `"tool":"Write"`) {
		t.Fatalf("list_artifacts = %s", mustJSON(out))
	}
	_, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, bearer)
	list := mustJSON(resp.Result)
	for _, name := range []string{"agent_timeline", "get_turn", "list_artifacts", "steno_status"} {
		if !strings.Contains(list, name) {
			t.Errorf("tools/list lacks %s", name)
		}
	}
}
