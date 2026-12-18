package trajectory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"loom/internal/fleet"
	"loom/internal/settings"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const emptyContract = `{"inputs": [], "outputs": [], "preconditions": [], "postconditions": [], "invariants": [], "errors": []}`

const TestStenoKey = "sk-test-steno-key-0123456789abcdef"

// blindTurn renders a Claude Code turn whose results carry markers that must
// never reach the stenographer: tool output, stdout, an exit code and the
// final message. A command ending in "#fail" exits 3.
func blindTurn(n int, prompt string, cmds ...string) string {
	ts := func(s int) string { return fmt.Sprintf("2026-12-01T1%d:00:%02d.000Z", n, s) }
	line := func(v map[string]any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	var b strings.Builder
	b.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": prompt}, "uuid": fmt.Sprintf("u%d", n), "timestamp": ts(0), "promptId": fmt.Sprintf("p%d", n), "cwd": "/w/sdxl", "gitBranch": "main", "permissionMode": "default", "sessionId": "s"}))
	if n == 1 {
		b.WriteString(line(map[string]any{"type": "ai-title", "aiTitle": "SDXL server bring-up", "sessionId": "s"}))
	}
	for i, c := range cmds {
		id := fmt.Sprintf("toolu_%d_%d", n, i)
		b.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": strings.TrimSuffix(c, "#fail")}}}, "stop_reason": "tool_use"}, "uuid": id + "a", "timestamp": ts(2*i + 1), "sessionId": "s"}))
		res := map[string]any{"tool_use_id": id, "type": "tool_result", "content": "TOOL_OUTPUT_MARKER line", "is_error": false}
		var tur any = map[string]any{"stdout": "STDOUT_MARKER", "stderr": "", "interrupted": false}
		if strings.HasSuffix(c, "#fail") {
			res["content"], res["is_error"], tur = "Exit code 3\nEXIT_MARKER traceback", true, "Error: Exit code 3"
		}
		b.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{res}}, "uuid": id + "r", "timestamp": ts(2*i + 2), "toolUseResult": tur, "sessionId": "s"}))
	}
	b.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "FINAL_MESSAGE_MARKER all done"}}, "stop_reason": "end_turn"}, "uuid": fmt.Sprintf("a%d", n), "timestamp": ts(59), "sessionId": "s"}))
	return b.String()
}

// fakeLLM is an OpenAI-compatible /chat/completions server. By default it
// answers with contracts for every turn and step in the request.
type fakeLLM struct {
	mu     sync.Mutex
	bodies []string
	usage  int64
	reply  func(p stenoPayload) string // nil: default reply
	status int
	Srv    *httptest.Server
}

func NewFakeLLM(t *testing.T) *fakeLLM {
	f := &fakeLLM{usage: 1500}
	f.Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies = append(f.bodies, string(body))
		status, usage, replyFn := f.status, f.usage, f.reply
		f.mu.Unlock()
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+TestStenoKey {
			http.Error(w, "bad path or auth", http.StatusUnauthorized)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":"upstream said Authorization: Bearer %s is over quota"}`, TestStenoKey)
			return
		}
		var req struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		p, err := payloadFromUser(req.Messages[len(req.Messages)-1].Content)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		content := defaultStenoReply(p)
		if replyFn != nil {
			content = replyFn(p)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": usage - 100, "completion_tokens": 100, "total_tokens": usage},
		})
	}))
	t.Cleanup(f.Srv.Close)
	return f
}

func (f *fakeLLM) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

func payloadFromUser(user string) (stenoPayload, error) {
	var p stenoPayload
	_, js, ok := strings.Cut(user, "Input (JSON):\n")
	if !ok {
		return p, fmt.Errorf("no JSON input in user message")
	}
	return p, json.Unmarshal([]byte(js), &p)
}

func item(text string, clause string) stenoItem {
	if clause == "" {
		return stenoItem{Text: text}
	}
	return stenoItem{Text: text, Clause: &clause}
}

// defaultStenoReply: per turn a full six-field contract with descriptive
// items, one malformed clause (not JSON) and one unknown clause kind; per
// step a checkable output and a descriptive error.
func defaultStenoReply(p stenoPayload) string {
	var out stenoOutput
	for _, t := range p.Turns {
		ot := stenoOutTurn{TurnID: t.TurnID, Steps: []stenoOutStep{}, Contract: stenoContract{
			Inputs:         []stenoItem{item("the Makefile in the working directory", "")},
			Outputs:        []stenoItem{item("make is run", `{"command_ran":"make"}`), item("a passing build", "make should pass"), item("a binary", `{"bogus":1}`)},
			Preconditions:  []stenoItem{item("on branch main", `{"branch_is":"main"}`)},
			Postconditions: []stenoItem{item("the server builds for: "+t.Prompt, "")},
			Invariants:     []stenoItem{item("never deletes the root", `{"no_command":"rm -rf /"}`)},
			Errors:         []stenoItem{item("a failing build stops before any push", `{"no_command":"git push"}`), item("build failure surfaces as a non-zero exit", "")},
		}}
		for _, s := range t.Steps {
			ot.Steps = append(ot.Steps, stenoOutStep{StepID: s.StepID, Contract: stenoContract{
				Outputs: []stenoItem{item("run "+s.Target, fmt.Sprintf(`{"command_succeeds":%q}`, s.Target))},
				Errors:  []stenoItem{item("non-zero exit is reported", "")},
				Inputs:  []stenoItem{}, Preconditions: []stenoItem{}, Postconditions: []stenoItem{}, Invariants: []stenoItem{},
			}})
		}
		out.Turns = append(out.Turns, ot)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

type stenoFixture struct {
	l      *EventLog
	ing    *Ingestor
	runner *fakeIngestRunner
	st     fleet.SiteState
	llm    *fakeLLM
	steno  *Stenographer
	agent  string
}

func newStenoFixture(t *testing.T, opts StenoOptions) *stenoFixture {
	t.Helper()
	f := &stenoFixture{l: openTestLog(t), llm: NewFakeLLM(t), agent: fleet.SessionNodeID("bmc-40003", testSock, "0")}
	f.ing, f.runner, f.st = CheckerIngest(t, f.l)
	if opts.Backend == "" {
		opts.Backend = "chat"
	}
	if opts.Host == "" {
		opts.Host = f.llm.Srv.URL + "/v1"
	}
	opts.Key, opts.Model, opts.Spool = TestStenoKey, "test-model", f.ing.Spool()
	s, err := NewStenographer(f.l, opts)
	if err != nil {
		t.Fatal(err)
	}
	f.steno = s
	return f
}

func (f *stenoFixture) scan(t *testing.T, s string) {
	t.Helper()
	f.runner.Append(CheckerPath, s)
	if err := f.ing.ScanSite(context.Background(), f.st); err != nil {
		t.Fatal(err)
	}
}

func TestStenoBlindRequestAndCommit(t *testing.T) {
	f := newStenoFixture(t, StenoOptions{})
	ctx := context.Background()
	if _, err := f.l.CreateContract(ctx, ContractInput{Scope: ScopeGlobal, Kind: KindInvariant, Clause: json.RawMessage(`{"no_command":"git push --force"}`)}, HumanAuthor("arthur")); err != nil {
		t.Fatal(err)
	}
	f.scan(t, blindTurn(1, "build the sdxl server", "make", "pytest -q#fail"))
	batch, jobs, err := f.steno.TranscribeNow(ctx, f.agent, 0)
	if err != nil || batch.Jobs != 1 || batch.Errors != 0 || len(jobs) != 1 {
		t.Fatalf("transcribe: %+v %+v %v", batch, jobs, err)
	}
	reqs := f.llm.requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d", len(reqs))
	}
	body := reqs[0]
	// Blind to outcomes: no tool output, stdout, exit code, error text or
	// final message; the inputs are there.
	for _, bad := range []string{"TOOL_OUTPUT_MARKER", "STDOUT_MARKER", "EXIT_MARKER", "Exit code", "exit_code", "is_error", "FINAL_MESSAGE_MARKER", `"ok"`, "error_clip", TestStenoKey} {
		if strings.Contains(body, bad) {
			t.Errorf("request leaks %q", bad)
		}
	}
	for _, want := range []string{"build the sdxl server", "pytest -q", "/w/sdxl", "SDXL server bring-up", `git push --force`, "permission_mode"} {
		if !strings.Contains(body, want) {
			t.Errorf("request lacks %q", want)
		}
	}
	// Structured output: strict json_schema with the output schema.
	var req map[string]any
	_ = json.Unmarshal([]byte(body), &req)
	rf, _ := req["response_format"].(map[string]any)
	js, _ := rf["json_schema"].(map[string]any)
	if rf["type"] != "json_schema" || js["strict"] != true || js["name"] == "" || req["model"] != "test-model" {
		t.Fatalf("response_format = %v", rf)
	}
	schema, _ := json.Marshal(js["schema"])
	for _, want := range []string{`"inputs"`, `"outputs"`, `"preconditions"`, `"postconditions"`, `"invariants"`, `"errors"`, `"additionalProperties":false`, `"turn_id"`, `"step_id"`, `"contract"`, `"type":["string","null"]`} {
		if !strings.Contains(string(schema), want) {
			t.Errorf("schema lacks %s", want)
		}
	}

	for _, gone := range []string{`"goal"`, `"intent"`, `"category"`, `"invariants_suggested"`} {
		if strings.Contains(string(schema), gone) {
			t.Errorf("schema still has %s", gone)
		}
	}
	j := jobs[0]
	// 9 turn items (two bad clauses kept as descriptive text) + 2 per step.
	if j.Status != JobDone || j.TokensTotal != 1500 || j.TokensIn != 1400 || j.RejectedClauses != 2 || j.Inserted != 13 || j.Backend != "chat" || j.Model != "test-model" {
		t.Fatalf("job = %+v", j)
	}
	if n := queryInt(t, f.l, `SELECT rejected_clauses FROM steno_jobs WHERE job_id = ?`, j.JobID); n != 2 {
		t.Fatalf("rejected_clauses = %d", n)
	}
	var turnID, job string
	var transcribed *string
	if err := f.l.r.QueryRow(`SELECT turn_id, transcribed_at, steno_job_id FROM turns`).Scan(&turnID, &transcribed, &job); err != nil {
		t.Fatal(err)
	}
	if transcribed == nil || job != j.JobID {
		t.Fatalf("turn = %s %v %s", turnID, transcribed, job)
	}
	cs, _ := f.l.ListContracts(ctx, ContractQuery{TurnID: turnID})
	kinds := map[string]int{}
	descriptive := 0
	for _, c := range cs {
		if c.Text == "" {
			t.Fatalf("contract without text: %+v", c)
		}
		if c.Clause == nil {
			descriptive++
		}
		if c.Status != StatusInferred || c.StenoJobID != j.JobID || c.Backend != "chat" || c.PromptVersion != StenoPromptVersion || c.TranscribedAt == nil || c.Author != "stenographer:test-model:"+StenoPromptVersion {
			t.Fatalf("contract = %+v", c)
		}
		kinds[c.Scope+"/"+c.Kind]++
	}
	want := map[string]int{"turn/input": 1, "turn/output": 3, "turn/pre": 1, "turn/post": 1, "turn/invariant": 1, "turn/error": 2, "step/output": 2, "step/error": 2}
	if fmt.Sprint(kinds) != fmt.Sprint(want) || descriptive != 7 {
		t.Fatalf("contract kinds = %v (descriptive %d)", kinds, descriptive)
	}
	// Descriptive items are never checked; clause-bearing outputs and
	// errors are.
	if n := queryInt(t, f.l, `SELECT count(*) FROM checks ch JOIN contracts c USING (contract_id) WHERE c.clause = ''`); n != 0 {
		t.Fatal("descriptive item checked")
	}
	if n := queryInt(t, f.l, `SELECT count(*) FROM checks ch JOIN contracts c USING (contract_id) WHERE c.kind = 'error' AND c.scope = 'turn' AND ch.result = 'pass'`); n != 1 {
		t.Fatal("error clause not checked")
	}
	if n := queryInt(t, f.l, `SELECT count(*) FROM checks ch JOIN contracts c USING (contract_id) WHERE c.kind = 'output' AND c.scope = 'turn' AND ch.result = 'pass'`); n != 1 {
		t.Fatal("output clause not checked")
	}
	// Checked right away: the failing pytest expectation fails, make passes;
	// the suggested invariant is not enforced.
	if n := queryInt(t, f.l, `SELECT count(*) FROM checks ch JOIN contracts c USING (contract_id) WHERE c.scope = 'step' AND c.kind = 'output' AND ch.result = 'fail' AND c.clause LIKE '%pytest%'`); n != 1 {
		t.Fatalf("pytest step output not failed: %d", n)
	}
	if n := queryInt(t, f.l, `SELECT count(*) FROM checks ch JOIN contracts c USING (contract_id) WHERE c.kind = 'invariant' AND c.status = 'inferred'`); n != 0 {
		t.Fatal("inferred invariant enforced")
	}
	if n := queryInt(t, f.l, `SELECT count(*) FROM events WHERE kind = 'transcribed' AND json_extract(attrs, '$.turn_id') = ?`, turnID); n != 1 {
		t.Fatalf("transcribed events = %d", n)
	}
	// Nothing new: no request.
	if b, _ := f.steno.Pass(ctx); b != nil {
		t.Fatalf("pass with no backlog ran: %+v", b)
	}
	if b, _, _ := f.steno.TranscribeNow(ctx, f.agent, 0); b.Jobs != 0 || len(f.llm.requests()) != 1 {
		t.Fatal("transcribe_now with nothing new sent a request")
	}
	st, err := f.steno.Status(ctx)
	if err != nil || !st.Enabled || st.TokensToday != 1500 || len(st.RecentJobs) != 1 || st.State != "idle" || st.LastBatch == nil {
		t.Fatalf("status = %+v %v", st, err)
	}
}

func TestStenoSchemaViolationsRejected(t *testing.T) {
	f := newStenoFixture(t, StenoOptions{})
	ctx := context.Background()
	f.scan(t, blindTurn(1, "build", "make"))
	for _, bad := range []string{
		`not json at all`,
		`{}`,
		`{"turns": [{"turn_id": "x", "steps": []}]}`,
		`{"turns": [{"turn_id": "x", "contract": ` + emptyContract + `, "steps": [], "goal": "old schema"}]}`,
		`{"turns": [{"turn_id": "x", "contract": {"inputs": [], "outputs": [], "preconditions": [], "postconditions": [], "invariants": []}, "steps": []}]}`,
		`{"turns": [{"turn_id": "x", "contract": {"inputs": [{"text": "a"}], "outputs": [], "preconditions": [], "postconditions": [], "invariants": [], "errors": []}, "steps": []}]}`,
		`{"turns": [{"turn_id": "x", "contract": {"inputs": "make", "outputs": [], "preconditions": [], "postconditions": [], "invariants": [], "errors": []}, "steps": []}]}`,
		`{"turns": [{"turn_id": "x", "contract": ` + emptyContract + `, "steps": [{"step_id": "s"}]}]}`,
	} {
		f.llm.mu.Lock()
		f.llm.reply = func(stenoPayload) string { return bad }
		f.llm.mu.Unlock()
		batch, jobs, err := f.steno.TranscribeNow(ctx, f.agent, 0)
		if err != nil || batch.Errors != 1 || len(jobs) != 1 || jobs[0].Status != JobError || jobs[0].TokensTotal != 1500 {
			t.Fatalf("%s: %+v %+v %v", bad, batch, jobs, err)
		}
		if n := queryInt(t, f.l, `SELECT count(*) FROM turns WHERE transcribed_at IS NOT NULL`); n != 0 {
			t.Fatalf("%s: turn marked transcribed", bad)
		}
		if n := queryInt(t, f.l, `SELECT count(*) FROM contracts`); n != 0 {
			t.Fatalf("%s: contracts written", bad)
		}
	}
	// Errors never carry the key, even when the upstream echoes it.
	f.llm.mu.Lock()
	f.llm.status = http.StatusTooManyRequests
	f.llm.mu.Unlock()
	if _, _, err := f.steno.TranscribeNow(ctx, f.agent, 0); err != nil {
		t.Fatal(err)
	}
	st, _ := f.steno.Status(ctx)
	all := mustJSON(st)
	if strings.Contains(all, TestStenoKey) || !strings.Contains(all, "HTTP 429") || strings.Contains(all, f.llm.Srv.URL) {
		t.Fatalf("status errors = %s", all)
	}
}

func TestStenoTriggers(t *testing.T) {
	ctx := context.Background()
	t.Run("hourly", func(t *testing.T) {
		f := newStenoFixture(t, StenoOptions{Every: time.Hour})
		if b, _ := f.steno.Pass(ctx); b != nil || len(f.llm.requests()) != 0 {
			t.Fatal("no turns yet, but a request was sent")
		}
		f.scan(t, blindTurn(1, "build", "make"))
		// Just started: the first hourly slot is an hour after start.
		if b, _ := f.steno.Pass(ctx); b != nil {
			t.Fatal("transcribed before the interval elapsed")
		}
		f.steno.started = time.Now().Add(-61 * time.Minute)
		if b, _ := f.steno.Pass(ctx); b == nil || b.Jobs != 1 || b.Cause != "schedule" {
			t.Fatalf("hourly pass = %+v", b)
		}
		// A new turn right after: not due until an hour after the last run.
		f.scan(t, blindTurn(2, "again", "make"))
		if b, _ := f.steno.Pass(ctx); b != nil {
			t.Fatal("transcribed twice within the interval")
		}
		f.steno.mu.Lock()
		f.steno.lastRun[f.agent] = time.Now().Add(-2 * time.Hour)
		f.steno.mu.Unlock()
		if b, _ := f.steno.Pass(ctx); b == nil || b.Jobs != 1 {
			t.Fatalf("second hourly pass = %+v", b)
		}
		if len(f.llm.requests()) != 2 {
			t.Fatalf("requests = %d", len(f.llm.requests()))
		}
	})
	t.Run("steps", func(t *testing.T) {
		f := newStenoFixture(t, StenoOptions{Every: 1000 * time.Hour, EverySteps: 3})
		f.scan(t, blindTurn(1, "build", "make", "make test"))
		if b, _ := f.steno.Pass(ctx); b != nil {
			t.Fatal("2 steps < 3, but transcribed")
		}
		// A running turn's steps do not count; only finished ones are sent.
		f.scan(t, blindTurn(2, "deploy", "make deploy"))
		b, _ := f.steno.Pass(ctx)
		if b == nil || b.Jobs != 1 || b.Turns != 2 {
			t.Fatalf("step trigger = %+v", b)
		}
		p, _ := payloadFromUser(lastUserMessage(t, f.llm.requests()[0]))
		if len(p.Turns) != 2 {
			t.Fatalf("one window should carry both turns: %d", len(p.Turns))
		}
	})
}

func lastUserMessage(t *testing.T, body string) string {
	t.Helper()
	var req struct {
		Messages []struct{ Role, Content string } `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	return req.Messages[len(req.Messages)-1].Content
}

func TestStenoWindowsSplitAtTurns(t *testing.T) {
	f := newStenoFixture(t, StenoOptions{MaxInputTokens: 1600})
	ctx := context.Background()
	for i := 1; i <= 4; i++ {
		f.scan(t, blindTurn(i, fmt.Sprintf("task %d %s", i, strings.Repeat("x", 600)), "make"))
	}
	b, _, err := f.steno.TranscribeNow(ctx, f.agent, 0)
	if err != nil || b.Turns != 4 || b.Jobs < 2 {
		t.Fatalf("batch = %+v %v", b, err)
	}
	for _, body := range f.llm.requests() {
		p, err := payloadFromUser(lastUserMessage(t, body))
		if err != nil || len(p.Turns) == 0 {
			t.Fatalf("window: %v", err)
		}
		if p.Turns[0].TurnID != "" && !strings.HasSuffix(p.Turns[0].TurnID, ":t1") && p.PreviousTurn == nil {
			t.Fatal("later window lacks the previous turn's contract")
		}
	}
}

func TestStenoBudget(t *testing.T) {
	f := newStenoFixture(t, StenoOptions{DailyTokens: 4000})
	f.llm.usage = 5000
	ctx := context.Background()
	f.scan(t, blindTurn(1, "one", "make"))
	f.scan(t, blindTurn(2, "two", "make"))
	f.scan(t, blindTurn(3, "three", "make"))
	b, _, err := f.steno.TranscribeNow(ctx, f.agent, 1)
	if err != nil || b.Jobs != 1 {
		t.Fatalf("first = %+v %v", b, err)
	}
	b, _, err = f.steno.TranscribeNow(ctx, f.agent, 1)
	if err != nil || b.Jobs != 0 || !b.Budget {
		t.Fatalf("over budget = %+v %v", b, err)
	}
	if len(f.llm.requests()) != 1 {
		t.Fatal("request sent over budget")
	}
	st, _ := f.steno.Status(ctx)
	if st.State != "budget_exhausted" || st.TokensToday != 5000 || st.Backlog[0].Turns != 2 {
		t.Fatalf("status = %+v", st)
	}
	// Yesterday's usage does not count.
	if _, err := f.l.w.Exec(`UPDATE steno_jobs SET created = ?`, formatTS(time.Now().Add(-48*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if b, _, _ := f.steno.TranscribeNow(ctx, f.agent, 1); b.Jobs != 1 {
		t.Fatalf("new day = %+v", b)
	}
}

func TestStenoRerunKeepsReviewedContracts(t *testing.T) {
	f := newStenoFixture(t, StenoOptions{})
	ctx := context.Background()
	f.scan(t, blindTurn(1, "build", "make"))
	if b, _, _ := f.steno.TranscribeNow(ctx, f.agent, 0); b.Jobs != 1 {
		t.Fatal("first pass")
	}
	var turnID string
	_ = f.l.r.QueryRow(`SELECT turn_id FROM turns`).Scan(&turnID)
	cs, _ := f.l.ListContracts(ctx, ContractQuery{Scope: ScopeTurn, Kind: KindOutput, Status: StatusInferred})
	for _, c := range cs {
		if string(c.Clause) == `{"command_ran":"make"}` {
			cs = []Contract{c}
		}
	}
	if len(cs) != 1 || string(cs[0].Clause) != `{"command_ran":"make"}` {
		t.Fatalf("posts = %+v", cs)
	}
	if _, err := f.l.ReviewContract(ctx, cs[0].ID, ReviewAccept, nil, nil, HumanAuthor("arthur")); err != nil {
		t.Fatal(err)
	}
	human, err := f.l.CreateContract(ctx, ContractInput{Scope: ScopeTurn, ScopeRef: turnID, Kind: KindPost, Clause: json.RawMessage(`{"file_written":"README.md"}`)}, HumanAuthor("arthur"))
	if err != nil {
		t.Fatal(err)
	}
	f.llm.mu.Lock()
	f.llm.reply = func(p stenoPayload) string {
		out := stenoOutput{Turns: []stenoOutTurn{{TurnID: p.Turns[0].TurnID, Steps: []stenoOutStep{}, Contract: stenoContract{
			Inputs: []stenoItem{}, Preconditions: []stenoItem{}, Invariants: []stenoItem{}, Errors: []stenoItem{},
			Outputs:        []stenoItem{item("make is run", `{"command_ran":"make"}`)},
			Postconditions: []stenoItem{item("readme", `{"file_written":"README.md"}`), item("one command", `{"min_effects":{"exec":1}}`)},
		}}}}
		b, _ := json.Marshal(out)
		return string(b)
	}
	f.llm.mu.Unlock()
	if _, err := f.l.w.Exec(`UPDATE turns SET transcribed_at = NULL`); err != nil {
		t.Fatal(err)
	}
	b, jobs, _ := f.steno.TranscribeNow(ctx, f.agent, 0)
	if b.Jobs != 1 || jobs[0].Skipped != 2 || jobs[0].Inserted != 1 {
		t.Fatalf("re-run = %+v %+v", b, jobs)
	}
	after, _ := f.l.ListContracts(ctx, ContractQuery{TurnID: turnID})
	got := map[string]string{}
	for _, c := range after {
		got[string(c.Clause)] = c.Status + "/" + c.Author
	}
	if got[`{"command_ran":"make"}`] != "accepted/stenographer:test-model:"+StenoPromptVersion || got[`{"file_written":"README.md"}`] != "accepted/human:arthur" || got[`{"min_effects":{"exec":1}}`] != "inferred/stenographer:test-model:"+StenoPromptVersion {
		t.Fatalf("after re-run: %v", got)
	}
	if h, _ := f.l.GetContract(ctx, human.ID); h.Status != StatusAccepted {
		t.Fatal("human contract changed")
	}
	if n := queryInt(t, f.l, `SELECT count(*) FROM contracts WHERE kind = 'invariant'`); n != 0 {
		t.Fatal("old suggested invariant survived a re-run that suggested none")
	}
	// The inferred README postcondition equals the human one: skipped.
	if n := queryInt(t, f.l, `SELECT count(*) FROM contracts WHERE clause = '{"file_written":"README.md"}' AND author = 'human:arthur'`); n != 1 {
		t.Fatal("human contract lost")
	}
}

func TestStenoDiscardsTranscribedSpool(t *testing.T) {
	f := newStenoFixture(t, StenoOptions{})
	ctx := context.Background()
	f.scan(t, blindTurn(1, "build", "make"))
	f.scan(t, blindTurn(2, "test", "make test"))
	// Turn 3 is still running (no end_turn yet).
	running := blindTurn(3, "deploy", "make deploy")
	running = running[:strings.LastIndex(strings.TrimSuffix(running, "\n"), "\n")+1]
	f.scan(t, running)
	var runID string
	var parsed int64
	_ = f.l.r.QueryRow(`SELECT run_id, spool_parsed_to FROM runs`).Scan(&runID, &parsed)
	var start3 int64
	_ = f.l.r.QueryRow(`SELECT spool_start FROM turns WHERE turn_id LIKE '%:t3'`).Scan(&start3)
	if start3 <= 0 {
		t.Fatalf("turn 3 spool_start = %d", start3)
	}
	if b, _, _ := f.steno.TranscribeNow(ctx, f.agent, 0); b.Turns != 2 {
		t.Fatalf("batch = %+v", b)
	}
	size, base, err := f.ing.Spool().Extent("bmc-40003", runID)
	if err != nil || base != start3 || size != parsed {
		t.Fatalf("spool extent = %d %d %v (want base %d size %d)", size, base, err, start3, parsed)
	}
	if n := queryInt(t, f.l, `SELECT spool_transcribed_to FROM runs`); n != start3 {
		t.Fatalf("spool_transcribed_to = %d", n)
	}
	if n := queryInt(t, f.l, `SELECT count(*) FROM events WHERE kind = 'raw_discarded' AND json_extract(attrs, '$.to') = ? AND json_extract(attrs, '$.from') = 0`, start3); n != 1 {
		t.Fatalf("raw_discarded events = %d", n)
	}
	// Ingest goes on after the compaction: turn 3 ends, turn 4 arrives.
	f.scan(t, "{\"type\":\"assistant\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]},\"stop_reason\":\"end_turn\",\"uuid\":\"a3\",\"timestamp\":\"2026-12-01T13:00:59.000Z\",\"sessionId\":\"s\"}\n")
	f.scan(t, blindTurn(4, "check", "ls"))
	if n := queryInt(t, f.l, `SELECT count(*) FROM turns WHERE outcome = 'done'`); n != 4 {
		t.Fatalf("finished turns after compaction = %d", n)
	}
	if n := queryInt(t, f.l, `SELECT spool_parsed_to = spool_size FROM runs`); n != 1 {
		t.Fatal("parse fell behind after compaction")
	}
	raw, _ := os.ReadFile(filepath.Join(f.ing.spool.dir, "bmc-40003", runID+".jsonl"))
	if strings.Contains(string(raw), `"build"`) || !strings.Contains(string(raw), `"check"`) {
		t.Fatal("transcribed bytes still in the spool file")
	}
	if fi, _ := os.Stat(filepath.Join(f.ing.spool.dir, "bmc-40003", runID+".jsonl")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("spool mode = %v", fi.Mode())
	}
	// A restart reads the logical base from the header.
	sp2, _ := NewSpool(f.ing.spool.dir)
	if size2, base2, _ := sp2.Extent("bmc-40003", runID); base2 != start3 || size2 == 0 {
		t.Fatalf("after restart: %d %d", size2, base2)
	}
}

func TestSpoolDiscardAndCap(t *testing.T) {
	sp, _ := NewSpool(t.TempDir())
	n, _ := sp.Append("s", "r", 0, []byte("aaaa\nbbbb\n"))
	if from, to, err := sp.Discard("s", "r", 5); err != nil || from != 0 || to != 5 {
		t.Fatalf("discard: %d %d %v", from, to, err)
	}
	if _, err := sp.Read("s", "r", 0, 5); err == nil {
		t.Fatal("read of discarded bytes succeeded")
	}
	n, err := sp.Append("s", "r", n, []byte("cccc\n"))
	if err != nil || n != 15 {
		t.Fatalf("append after discard: %d %v", n, err)
	}
	if b, _ := sp.Read("s", "r", 5, 15); string(b) != "bbbb\ncccc\n" {
		t.Fatalf("read = %q", b)
	}
	// A torn (uncommitted) append is cut back with logical offsets too.
	if _, err := sp.Append("s", "r", 10, []byte("dddd\n")); err != nil {
		t.Fatal(err)
	}
	if b, _ := sp.Read("s", "r", 5, 100); string(b) != "bbbb\ndddd\n" {
		t.Fatalf("after torn append: %q", b)
	}
	if at, _ := sp.lineBoundaryAfter("s", "r", 7, 15); at != 10 {
		t.Fatalf("line boundary = %d", at)
	}

	// The cap drops the oldest parsed bytes at a line boundary.
	l := openTestLog(t)
	ing, runner, st := CheckerIngest(t, l)
	ing.rawMax = 1500
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		runner.Append(CheckerPath, blindTurn(i, "task", "make"))
		if err := ing.ScanSite(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	var runID string
	var parsed int64
	_ = l.r.QueryRow(`SELECT run_id, spool_parsed_to FROM runs`).Scan(&runID, &parsed)
	size, base, _ := ing.Spool().Extent("bmc-40003", runID)
	if base == 0 || size-base > 1500 || size != parsed {
		t.Fatalf("capped spool: size %d base %d parsed %d", size, base, parsed)
	}
	if b, _ := ing.Spool().Read("bmc-40003", runID, base, base+1); string(b) != "{" {
		t.Fatalf("cap did not cut at a line boundary: %q", b)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM events WHERE kind = 'raw_dropped'`); n == 0 {
		t.Fatal("no raw_dropped event")
	}
	if n := queryInt(t, l, `SELECT count(*) FROM turns WHERE outcome = 'done'`); n != 3 {
		t.Fatalf("turns = %d", n)
	}
}

func TestParseCodexTokens(t *testing.T) {
	for in, want := range map[string]int64{
		"[2026-12-17] codex\nhello\ntokens used\n10,331\n":    10331,
		"tokens used: 1,234\n":                                1234,
		"tokens used\n\n  12,345  \nmore":                     12345,
		"no usage here":                                       0,
		"tokens used\n5\n...\ntokens used\n7,000\nfinished\n": 7000,
	} {
		if got := parseCodexTokens([]byte(in)); got != want {
			t.Errorf("%q: %d, want %d", in, got, want)
		}
	}
}

// TestStenoCodexBackend runs the codex backend against a fake codex
// executable that records its arguments and environment, writes a canned
// reply to the -o file and reports tokens like the real CLI.
func TestStenoCodexBackend(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "codex")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
d=$(dirname "$0")
: > "$d/args"
out=""
prev=""
for a in "$@"; do
  printf '%s\0' "$a" >> "$d/args"
  if [ "$prev" = "-o" ]; then out="$a"; fi
  prev="$a"
done
env > "$d/env"
pwd > "$d/pwd"
ls -ld "$CODEX_HOME" > "$d/home"
cp "$d/reply.json" "$out"
printf 'codex output\ntokens used\n12,345\n'
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TOKEN", "head-login-token-should-not-leak")
	f := newStenoFixture(t, StenoOptions{Backend: "codex", Host: "https://steno.example.invalid/v1", CodexPath: script, Websocket: false})
	ctx := context.Background()
	f.scan(t, blindTurn(1, "build", "make"))
	var turnID, stepID string
	_ = f.l.r.QueryRow(`SELECT turn_id FROM turns`).Scan(&turnID)
	_ = f.l.r.QueryRow(`SELECT step_id FROM steps`).Scan(&stepID)
	reply := fmt.Sprintf(`{"turns":[{"turn_id":%q,"contract":{"inputs":[],"outputs":[],"preconditions":[],"postconditions":[{"text":"make succeeds","clause":"{\"command_succeeds\":\"make\"}"}],"invariants":[],"errors":[]},"steps":[{"step_id":%q,"contract":{"inputs":[],"outputs":[{"text":"compile","clause":null}],"preconditions":[],"postconditions":[],"invariants":[],"errors":[]}}]}]}`, turnID, stepID)
	if err := os.WriteFile(filepath.Join(dir, "reply.json"), []byte(reply), 0o600); err != nil {
		t.Fatal(err)
	}
	b, jobs, err := f.steno.TranscribeNow(ctx, f.agent, 0)
	if err != nil || b.Jobs != 1 || len(jobs) != 1 || jobs[0].Status != JobDone {
		t.Fatalf("codex job: %+v %+v %v %s", b, jobs, err, mustJSON(f.steno.errs))
	}
	if jobs[0].TokensTotal != 12345 || jobs[0].Backend != "codex" || jobs[0].Inserted != 2 {
		t.Fatalf("job = %+v", jobs[0])
	}
	rawArgs, _ := os.ReadFile(filepath.Join(dir, "args"))
	args := strings.Split(strings.TrimSuffix(string(rawArgs), "\x00"), "\x00")
	joined := strings.Join(args, "\n")
	for _, want := range []string{"exec", "--ephemeral", "--skip-git-repo-check", "--sandbox\nread-only",
		"-c\nmodel_provider=steno", "-c\nmodel_providers.steno.name=steno", "-c\nmodel_providers.steno.base_url=\"https://steno.example.invalid/v1\"",
		"-c\nmodel_providers.steno.env_key=LOOM_STENOGRAPHER_KEY", "-c\nmodel_providers.steno.wire_api=responses",
		"-c\nmodel_providers.steno.supports_websockets=false", "--model\ntest-model", "--output-schema", "-o"} {
		if !strings.Contains(joined, want) {
			t.Errorf("codex args lack %q:\n%s", want, joined)
		}
	}
	if last := args[len(args)-1]; !strings.Contains(last, "Loom's stenographer") || !strings.Contains(last, turnID) {
		t.Errorf("prompt argument = %.80q", last)
	}
	if strings.Contains(joined, TestStenoKey) || strings.Contains(joined, "openai_base_url") {
		t.Error("key or built-in provider on the command line")
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	home := ""
	for _, kv := range strings.Split(string(env), "\n") {
		if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
			home = v
		}
		if strings.HasPrefix(kv, "LOOM_TOKEN=") || strings.HasPrefix(kv, "OPENAI_API_KEY=") {
			t.Errorf("codex inherited %s", kv)
		}
	}
	if !strings.Contains(string(env), "LOOM_STENOGRAPHER_KEY="+TestStenoKey) {
		t.Error("key not passed through the environment")
	}
	userHome, _ := os.UserHomeDir()
	if home == "" || strings.HasPrefix(home, filepath.Join(userHome, ".codex")) || !strings.Contains(home, "loom-steno-") {
		t.Errorf("CODEX_HOME = %q", home)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Error("private CODEX_HOME not removed after the call")
	}
	if p, _ := os.ReadFile(filepath.Join(dir, "pwd")); !strings.Contains(string(p), "loom-steno-") {
		t.Errorf("codex ran in %s", p)
	}
	if h, _ := os.ReadFile(filepath.Join(dir, "home")); !strings.HasPrefix(string(h), "drwx------") {
		t.Errorf("CODEX_HOME mode: %s", h)
	}
	if n := queryInt(t, f.l, `SELECT count(*) FROM contracts WHERE scope = 'step' AND kind = 'output' AND text = 'compile' AND clause = ''`); n != 1 {
		t.Fatal("descriptive step output not stored")
	}
}

func TestStenoEnvFromGetenv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	e, err := settings.StenoEnvFromGetenv(get)
	if err != nil || e.Config.Enabled || e.Config.Host != "" || len(e.Set) != 0 {
		t.Fatalf("empty env: %+v %v", e, err)
	}
	o := e.Config
	if o.Backend != "chat" || !o.Websocket || o.Model != "gpt-6-sol" || o.Every != time.Hour || o.EverySteps != 0 || o.MaxInputTokens != 24000 || o.Concurrency != 2 || o.DailyTokens != 2_000_000 {
		t.Fatalf("defaults: %+v", o)
	}
	env["LOOM_STENOGRAPHER_HOST"] = "https://steno.example.invalid/v1"
	env["LOOM_STENOGRAPHER_BACKEND"], env["LOOM_STENOGRAPHER_WEBSOCKET"], env["LOOM_STENOGRAPHER_EVERY"], env["LOOM_STENOGRAPHER_EVERY_STEPS"] = "codex", "false", "30m", "40"
	e, err = settings.StenoEnvFromGetenv(get)
	o = e.Config
	if err != nil || o.Enabled || o.Backend != "codex" || o.Websocket || o.Every != 30*time.Minute || o.EverySteps != 40 || !e.Set["host"] || e.Set["enabled"] {
		t.Fatalf("parsed: %+v %v", e, err)
	}
	env["LOOM_STENOGRAPHER_ENABLED"] = "true"
	if e, _ = settings.StenoEnvFromGetenv(get); !e.Config.Enabled {
		t.Fatal("LOOM_STENOGRAPHER_ENABLED ignored")
	}
	env["LOOM_STENOGRAPHER_BACKEND"] = "vllm"
	if _, err := settings.StenoEnvFromGetenv(get); err == nil {
		t.Fatal("bad backend accepted")
	}
}

func TestDbCKindsForHumanContracts(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	ing, runner, st := CheckerIngest(t, l)
	runner.Append(CheckerPath, ClaudeTurn(1, "/w/sdxl", "main", "build", "make"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	var turnID, stepID string
	_ = l.r.QueryRow(`SELECT turn_id FROM turns`).Scan(&turnID)
	_ = l.r.QueryRow(`SELECT step_id FROM steps`).Scan(&stepID)
	in := func(scope, ref, kind, text, clause string) ContractInput {
		c := ContractInput{Scope: scope, ScopeRef: ref, Kind: kind, Text: text}
		if clause != "" {
			c.Clause = json.RawMessage(clause)
		}
		return c
	}
	good := []ContractInput{
		in(ScopeTurn, turnID, KindInput, "reads the Makefile", ""),
		in(ScopeTurn, turnID, KindInput, "", `{"branch_is":"main"}`),
		in(ScopeTurn, turnID, KindOutput, "make runs", `{"command_succeeds":"make"}`),
		in(ScopeTurn, turnID, KindError, "a failed build is not pushed", `{"no_command":"git push"}`),
		in(ScopeStep, stepID, KindInvariant, "stays in the repo", `{"writes_within":"$cwd"}`),
		in(ScopeStep, stepID, KindError, "non-zero exit is reported", ""),
		in(ScopeStep, stepID, KindExpects, "", `{"command_ran":"make"}`),
	}
	for _, c := range good {
		if _, err := l.CreateContract(ctx, c, HumanAuthor("arthur")); err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	for _, c := range []ContractInput{
		in(ScopeTurn, turnID, KindInput, "x", `{"command_ran":"make"}`),
		in(ScopeTurn, turnID, KindError, "x", `{"probe":{"file_exists":"a"}}`),
		in(ScopeTurn, turnID, KindInvariant, "x", `{"probe":{"file_exists":"a"}}`),
		in(ScopeTurn, turnID, KindOutput, "", ""),
		in(ScopeAgent, "agent-1", KindError, "x", ""),
		in(ScopeTurn, turnID, KindOutput, "two\nlines", ""),
	} {
		if _, err := l.CreateContract(ctx, c, HumanAuthor("arthur")); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
	// Clause-bearing outputs and errors are checked; descriptive items not.
	if n := queryInt(t, l, `SELECT count(*) FROM checks ch JOIN contracts c USING (contract_id) WHERE c.kind IN ('output', 'error', 'input') AND ch.result = 'pass'`); n != 3 {
		t.Fatalf("checked outputs/errors/inputs = %d", n)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks ch JOIN contracts c USING (contract_id) WHERE c.clause = ''`); n != 0 {
		t.Fatal("descriptive item checked")
	}
	// Editing the clause to null makes a contract descriptive.
	cs, _ := l.ListContracts(ctx, ContractQuery{Kind: KindOutput})
	c, err := l.ReviewContractEdit(ctx, cs[0].ID, ReviewEdit, ContractEdit{Clause: json.RawMessage(`null`)}, HumanAuthor("arthur"))
	if err != nil || c.Clause != nil || c.Text != "make runs" || c.Status != StatusEdited {
		t.Fatalf("edit to descriptive: %+v %v", c, err)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ?`, c.ID); n != 0 {
		t.Fatal("descriptive contract still has checks")
	}
	if got := mustJSON(c); !strings.Contains(got, `"clause":null`) || !strings.Contains(got, `"text":"make runs"`) {
		t.Fatalf("json = %s", got)
	}
}

// settingsFixture wires a stenographer to a settings store like main does.
func settingsFixture(t *testing.T, f *stenoFixture) *settings.SettingsStore {
	t.Helper()
	env, _ := settings.StenoEnvFromGetenv(func(string) string { return "" })
	st, err := settings.OpenSettingsStore(filepath.Join(t.TempDir(), "settings.json"), env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := patchJSON(t, st, fmt.Sprintf(`{"stenographer":{"host":%q,"key":%q,"model":"test-model"}}`, f.llm.Srv.URL+"/v1", TestStenoKey)); err != nil {
		t.Fatal(err)
	}
	f.steno.Reconfigure(st.StenoConfig())
	st.OnStenoChange(f.steno.Reconfigure)
	return st
}

func TestStenoSwitchStopsAndResumes(t *testing.T) {
	ctx := context.Background()
	f := newStenoFixture(t, StenoOptions{Every: time.Hour})
	st := settingsFixture(t, f) // switch off (the env default)
	f.scan(t, blindTurn(1, "build", "make"))
	f.steno.started = time.Now().Add(-2 * time.Hour)
	if b, err := f.steno.Pass(ctx); b != nil || err != nil {
		t.Fatalf("pass while off: %+v %v", b, err)
	}
	if _, _, err := f.steno.TranscribeNow(ctx, f.agent, 0); err == nil || !strings.Contains(err.Error(), "switched off") {
		t.Fatalf("transcribe_now while off: %v", err)
	}
	if s, _ := f.steno.Status(ctx); s.Enabled || s.Switch || s.State != "disabled" || s.DisabledReason != "switched off in Settings" || s.Backlog[0].NextDue != nil {
		t.Fatalf("status while off: %+v", s)
	}
	if len(f.llm.requests()) != 0 {
		t.Fatal("backend called while off")
	}
	// On: the schedule restarts from now, so the agent waits one interval.
	if _, err := patchJSON(t, st, `{"stenographer":{"enabled":true}}`); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.steno.Status(ctx); !s.Enabled || !s.Switch || s.State != "idle" {
		t.Fatalf("status when on: %+v", s)
	}
	if b, _ := f.steno.Pass(ctx); b != nil {
		t.Fatal("fired immediately on resume")
	}
	f.steno.mu.Lock()
	f.steno.started = time.Now().Add(-61 * time.Minute)
	f.steno.mu.Unlock()
	if b, _ := f.steno.Pass(ctx); b == nil || b.Jobs != 1 {
		t.Fatalf("pass after resume: %+v", b)
	}
	// Off again: nothing more is sent, even when due.
	f.scan(t, blindTurn(2, "again", "make"))
	if _, err := patchJSON(t, st, `{"stenographer":{"enabled":false}}`); err != nil {
		t.Fatal(err)
	}
	f.steno.mu.Lock()
	f.steno.lastRun[f.agent] = time.Now().Add(-3 * time.Hour)
	f.steno.mu.Unlock()
	if b, _ := f.steno.Pass(ctx); b != nil || len(f.llm.requests()) != 1 {
		t.Fatalf("sent while off: %+v %d", b, len(f.llm.requests()))
	}
	// The budget keeps counting today's tokens across the toggle.
	if s, _ := f.steno.Status(ctx); s.TokensToday != 1500 {
		t.Fatalf("tokens today = %d", s.TokensToday)
	}
}

func TestStenoReconfigureNextPass(t *testing.T) {
	ctx := context.Background()
	f := newStenoFixture(t, StenoOptions{})
	st := settingsFixture(t, f)
	if _, err := patchJSON(t, st, `{"stenographer":{"enabled":true}}`); err != nil {
		t.Fatal(err)
	}
	f.scan(t, blindTurn(1, "one", "make"))
	f.scan(t, blindTurn(2, "two", "make"))
	f.scan(t, blindTurn(3, "three", "make"))
	if b, _, err := f.steno.TranscribeNow(ctx, f.agent, 1); err != nil || b.Jobs != 1 {
		t.Fatalf("first: %+v %v", b, err)
	}
	// New host and model: the next request goes to the new endpoint.
	llm2 := NewFakeLLM(t)
	if _, err := patchJSON(t, st, fmt.Sprintf(`{"stenographer":{"host":%q,"model":"model-2","daily_tokens":50000}}`, llm2.Srv.URL+"/v1")); err != nil {
		t.Fatal(err)
	}
	_, jobs, err := f.steno.TranscribeNow(ctx, f.agent, 1)
	if err != nil || len(jobs) != 1 || jobs[0].Model != "model-2" || jobs[0].Status != JobDone {
		t.Fatalf("second: %+v %v", jobs, err)
	}
	if len(f.llm.requests()) != 1 || len(llm2.requests()) != 1 || !strings.Contains(llm2.requests()[0], `"model":"model-2"`) {
		t.Fatalf("requests: old %d new %d", len(f.llm.requests()), len(llm2.requests()))
	}
	if s, _ := f.steno.Status(ctx); s.Model != "model-2" || s.DailyTokens != 50000 || s.TokensToday != 3000 {
		t.Fatalf("status: %+v", s)
	}
	// Backend: codex without an executable disables with a reason; with one
	// it becomes the backend of the next job.
	lookPathOrig := lookPath
	lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	defer func() { lookPath = lookPathOrig }()
	if _, err := patchJSON(t, st, `{"stenographer":{"backend":"codex"}}`); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.steno.Status(ctx); s.Enabled || !s.Switch || !strings.Contains(s.DisabledReason, "codex") || s.Backend != "codex" {
		t.Fatalf("codex without executable: %+v", s)
	}
	lookPath = func(string) (string, error) { return "/bin/false", nil }
	if _, err := patchJSON(t, st, `{"stenographer":{"websocket":false}}`); err != nil {
		t.Fatal(err)
	}
	if rt := f.steno.rt.Load(); !rt.active() || rt.backend.name() != "codex" || rt.backend.(*codexBackend).websocket {
		t.Fatalf("codex runtime: %+v", rt)
	}
	if _, err := patchJSON(t, st, `{"reset":["backend","websocket"]}`); err != nil || f.steno.rt.Load().backend.name() != "chat" {
		t.Fatalf("back to chat: %v", err)
	}
}

func TestStenoLastSuccess(t *testing.T) {
	ctx := context.Background()
	f := newStenoFixture(t, StenoOptions{})
	if s, _ := f.steno.Status(ctx); s.LastSuccessAt != nil || !strings.Contains(mustJSON(s), `"last_success_at":null`) {
		t.Fatalf("never: %+v", s.LastSuccessAt)
	}
	f.scan(t, blindTurn(1, "one", "make"))
	f.scan(t, blindTurn(2, "two", "make"))
	f.scan(t, blindTurn(3, "three", "make"))
	if b, _, _ := f.steno.TranscribeNow(ctx, f.agent, 1); b.Jobs != 1 {
		t.Fatal("first job")
	}
	s, _ := f.steno.Status(ctx)
	first := s.LastSuccessAt
	if first == nil || time.Since(*first) > time.Minute || s.RecentJobs[0].Finished == nil || !s.RecentJobs[0].Finished.Equal(*first) {
		t.Fatalf("after a done job: %v %+v", first, s.RecentJobs)
	}
	// A failed job does not move it; a later done job does.
	f.llm.status = http.StatusTooManyRequests
	time.Sleep(5 * time.Millisecond)
	_, _, _ = f.steno.TranscribeNow(ctx, f.agent, 1)
	if s, _ := f.steno.Status(ctx); !s.LastSuccessAt.Equal(*first) || s.RecentJobs[0].Status != JobError {
		t.Fatalf("after an error: %v", s.LastSuccessAt)
	}
	f.llm.status = 0
	_, _, _ = f.steno.TranscribeNow(ctx, f.agent, 1)
	if s, _ := f.steno.Status(ctx); s.LastSuccessAt == nil || !s.LastSuccessAt.After(*first) {
		t.Fatalf("after a second done job: %v vs %v", s.LastSuccessAt, first)
	}
}

// TestStenoTranscribeBacklog: the backlog-wide trigger starts every backlog
// agent at once (asynchronously), and a second call has nothing left to send.
func TestStenoTranscribeBacklog(t *testing.T) {
	ctx := context.Background()
	off := newStenoFixture(t, StenoOptions{Off: true})
	if _, err := off.steno.TranscribeBacklog(ctx); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("backlog run while switched off: %v", err)
	}

	f := newStenoFixture(t, StenoOptions{})
	f.scan(t, blindTurn(1, "build the sdxl server", "make", "pytest -q#fail"))
	started, err := f.steno.TranscribeBacklog(ctx)
	if err != nil || len(started) != 1 || started[0].AgentID != f.agent || started[0].Turns != 1 {
		t.Fatalf("started = %+v, %v", started, err)
	}
	f.steno.Close() // waits for the background run
	if reqs := f.llm.requests(); len(reqs) != 1 {
		t.Fatalf("requests = %d", len(reqs))
	}
	st, err := f.steno.Status(ctx)
	if err != nil || len(st.Backlog) != 0 || st.LastBatch == nil || st.LastBatch.Cause != "backlog_now" || st.LastBatch.Jobs != 1 {
		t.Fatalf("status after backlog run: %+v %v", st, err)
	}
	again, err := f.steno.TranscribeBacklog(ctx)
	if err != nil || len(again) != 0 {
		t.Fatalf("second run = %+v, %v", again, err)
	}
	f.steno.Close()
	if reqs := f.llm.requests(); len(reqs) != 1 {
		t.Fatalf("second run sent %d more requests", len(reqs)-1)
	}
}
