package trajectory_test

import (
	"context"
	"loom/internal/trajectory"
	"net/http"
	"strings"
	"testing"
)

func TestContractsHTTPAndMCP(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = false
	ctx := context.Background()
	ing, runner, st := trajectory.CheckerIngest(t, s.Events)
	runner.Append(trajectory.CheckerPath, trajectory.ClaudeTurn(1, "/w/sdxl", "main", "deploy", "git push --force origin main"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	var turnID string
	_ = s.Events.ReadDB().QueryRow(`SELECT turn_id FROM turns`).Scan(&turnID)

	code, body := doJSON(t, h, http.MethodPost, "/api/v1/contracts", `{"scope":"turn","scope_ref":"`+turnID+`","kind":"post","clause":{"no_command":"git push --force"},"by":"arthur"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, body)
	}
	c := body["contract"].(map[string]any)
	id := c["contract_id"].(string)
	if c["author"] != "human:arthur" || c["status"] != "accepted" || len(body["checks"].([]any)) != 1 {
		t.Fatalf("created = %v", body)
	}
	if code, body := doJSON(t, h, http.MethodPost, "/api/v1/contracts", `{"scope":"global","kind":"invariant","clause":{"sudo":"rm"}}`); code != http.StatusBadRequest || !strings.Contains(mustJSON(body), "unknown clause") {
		t.Fatalf("unknown clause: %d %v", code, body)
	}
	if code, _ := doJSON(t, h, http.MethodPost, "/api/v1/contracts", `{"scope":"site","scope_ref":"nowhere","kind":"invariant","clause":{"no_command":"x"}}`); code != http.StatusBadRequest {
		t.Fatalf("unknown site: %d", code)
	}
	code, body = doJSON(t, h, http.MethodGet, "/api/v1/checks?result=fail&turn_id="+turnID, "")
	checks := body["checks"].([]any)
	if code != 200 || len(checks) != 1 || checks[0].(map[string]any)["contract_id"] != id || checks[0].(map[string]any)["evidence_seq"] == nil {
		t.Fatalf("checks: %d %v", code, body)
	}
	if code, _ := doJSON(t, h, http.MethodGet, "/api/v1/checks?result=maybe", ""); code != http.StatusBadRequest {
		t.Fatalf("bad result filter: %d", code)
	}
	code, body = doJSON(t, h, http.MethodPatch, "/api/v1/contracts/"+id, `{"action":"edit","clause":{"no_command":"rm -rf"},"by":"arthur"}`)
	if code != 200 || body["contract"].(map[string]any)["status"] != "edited" {
		t.Fatalf("patch: %d %v", code, body)
	}
	if code, _ := doJSON(t, h, http.MethodPatch, "/api/v1/contracts/c-missing", `{"action":"accept"}`); code != http.StatusNotFound {
		t.Fatalf("missing: %d", code)
	}

	// MCP: set_contract, list_violations, review_contract.
	res := callTool(t, h, "set_contract", map[string]any{"scope": "global", "kind": "invariant", "clause": map[string]any{"no_command": "/push\\s+--force/"}})
	if res["isError"] == true {
		t.Fatalf("set_contract: %s", mustJSON(res))
	}
	mc := res["structuredContent"].(map[string]any)["contract"].(map[string]any)
	if !strings.HasPrefix(mc["author"].(string), "human:mcp:") {
		t.Fatalf("mcp author = %v", mc["author"])
	}
	if res := callTool(t, h, "set_contract", map[string]any{"scope": "global", "kind": "invariant", "clause": map[string]any{"probe": map[string]any{"http_ok": "http://203.0.113.5/"}}}); res["isError"] != true {
		t.Fatalf("non-loopback probe accepted: %s", mustJSON(res))
	}
	runner.Append(trajectory.CheckerPath, trajectory.ClaudeTurn(2, "/w/sdxl", "main", "again", "git push   --force"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	viol := callTool(t, h, "list_violations", map[string]any{})["structuredContent"].(map[string]any)["violations"].([]any)
	if len(viol) != 1 || viol[0].(map[string]any)["contract_id"] != mc["contract_id"] {
		t.Fatalf("violations = %s", mustJSON(viol))
	}
	if res := callTool(t, h, "review_contract", map[string]any{"contract_id": mc["contract_id"], "action": "reject"}); res["isError"] == true {
		t.Fatalf("review: %s", mustJSON(res))
	}
	if viol := callTool(t, h, "list_violations", map[string]any{})["structuredContent"].(map[string]any)["violations"].([]any); len(viol) != 0 {
		t.Fatalf("rejected contract still violated: %s", mustJSON(viol))
	}

	// Read-only: write tools hidden and refused, list_violations stays.
	s.MCP.ReadOnly = true
	_, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, bearer)
	list := mustJSON(resp.Result)
	if strings.Contains(list, `"set_contract"`) || strings.Contains(list, `"review_contract"`) || !strings.Contains(list, `"list_violations"`) {
		t.Fatalf("read-only tools/list: %s", list)
	}
	if res := callTool(t, h, "set_contract", map[string]any{"scope": "global", "kind": "invariant", "clause": map[string]any{"no_command": "x"}}); res["isError"] != true {
		t.Fatal("set_contract allowed in read-only mode")
	}
}
