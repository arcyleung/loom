package trajectory_test

import (
	"context"
	"encoding/json"
	"loom/internal/fleet"
	"loom/internal/trajectory"
	"net/http"
	"strings"
	"testing"
)

func TestProbesHTTPAndMCP(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = true
	pr := &trajectory.ProbeRunner{Fn: func(cmd string) (string, int) {
		if strings.HasPrefix(cmd, "ss -ltnH") {
			return "LISTEN 0 4096 0.0.0.0:7860 0.0.0.0:*", 0
		}
		return trajectory.FakeProbeFn(cmd)
	}}
	s.Prober = trajectory.NewProber(s.Manager, s.Events, trajectory.ProberOptions{})
	s.Prober.SetRunner(pr)
	agentID := fleet.SessionNodeID("bmc-40003", liveSock, "0")

	code, body := doJSON(t, h, http.MethodPost, "/api/v1/probes", `{"agent_id":"`+agentID+`","probe":{"port_listening":{"port":7860,"addr":"127.0.0.1"}}}`)
	res, _ := body["result"].(map[string]any)
	if code != 200 || res["result"] != "pass" || res["seq"] == nil || res["agent_id"] != agentID {
		t.Fatalf("probe: %d %v", code, body)
	}
	if code, body := doJSON(t, h, http.MethodPost, "/api/v1/probes", `{"agent_id":"`+agentID+`","probe":{"http_ok":"http://203.0.113.7/"}}`); code != 400 || !strings.Contains(mustJSON(body), "loopback") {
		t.Fatalf("non-loopback: %d %v", code, body)
	}
	if code, _ := doJSON(t, h, http.MethodPost, "/api/v1/probes", `{"agent_id":"`+agentID+`","probe":{"exec":"id"}}`); code != 400 {
		t.Fatalf("unknown probe: %d", code)
	}
	// run_probe is read-only, so it is listed and works with MCP_READONLY.
	_, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, bearer)
	if !strings.Contains(mustJSON(resp.Result), `"run_probe"`) {
		t.Fatal("run_probe hidden in read-only mode")
	}
	out := callTool(t, h, "run_probe", map[string]any{"agent_id": agentID, "probe": map[string]any{"file_exists": "$cwd/serve.sh"}})
	r := out["structuredContent"].(map[string]any)["result"].(map[string]any)
	if r["result"] != "fail" || r["path"] != "/shared_workspace_mfs/arthur/sdxl/serve.sh" {
		t.Fatalf("run_probe = %s", mustJSON(out))
	}
	for _, c := range pr.Commands() {
		if strings.Contains(c, "tmux") || strings.Contains(c, "send-keys") {
			t.Fatalf("probe touched tmux: %q", c)
		}
	}
	// A contract's probe can be re-run on demand and updates its check.
	c, err := s.Events.CreateContract(context.Background(), trajectory.ContractInput{Scope: trajectory.ScopeAgent, ScopeRef: agentID, Kind: trajectory.KindInvariant, Clause: json.RawMessage(`{"probe":{"port_listening":{"port":7860}}}`)}, "human:t")
	if err != nil {
		t.Fatal(err)
	}
	out = callTool(t, h, "run_probe", map[string]any{"contract_id": c.ID})
	if out["isError"] == true {
		t.Fatalf("run_probe contract: %s", mustJSON(out))
	}
	checks, _ := s.Events.ListChecks(context.Background(), trajectory.CheckQuery{ContractID: c.ID})
	if len(checks) != 1 || checks[0].Result != trajectory.ResultPass || checks[0].AgentID != agentID {
		t.Fatalf("contract probe check = %+v", checks)
	}
}
