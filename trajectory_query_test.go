package loom

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/event"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTurn renders a Claude Code turn that writes one file and runs one
// command.
func writeTurn(n int, prompt, file, cmd string) string {
	ts := func(s int) string { return fmt.Sprintf("2026-12-02T1%d:00:%02d.000Z", n, s) }
	line := func(v map[string]any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	var b strings.Builder
	b.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": prompt}, "uuid": fmt.Sprintf("wu%d", n), "timestamp": ts(0), "promptId": fmt.Sprintf("wp%d", n), "cwd": "/w/sdxl", "gitBranch": "main", "sessionId": "s"}))
	wid, bid := fmt.Sprintf("toolu_w%d", n), fmt.Sprintf("toolu_b%d", n)
	b.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": wid, "name": "Write", "input": map[string]any{"file_path": file, "content": "#!/bin/sh\n"}}}, "stop_reason": "tool_use"}, "uuid": wid + "a", "timestamp": ts(1), "sessionId": "s"}))
	b.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"tool_use_id": wid, "type": "tool_result", "content": "File created"}}}, "uuid": wid + "r", "timestamp": ts(2), "toolUseResult": map[string]any{"type": "create", "filePath": file}, "sessionId": "s"}))
	b.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": bid, "name": "Bash", "input": map[string]any{"command": cmd}}}, "stop_reason": "tool_use"}, "uuid": bid + "a", "timestamp": ts(3), "sessionId": "s"}))
	b.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"tool_use_id": bid, "type": "tool_result", "content": "ok", "is_error": false}}}, "uuid": bid + "r", "timestamp": ts(4), "toolUseResult": map[string]any{"stdout": "ok", "stderr": ""}, "sessionId": "s"}))
	b.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "wrote it"}}, "stop_reason": "end_turn"}, "uuid": fmt.Sprintf("wa%d", n), "timestamp": ts(59), "sessionId": "s"}))
	return b.String()
}

func TestTurnsTimelineDetailAndArtifacts(t *testing.T) {
	f := newStenoFixture(t, StenoOptions{})
	ctx := context.Background()
	f.scan(t, writeTurn(1, "add a serve script\nwith details", "/w/sdxl/serve.sh", "make"))
	f.scan(t, writeTurn(2, "add the run script", "scripts/run.sh", "sh scripts/run.sh"))
	f.scan(t, writeTurn(3, "fix the serve script", "/w/sdxl/serve.sh", "pytest -q"))
	if b, _, _ := f.steno.TranscribeNow(ctx, f.agent, 2); b.Turns != 2 {
		t.Fatalf("transcribe = %+v", b)
	}

	turns, err := f.l.ListTurns(ctx, TurnQuery{AgentID: f.agent})
	if err != nil || len(turns) != 3 {
		t.Fatalf("turns = %+v %v", turns, err)
	}
	newest, oldest := turns[0], turns[2]
	if !strings.HasSuffix(newest.TurnID, ":t3") || newest.Title != "fix the serve script" || oldest.Title != "add a serve script" || oldest.Steps != 2 || oldest.Effects != 2 || oldest.Artifacts != 1 {
		t.Fatalf("summaries = %+v / %+v", newest, oldest)
	}
	if oldest.TranscribedAt == nil || newest.TranscribedAt != nil || oldest.Checks.Pass == 0 || oldest.Contracts == 0 || oldest.AgentID != f.agent || oldest.SiteID != "bmc-40003" {
		t.Fatalf("oldest = %+v", oldest)
	}
	if un, _ := f.l.ListTurns(ctx, TurnQuery{Untranscribed: true}); len(un) != 1 {
		t.Fatalf("untranscribed = %d", len(un))
	}
	if asc, _ := f.l.ListTurns(ctx, TurnQuery{Asc: true, Limit: 1, AfterSeq: oldest.SeqStart}); len(asc) != 1 || asc[0].TurnID != turns[1].TurnID {
		t.Fatalf("after_seq asc = %+v", asc)
	}

	d, err := f.l.GetTurn(ctx, oldest.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if d.NextTurnID != turns[1].TurnID || d.PrevTurnID != "" || d.Summary != "wrote it" || len(d.Steps) != 2 || len(d.Steps[0].Effects) != 1 || d.Steps[0].Effects[0].Kind != EffectFileWrite {
		t.Fatalf("detail = %s", mustJSON(d))
	}
	c := d.Contract
	if len(c.Inputs) != 1 || len(c.Outputs) != 3 || len(c.Preconditions) != 1 || len(c.Postconditions) != 1 || len(c.Invariants) != 1 || len(c.Errors) != 2 {
		t.Fatalf("turn contract = %s", mustJSON(c))
	}
	if c.Inputs[0].Result != "n/a" || c.Inputs[0].Clause != nil || c.Invariants[0].Result != "pending_review" || c.Preconditions[0].Result != ResultPass || c.Preconditions[0].Evidence == nil || c.Preconditions[0].Evidence.Kind != EventTurnStart {
		t.Fatalf("items = %s", mustJSON(c))
	}
	if so := d.Steps[1].Contract.Outputs; len(so) != 1 || so[0].Result != ResultPass || so[0].Evidence == nil || !strings.Contains(so[0].Evidence.Text, "make") {
		t.Fatalf("step output = %s", mustJSON(d.Steps[1].Contract))
	}
	if d.Descriptive == 0 || d.Checks.Pass == 0 {
		t.Fatalf("counts = %d %+v", d.Descriptive, d.Checks)
	}
	if _, err := f.l.GetTurn(ctx, "nope"); err != ErrNotFound {
		t.Fatalf("missing turn: %v", err)
	}

	// Who last touched serve.sh: turn 3.
	arts, err := f.l.ListArtifacts(ctx, ArtifactQuery{Path: "serve.sh", Limit: 1})
	if err != nil || len(arts) != 1 || !strings.HasSuffix(arts[0].TurnID, ":t3") || arts[0].TurnTitle != "fix the serve script" || arts[0].AgentID != f.agent || arts[0].Tool != "Write" {
		t.Fatalf("serve.sh = %+v %v", arts, err)
	}
	if arts, _ := f.l.ListArtifacts(ctx, ArtifactQuery{Path: "*.sh"}); len(arts) != 3 {
		t.Fatalf("*.sh = %d", len(arts))
	}
	// A relative path resolves against the turn's cwd.
	if arts, _ := f.l.ListArtifacts(ctx, ArtifactQuery{Path: "/w/sdxl/scripts/*.sh"}); len(arts) != 1 || arts[0].Target != "scripts/run.sh" {
		t.Fatalf("scripts glob = %+v", arts)
	}
	if arts, _ := f.l.ListArtifacts(ctx, ArtifactQuery{Path: "$cwd/serve.sh"}); len(arts) != 2 {
		t.Fatalf("$cwd glob = %d", len(arts))
	}
	if arts, _ := f.l.ListArtifacts(ctx, ArtifactQuery{Kinds: []string{EffectExec}}); len(arts) != 3 || arts[0].Detail["exit_code"] == nil {
		t.Fatalf("exec = %+v", arts)
	}
	if _, err := f.l.ListArtifacts(ctx, ArtifactQuery{Kinds: []string{"rm"}}); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

func TestTurnsHTTPAndMCP(t *testing.T) {
	s, h := liveLayoutServer(t)
	ing, runner, st := checkerIngest(t, s.Events)
	runner.append(checkerPath, writeTurn(1, "add a serve script", "/w/sdxl/serve.sh", "make"))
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

func TestEventLogFileModes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := OpenEventLog(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Append(context.Background(), event.Event{Kind: event.EventTag, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v", filepath.Base(p), fi.Mode().Perm())
		}
	}
}
