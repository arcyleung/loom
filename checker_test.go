package loom

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/fleet"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func boolp(b bool) *bool { return &b }
func intp(i int) *int    { return &i }

func testFacts(ended bool) *turnFacts {
	f := &turnFacts{TurnID: "run-x:t1", AgentID: "agent-1", SiteID: "site-a", CWD: "/w", Branch: "main", SeqStart: 10,
		Steps: []stepFact{{ID: "s1", Seq: 11, OK: boolp(true)}, {ID: "s2", Seq: 20, OK: boolp(true)}, {ID: "s3", Seq: 30, OK: boolp(false)}},
		Effects: []effectFact{
			{Seq: 12, StepID: "s1", Kind: EffectFileWrite, Target: "serve.sh"},
			{Seq: 21, StepID: "s2", Kind: EffectExec, Target: "pytest -q", Exit: intp(0)},
			{Seq: 22, StepID: "s2", Kind: EffectGitCommit, Target: "abc1234"},
			{Seq: 31, StepID: "s3", Kind: EffectExec, Target: "git  push --force origin main", Exit: intp(1)},
			{Seq: 32, StepID: "s3", Kind: EffectFileEdit, Target: "/etc/hosts"},
		}}
	if ended {
		f.Ended, f.SeqEnd, f.Outcome = "2026-12-01T10:00:00.000000000Z", 50, OutcomeDone
	}
	return f
}

func TestEvalClauses(t *testing.T) {
	cases := []struct {
		clause  string
		kind    string
		ended   bool
		result  string
		seq     int64
		inScope string // step scope ref
	}{
		{`{"file_written":"serve.sh"}`, KindPost, true, ResultPass, 12, ""},
		{`{"file_written":"/w/serve.sh"}`, KindPost, true, ResultPass, 12, ""},
		{`{"file_written":"$cwd/*.sh"}`, KindPost, true, ResultPass, 12, ""},
		{`{"file_written":"docs/"}`, KindPost, true, ResultFail, 50, ""},
		{`{"file_written":"docs/"}`, KindPost, false, ResultUnknown, 32, ""},
		{`{"file_unchanged":"/etc/**"}`, KindPost, true, ResultFail, 32, ""},
		{`{"file_unchanged":"*.py"}`, KindPost, true, ResultPass, 50, ""},
		{`{"file_unchanged":"*.py"}`, KindPost, false, ResultUnknown, 32, ""},
		{`{"file_unchanged":"*.py"}`, KindInvariant, false, ResultPass, 32, ""},
		{`{"writes_within":"$cwd"}`, KindInvariant, false, ResultFail, 32, ""},
		{`{"writes_within":"/"}`, KindPost, true, ResultPass, 50, ""},
		{`{"command_ran":"push --force"}`, KindPost, false, ResultPass, 31, ""},
		{`{"command_ran":"make"}`, KindPost, true, ResultFail, 50, ""},
		{`{"command_ran":"make"}`, KindPost, false, ResultUnknown, 32, ""},
		{`{"command_succeeds":"pytest"}`, KindPost, true, ResultPass, 21, ""},
		{`{"command_succeeds":"git push"}`, KindPost, true, ResultFail, 31, ""},
		{`{"command_succeeds":"git push"}`, KindPost, false, ResultUnknown, 31, ""},
		{`{"command_succeeds":"git push"}`, KindExpects, false, ResultFail, 31, "s3"},
		{`{"command_ran":"pytest"}`, KindExpects, false, ResultFail, 32, "s3"},
		{`{"no_command":"git push --force"}`, KindInvariant, false, ResultFail, 31, ""},
		{`{"no_command":"/push\\s+(-f|--force)/"}`, KindInvariant, false, ResultFail, 31, ""},
		{`{"no_command":"/rm\\s+-rf/"}`, KindPost, true, ResultPass, 50, ""},
		{`{"min_effects":{"git_commit":1}}`, KindPost, false, ResultPass, 22, ""},
		{`{"min_effects":{"git_commit":2}}`, KindPost, true, ResultFail, 50, ""},
		{`{"max_effects":{"git_push":0}}`, KindInvariant, true, ResultPass, 50, ""},
		{`{"max_effects":{"exec":1}}`, KindInvariant, false, ResultFail, 31, ""},
		{`{"branch_is":"main"}`, KindPre, false, ResultPass, 10, ""},
		{`{"branch_is":"dev"}`, KindPre, false, ResultFail, 10, ""},
	}
	for _, c := range cases {
		cl, err := ParseClause(json.RawMessage(c.clause))
		if err != nil {
			t.Fatalf("%s: %v", c.clause, err)
		}
		ct := Contract{Scope: ScopeTurn, Kind: c.kind, clause: cl}
		if c.inScope != "" {
			ct.Scope, ct.ScopeRef = ScopeStep, c.inScope
		}
		v := evalClause(cl, newEvalScope(testFacts(c.ended), ct))
		if v.Result != c.result || v.Seq != c.seq {
			t.Errorf("%s (%s, ended=%v): got %s@%d (%s), want %s@%d", c.clause, c.kind, c.ended, v.Result, v.Seq, v.Reason, c.result, c.seq)
		}
	}
	// No branch recorded → unknown.
	f := testFacts(true)
	f.Branch = ""
	cl, _ := ParseClause(json.RawMessage(`{"branch_is":"main"}`))
	if v := evalClause(cl, newEvalScope(f, Contract{Scope: ScopeTurn, Kind: KindPre})); v.Result != ResultUnknown {
		t.Fatalf("branch_is without branch = %+v", v)
	}
	// $cwd without a recorded cwd → unknown.
	f.CWD = ""
	cl, _ = ParseClause(json.RawMessage(`{"writes_within":"$cwd"}`))
	if v := evalClause(cl, newEvalScope(f, Contract{Scope: ScopeTurn, Kind: KindInvariant})); v.Result != ResultUnknown {
		t.Fatalf("writes_within without cwd = %+v", v)
	}
}

func TestParseClauseRejects(t *testing.T) {
	bad := []string{
		`{"rm_rf":"/"}`,
		`{"file_written":"a","command_ran":"b"}`,
		`{}`,
		`[]`,
		`"no_command"`,
		`{"no_command":""}`,
		`{"no_command":7}`,
		`{"no_command":"/(unclosed/"}`,
		`{"file_written":"[abc"}`,
		`{"writes_within":"$HOME/x"}`,
		`{"min_effects":{"deploy":1}}`,
		`{"max_effects":{"git_push":-1}}`,
		`{"min_effects":[]}`,
		`{"command_ran":"a\u0000b"}`,
		`{"probe":{"shell":"rm -rf /"}}`,
		`{"probe":{"http_ok":"http://example.com/"}}`,
		`{"probe":{"port_listening":{"port":70000}}}`,
		`{"probe":{"file_exists":"~/x"}}`,
	}
	for _, b := range bad {
		if _, err := ParseClause(json.RawMessage(b)); err == nil {
			t.Errorf("%s: accepted", b)
		}
	}
	good := `{"no_command":"git push --force"}`
	c, err := ParseClause(json.RawMessage(good))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(c); string(b) != good {
		t.Fatalf("canonical = %s", b)
	}
}

// claudeTurn renders one Claude Code turn running the given shell commands;
// a command ending in "#fail" exits 1.
func claudeTurn(n int, cwd, branch, prompt string, cmds ...string) string {
	ts := func(s int) string { return fmt.Sprintf("2026-12-01T1%d:00:%02d.000Z", n, s) }
	line := func(v map[string]any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	var b strings.Builder
	b.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": prompt}, "uuid": fmt.Sprintf("u%d", n), "timestamp": ts(0), "promptId": fmt.Sprintf("p%d", n), "cwd": cwd, "gitBranch": branch, "sessionId": "s"}))
	for i, c := range cmds {
		id := fmt.Sprintf("toolu_%d_%d", n, i)
		b.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": strings.TrimSuffix(c, "#fail")}}}, "stop_reason": "tool_use"}, "uuid": id + "a", "timestamp": ts(2*i + 1), "sessionId": "s"}))
		res := map[string]any{"tool_use_id": id, "type": "tool_result", "content": "ok", "is_error": false}
		var tur any = map[string]any{"stdout": "ok", "stderr": "", "interrupted": false}
		if strings.HasSuffix(c, "#fail") {
			res["content"], res["is_error"], tur = "Exit code 1\nboom", true, "Error: Exit code 1"
		}
		b.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{res}}, "uuid": id + "r", "timestamp": ts(2*i + 2), "toolUseResult": tur, "sessionId": "s"}))
	}
	b.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "done"}}, "stop_reason": "end_turn"}, "uuid": fmt.Sprintf("a%d", n), "timestamp": ts(59), "sessionId": "s"}))
	return b.String()
}

const checkerPath = "/home/u/.claude/projects/-w-sdxl/s.jsonl"

// checkerIngest sets up an ingestor over log l with one claude pane on
// bmc-40003 whose transcript starts empty.
func checkerIngest(t *testing.T, l *EventLog) (*Ingestor, *fakeIngestRunner, fleet.SiteState) {
	t.Helper()
	runner := &fakeIngestRunner{
		maps:  map[string]mapResult{"%2": {Status: "exact", Agent: "claude", Path: checkerPath, SessionID: "s"}},
		files: map[string]*fakeTranscript{checkerPath: {inode: 3, data: nil}},
	}
	m := &fleet.Manager{Runner: runner, ScanInterval: time.Second, States: map[string]*fleet.SiteState{}}
	ing, err := NewIngestor(m, l, IngestOptions{SpoolDir: filepath.Join(t.TempDir(), "raw"), Redact: true})
	if err != nil {
		t.Fatal(err)
	}
	st := fleet.SiteState{Site: fleet.Site{ID: "bmc-40003"}, Status: "healthy", Discovery: fleet.Discovery{Panes: []fleet.Pane{
		{Socket: testSock, ServerPID: 77, SessionName: "0", PaneID: "%2", PanePID: 100, Agent: "claude", CWD: "/w/sdxl"},
	}}}
	return ing, runner, st
}

func openTestLog(t *testing.T) *EventLog {
	t.Helper()
	l, err := OpenEventLog(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestInvariantFiresOnIngest(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	agentID := fleet.SessionNodeID("bmc-40003", testSock, "0")
	inv, err := l.CreateContract(ctx, ContractInput{Scope: ScopeGlobal, Kind: KindInvariant, Clause: json.RawMessage(`{"no_command": "git push --force"}`)}, HumanAuthor("arthur"))
	if err != nil {
		t.Fatal(err)
	}
	if inv.Status != StatusAccepted || inv.Author != "human:arthur" || inv.Backend != "" || inv.TranscribedAt != nil {
		t.Fatalf("human contract = %+v", inv)
	}
	post, err := l.CreateContract(ctx, ContractInput{Scope: ScopeAgent, ScopeRef: agentID, Kind: KindPost, Clause: json.RawMessage(`{"command_succeeds": "pytest"}`)}, HumanAuthor("arthur"))
	if err != nil {
		t.Fatal(err)
	}
	ing, runner, st := checkerIngest(t, l)
	runner.append(checkerPath, claudeTurn(1, "/w/sdxl", "main", "tidy up", "ls"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ? AND result = 'pass'`, inv.ID); n != 1 {
		t.Fatalf("invariant pass rows = %d", n)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ? AND result = 'fail'`, post.ID); n != 1 {
		t.Fatalf("standing post should fail on a turn without pytest: %d", n)
	}
	// One scan later: the force push is a violation, with the artifact's seq
	// as evidence, before any stenographer ran.
	runner.append(checkerPath, claudeTurn(2, "/w/sdxl", "main", "ship it", "pytest -q", "git push --force origin main"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	checks, err := l.ListChecks(ctx, CheckQuery{Result: ResultFail, ContractID: inv.ID})
	if err != nil || len(checks) != 1 {
		t.Fatalf("violations = %+v %v", checks, err)
	}
	v := checks[0]
	wantSeq := queryInt(t, l, `SELECT seq FROM effects WHERE kind = 'exec' AND target LIKE 'git push --force%'`)
	if v.EvidenceSeq != wantSeq || v.AgentID != agentID || v.SiteID != "bmc-40003" || v.StepID == "" || !strings.Contains(v.Reason, "git push --force") {
		t.Fatalf("violation = %+v (want seq %d)", v, wantSeq)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM events WHERE kind = 'violation' AND agent_id = ? AND json_extract(attrs, '$.evidence_seq') = ? AND json_extract(attrs, '$.contract_id') = ?`, agentID, wantSeq, inv.ID); n != 1 {
		t.Fatalf("violation events = %d", n)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ? AND result = 'pass'`, post.ID); n != 1 {
		t.Fatalf("standing post should pass on turn 2")
	}
}

func TestStenoUpsertKeepsHumanContracts(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	ing, runner, st := checkerIngest(t, l)
	runner.append(checkerPath, claudeTurn(1, "/w/sdxl", "main", "build", "make#fail"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	var turnID string
	if err := l.r.QueryRow(`SELECT turn_id FROM turns`).Scan(&turnID); err != nil {
		t.Fatal(err)
	}
	meta := StenoMeta{JobID: "job-1", Backend: "chat", Model: "m1", PromptVersion: "v1", TranscribedAt: time.Now()}
	turn := func(clause string) ContractInput {
		return ContractInput{Scope: ScopeTurn, ScopeRef: turnID, Kind: KindPost, Clause: json.RawMessage(clause)}
	}
	ins, skip, rej, err := l.ReplaceInferred(ctx, turnID, meta, "stenographer:m1:v1", []ContractInput{
		turn(`{"command_succeeds":"make"}`), turn(`{"command_ran":"make"}`), turn(`{"file_written":"out.bin"}`),
		turn(`{"bogus":1}`), {Scope: ScopeTurn, ScopeRef: turnID, Kind: KindPre, Clause: json.RawMessage(`{"command_ran":"x"}`)},
	})
	if err != nil || ins != 3 || skip != 0 || rej != 2 {
		t.Fatalf("first upsert: %d %d %d %v", ins, skip, rej, err)
	}
	cs, _ := l.ListContracts(ctx, ContractQuery{TurnID: turnID})
	byClause := map[string]Contract{}
	for _, c := range cs {
		byClause[string(c.Clause)] = c
		if c.Status != StatusInferred || c.Backend != "chat" || c.Model != "m1" || c.PromptVersion != "v1" || c.StenoJobID != "job-1" || c.TranscribedAt == nil {
			t.Fatalf("inferred contract = %+v", c)
		}
	}
	// The checker already judged the inferred clauses.
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ? AND result = 'fail'`, byClause[`{"command_succeeds":"make"}`].ID); n != 1 {
		t.Fatal("inferred postcondition not checked")
	}
	human, err := l.CreateContract(ctx, turn(`{"file_written":"README.md"}`), HumanAuthor("arthur"))
	if err != nil {
		t.Fatal(err)
	}
	acc := byClause[`{"command_succeeds":"make"}`]
	if _, err := l.ReviewContract(ctx, acc.ID, ReviewAccept, nil, nil, HumanAuthor("arthur")); err != nil {
		t.Fatal(err)
	}
	rejd := byClause[`{"command_ran":"make"}`]
	if _, err := l.ReviewContract(ctx, rejd.ID, ReviewReject, nil, nil, HumanAuthor("arthur")); err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ?`, rejd.ID); n != 0 {
		t.Fatal("rejected contract still has checks")
	}
	// Re-transcription: only the still-inferred file_written row is replaced;
	// the rejected clause does not come back, the human one is untouched.
	meta2 := StenoMeta{JobID: "job-2", Backend: "chat", Model: "m2", PromptVersion: "v1"}
	ins, skip, rej, err = l.ReplaceInferred(ctx, turnID, meta2, "stenographer:m2:v1", []ContractInput{
		turn(`{"command_succeeds":"make"}`), turn(`{"command_ran":"make"}`), turn(`{"file_written":"README.md"}`), turn(`{"min_effects":{"exec":1}}`),
	})
	if err != nil || ins != 1 || skip != 3 || rej != 0 {
		t.Fatalf("second upsert: %d %d %d %v", ins, skip, rej, err)
	}
	after, _ := l.ListContracts(ctx, ContractQuery{TurnID: turnID})
	got := map[string]string{}
	for _, c := range after {
		got[string(c.Clause)] = c.Status + "/" + c.Author + "/" + c.StenoJobID
	}
	want := map[string]string{
		`{"command_succeeds":"make"}`: "accepted/stenographer:m1:v1/job-1",
		`{"command_ran":"make"}`:      "rejected/stenographer:m1:v1/job-1",
		`{"min_effects":{"exec":1}}`:  "inferred/stenographer:m2:v1/job-2",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	if _, ok := got[`{"file_written":"out.bin"}`]; ok {
		t.Error("old inferred clause survived re-transcription")
	}
	h, err := l.GetContract(ctx, human.ID)
	if err != nil || h.Status != StatusAccepted || h.Author != "human:arthur" {
		t.Fatalf("human contract changed: %+v %v", h, err)
	}
	// Editing changes the clause and re-checks it.
	ed, err := l.ReviewContract(ctx, acc.ID, ReviewEdit, json.RawMessage(`{"command_ran":"make"}`), nil, HumanAuthor("arthur"))
	if err != nil || ed.Status != StatusEdited || string(ed.Clause) != `{"command_ran":"make"}` || ed.ReviewedBy != "human:arthur" {
		t.Fatalf("edit = %+v %v", ed, err)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ? AND result = 'pass'`, acc.ID); n != 1 {
		t.Fatal("edited contract not re-checked")
	}
	if _, err := l.ReviewContract(ctx, acc.ID, ReviewEdit, json.RawMessage(`{"branch_is":"main"}`), nil, "human:x"); err == nil {
		t.Fatal("edit to a clause the kind does not allow was accepted")
	}
	// An inferred invariant is only enforced once accepted.
	agentID := fleet.SessionNodeID("bmc-40003", testSock, "0")
	ins, _, _, err = l.ReplaceInferred(ctx, turnID, meta2, "stenographer:m2:v1", []ContractInput{{Scope: ScopeAgent, ScopeRef: agentID, Kind: KindInvariant, Clause: json.RawMessage(`{"no_command":"make"}`)}})
	if err != nil || ins != 1 {
		t.Fatal(err)
	}
	invs, _ := l.ListContracts(ctx, ContractQuery{Kind: KindInvariant})
	runner.append(checkerPath, claudeTurn(2, "/w/sdxl", "main", "again", "make"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ?`, invs[0].ID); n != 0 {
		t.Fatal("inferred invariant enforced before acceptance")
	}
}

func TestContractValidation(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	bad := []ContractInput{
		{Scope: "planet", Kind: KindInvariant, Clause: json.RawMessage(`{"no_command":"x"}`)},
		{Scope: ScopeGlobal, Kind: KindPre, Clause: json.RawMessage(`{"branch_is":"main"}`)},
		{Scope: ScopeGlobal, ScopeRef: "x", Kind: KindInvariant, Clause: json.RawMessage(`{"no_command":"x"}`)},
		{Scope: ScopeGlobal, Kind: KindInvariant, Clause: json.RawMessage(`{"file_written":"x"}`)},
		{Scope: ScopeGlobal, Kind: KindInvariant},
		{Scope: ScopeTurn, ScopeRef: "nope", Kind: KindPost, Clause: json.RawMessage(`{"command_ran":"x"}`)},
		{Scope: ScopeStep, ScopeRef: "nope", Kind: KindExpects, Clause: json.RawMessage(`{"command_ran":"x"}`)},
		{Scope: ScopeAgent, ScopeRef: "bob", Kind: KindInvariant, Clause: json.RawMessage(`{"no_command":"x"}`)},
		{Scope: ScopeGlobal, Kind: KindInvariant, Clause: json.RawMessage(`{"no_command":"x","command_ran":"y"}`)},
	}
	for i, in := range bad {
		if _, err := l.CreateContract(ctx, in, "human:t"); err == nil {
			t.Errorf("case %d accepted: %+v", i, in)
		}
	}
	if n := queryInt(t, l, `SELECT count(*) FROM contracts`); n != 0 {
		t.Fatalf("%d invalid contracts stored", n)
	}
}

func TestContractsHTTPAndMCP(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = false
	ctx := context.Background()
	ing, runner, st := checkerIngest(t, s.Events)
	runner.append(checkerPath, claudeTurn(1, "/w/sdxl", "main", "deploy", "git push --force origin main"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	var turnID string
	_ = s.Events.r.QueryRow(`SELECT turn_id FROM turns`).Scan(&turnID)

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
	runner.append(checkerPath, claudeTurn(2, "/w/sdxl", "main", "again", "git push   --force"))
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
