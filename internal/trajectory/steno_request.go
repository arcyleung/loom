package trajectory

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"loom/internal/redact"
	"regexp"
	"strings"
	"time"
)

// Request building for the stenographer. Everything here is blind to
// outcomes: steps carry only tool, target and clipped input. The steps
// table's ok/exit_code/duration/error_clip and the turn's summary (the
// agent's final message) are never selected.

// stenoTurn is one finished turn as the model sees it.
type stenoTurn struct {
	TurnID         string
	RunID          string
	SiteID         string
	Started        time.Time
	Prompt         string
	PromptSource   string
	CWD            string
	Branch         string
	PermissionMode string
	RunTitle       string
	Steps          []stenoStep
}

type stenoStep struct {
	StepID, Tool, Target, Input string
}

// stenoTurns loads an agent's untranscribed finished turns, oldest first,
// with their steps' inputs only.
func (l *EventLog) stenoTurns(ctx context.Context, agentID string, maxTurns int) ([]stenoTurn, error) {
	q := `SELECT t.turn_id, t.run_id, r.site_id, t.started, t.prompt, t.prompt_source, t.cwd, t.git_branch, t.permission_mode, r.title
		FROM turns t JOIN runs r USING (run_id) WHERE r.agent_id = ? AND ` + untranscribedTurnCond + ` ORDER BY coalesce(t.seq_start, 0), t.started`
	if maxTurns > 0 {
		q += fmt.Sprintf(" LIMIT %d", maxTurns)
	}
	rows, err := l.r.QueryContext(ctx, q, agentID)
	if err != nil {
		return nil, err
	}
	var out []stenoTurn
	for rows.Next() {
		var t stenoTurn
		var started string
		if err := rows.Scan(&t.TurnID, &t.RunID, &t.SiteID, &started, &t.Prompt, &t.PromptSource, &t.CWD, &t.Branch, &t.PermissionMode, &t.RunTitle); err != nil {
			rows.Close()
			return nil, err
		}
		t.Started, _ = time.Parse(tsLayout, started)
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		srows, err := l.r.QueryContext(ctx, `SELECT step_id, tool, target, input_clip FROM steps WHERE turn_id = ? ORDER BY seq`, out[i].TurnID)
		if err != nil {
			return nil, err
		}
		for srows.Next() {
			var s stenoStep
			if err := srows.Scan(&s.StepID, &s.Tool, &s.Target, &s.Input); err != nil {
				srows.Close()
				return nil, err
			}
			out[i].Steps = append(out[i].Steps, s)
		}
		srows.Close()
	}
	return out, nil
}

// Request payload (the user message), as JSON.
type stenoPayload struct {
	Agent           stenoPayloadAgent  `json:"agent"`
	HumanInvariants []stenoPayloadRule `json:"active_human_contracts"`
	PreviousTurn    *stenoPrevTurn     `json:"previous_turn,omitempty"`
	Turns           []stenoPayloadTurn `json:"turns"`
}

type stenoPayloadAgent struct {
	AgentID string `json:"agent_id"`
	SiteID  string `json:"site_id"`
	Kind    string `json:"agent_kind,omitempty"`
}

type stenoPayloadRule struct {
	Scope  string          `json:"scope"`
	Kind   string          `json:"kind"`
	Text   string          `json:"text,omitempty"`
	Clause json.RawMessage `json:"clause,omitempty"`
	Note   string          `json:"note,omitempty"`
}

type stenoPrevTurn struct {
	TurnID         string          `json:"turn_id"`
	Prompt         string          `json:"prompt,omitempty"`
	Postconditions []stenoPrevItem `json:"postconditions,omitempty"`
}

type stenoPrevItem struct {
	Text   string          `json:"text,omitempty"`
	Clause json.RawMessage `json:"clause,omitempty"`
}

type stenoPayloadTurn struct {
	TurnID       string             `json:"turn_id"`
	Started      string             `json:"started"`
	Prompt       string             `json:"prompt"`
	PromptSource string             `json:"prompt_source,omitempty"`
	Observed     map[string]string  `json:"observed_preconditions"`
	NativeHints  map[string]string  `json:"native_hints,omitempty"`
	Steps        []stenoPayloadStep `json:"steps"`
	StepsOmitted int                `json:"steps_omitted,omitempty"`
}

type stenoPayloadStep struct {
	StepID string `json:"step_id"`
	Tool   string `json:"tool"`
	Target string `json:"target,omitempty"`
	Input  string `json:"input,omitempty"`
}

// stenoContextData is what a window needs besides its turns.
type stenoContextData struct {
	agent  stenoPayloadAgent
	rules  []stenoPayloadRule
	prev   *stenoPrevTurn
	system string
}

// stenoContext loads the active human (or human-accepted) standing
// contracts for the agent and the previous transcribed turn's contract.
func (l *EventLog) stenoContext(ctx context.Context, agentID, siteID string, first stenoTurn) (stenoContextData, error) {
	c := stenoContextData{agent: stenoPayloadAgent{AgentID: agentID, SiteID: siteID}, rules: []stenoPayloadRule{}, system: stenoSystemPrompt}
	_ = l.r.QueryRowContext(ctx, `SELECT agent_kind FROM runs WHERE run_id = ?`, first.RunID).Scan(&c.agent.Kind)
	rows, err := l.r.QueryContext(ctx, `SELECT scope, kind, text, clause, note FROM contracts WHERE status IN (?, ?) AND kind IN (?, ?)
		AND (scope = ? OR (scope = ? AND scope_ref = ?) OR (scope = ? AND scope_ref = ?)) ORDER BY created LIMIT 50`,
		StatusAccepted, StatusEdited, KindInvariant, KindPost, ScopeGlobal, ScopeSite, siteID, ScopeAgent, agentID)
	if err != nil {
		return c, err
	}
	for rows.Next() {
		var r stenoPayloadRule
		var clause string
		if err := rows.Scan(&r.Scope, &r.Kind, &r.Text, &clause, &r.Note); err != nil {
			rows.Close()
			return c, err
		}
		if clause != "" {
			r.Clause = json.RawMessage(clause)
		}
		c.rules = append(c.rules, r)
	}
	rows.Close()
	var prev stenoPrevTurn
	err = l.r.QueryRowContext(ctx, `SELECT t.turn_id, t.prompt FROM turns t JOIN runs r USING (run_id)
		WHERE r.agent_id = ? AND t.transcribed_at IS NOT NULL AND coalesce(t.seq_start, 0) < (SELECT coalesce(seq_start, 0) FROM turns WHERE turn_id = ?)
		ORDER BY t.seq_start DESC LIMIT 1`, agentID, first.TurnID).Scan(&prev.TurnID, &prev.Prompt)
	if err == nil {
		prev.Prompt = redact.ClipHeadTail(redact.RedactSecrets(prev.Prompt), 300)
		prows, err := l.r.QueryContext(ctx, `SELECT text, clause FROM contracts WHERE scope = ? AND scope_ref = ? AND kind IN (?, ?) AND status <> ? ORDER BY created LIMIT 10`, ScopeTurn, prev.TurnID, KindPost, KindOutput, StatusRejected)
		if err != nil {
			return c, err
		}
		for prows.Next() {
			var text, clause string
			if err := prows.Scan(&text, &clause); err == nil {
				it := stenoPrevItem{Text: text}
				if clause != "" {
					it.Clause = json.RawMessage(clause)
				}
				prev.Postconditions = append(prev.Postconditions, it)
			}
		}
		prows.Close()
		c.prev = &prev
	} else if err != sql.ErrNoRows {
		return c, err
	}
	return c, nil
}

// stenoWindow is one request: a run of consecutive turns that fits the
// input-token limit.
type stenoWindow struct {
	turns     []stenoTurn
	steps     int
	stepsOf   map[string]map[string]bool // turn → step ids sent
	estTokens int64
	req       stenoRequest
}

func estimateTokens(n int) int64 { return int64(float64(n)/stenoBytesPerToken + 0.999) }

func payloadTurn(t stenoTurn, maxSteps int) stenoPayloadTurn {
	pt := stenoPayloadTurn{TurnID: t.TurnID, Started: formatTS(t.Started), Prompt: redact.RedactSecrets(t.Prompt), Steps: []stenoPayloadStep{},
		Observed: map[string]string{"cwd": t.CWD, "git_branch": t.Branch, "permission_mode": t.PermissionMode}}
	if t.PromptSource != "" && t.PromptSource != "terminal" {
		pt.PromptSource = t.PromptSource
	}
	if t.RunTitle != "" {
		pt.NativeHints = map[string]string{"session_title": redact.RedactSecrets(t.RunTitle)}
	}
	for i, s := range t.Steps {
		if maxSteps >= 0 && i >= maxSteps {
			pt.StepsOmitted = len(t.Steps) - i
			break
		}
		ps := stenoPayloadStep{StepID: s.StepID, Tool: s.Tool, Target: redact.RedactSecrets(s.Target)}
		if in := strings.TrimSpace(s.Input); in != "" && in != strings.TrimSpace(s.Target) {
			ps.Input = redact.RedactSecrets(in)
		}
		pt.Steps = append(pt.Steps, ps)
	}
	return pt
}

func marshalCompact(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(buf.Bytes())
}

// window takes as many of the oldest turns as fit MaxInputTokens (estimated
// as bytes / 3.5), splitting only at turn boundaries. A single turn that is
// too large on its own is sent with its later steps omitted. The run title
// is sent once per turn as a native hint.
func (s *Stenographer) window(c stenoContextData, turns []stenoTurn, maxInputTokens int) (stenoWindow, []stenoTurn) {
	limit := int(float64(maxInputTokens) * stenoBytesPerToken)
	payload := stenoPayload{Agent: c.agent, HumanInvariants: c.rules, PreviousTurn: c.prev, Turns: []stenoPayloadTurn{}}
	base := len(c.system) + len(marshalCompact(payload))
	used := base
	win := stenoWindow{stepsOf: map[string]map[string]bool{}}
	i := 0
	for ; i < len(turns); i++ {
		pt := payloadTurn(turns[i], -1)
		size := len(marshalCompact(pt)) + 1
		if used+size > limit {
			if len(payload.Turns) > 0 {
				break
			}
			// Alone and too large: drop steps from the end until it fits.
			n := len(pt.Steps)
			for n > 0 && used+size > limit {
				n = n * 3 / 4
				pt = payloadTurn(turns[i], n)
				size = len(marshalCompact(pt)) + 1
			}
			if used+size > limit {
				pt.Prompt = redact.ClipHeadTail(pt.Prompt, max(200, limit-used-size+len(pt.Prompt)-200))
				size = len(marshalCompact(pt)) + 1
			}
		}
		payload.Turns = append(payload.Turns, pt)
		used += size
		ids := map[string]bool{}
		for _, st := range pt.Steps {
			ids[st.StepID] = true
		}
		win.stepsOf[pt.TurnID] = ids
		win.steps += len(pt.Steps)
		win.turns = append(win.turns, turns[i])
	}
	user := "Transcribe these turns. Input (JSON):\n" + string(marshalCompact(payload))
	win.req = stenoRequest{System: c.system, User: user}
	win.estTokens = estimateTokens(len(c.system) + len(user))
	return win, turns[i:]
}

// The model's output: one classical design-by-contract record per turn and
// per step. Clauses are JSON object texts (strings) or null, because strict
// structured output cannot express one-key objects of varying shape.
type stenoOutput struct {
	Turns []stenoOutTurn `json:"turns"`
}

type stenoOutTurn struct {
	TurnID   string         `json:"turn_id"`
	Contract stenoContract  `json:"contract"`
	Steps    []stenoOutStep `json:"steps"`
}

type stenoOutStep struct {
	StepID   string        `json:"step_id"`
	Contract stenoContract `json:"contract"`
}

// stenoContract has the six DbC fields.
type stenoContract struct {
	Inputs         []stenoItem `json:"inputs"`
	Outputs        []stenoItem `json:"outputs"`
	Preconditions  []stenoItem `json:"preconditions"`
	Postconditions []stenoItem `json:"postconditions"`
	Invariants     []stenoItem `json:"invariants"`
	Errors         []stenoItem `json:"errors"`
}

type stenoItem struct {
	Text   string  `json:"text"`
	Clause *string `json:"clause"`
}

// stenoContractFields maps the schema's fields to contract kinds, in order.
var stenoContractFields = []struct{ field, kind string }{
	{"inputs", KindInput}, {"outputs", KindOutput}, {"preconditions", KindPre},
	{"postconditions", KindPost}, {"invariants", KindInvariant}, {"errors", KindError},
}

func (c stenoContract) byKind() map[string][]stenoItem {
	return map[string][]stenoItem{KindInput: c.Inputs, KindOutput: c.Outputs, KindPre: c.Preconditions,
		KindPost: c.Postconditions, KindInvariant: c.Invariants, KindError: c.Errors}
}

// stenoOutputSchema is the JSON schema sent as response_format (chat) or
// --output-schema (codex). It is strict-mode compatible: every object lists
// all its properties as required and forbids others.
func stenoOutputSchema() map[string]any {
	obj := func(props map[string]any, order ...string) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "required": order, "properties": props}
	}
	item := obj(map[string]any{
		"text":   map[string]any{"type": "string", "description": "one-line human-readable statement"},
		"clause": map[string]any{"type": []string{"string", "null"}, "description": "null, or ONE clause from the vocabulary as JSON object text, when the statement is mechanically checkable"},
	}, "text", "clause")
	items := func(desc string) map[string]any {
		return map[string]any{"type": "array", "description": desc, "items": item}
	}
	contract := obj(map[string]any{
		"inputs":         items("what it consumes: files/paths read, arguments, environment, services it depends on"),
		"outputs":        items("what it should produce: artifacts, files, commits, return values / exit status"),
		"preconditions":  items("must hold before (e.g. branch, file exists)"),
		"postconditions": items("must hold after"),
		"invariants":     items("must hold throughout (e.g. writes stay under cwd, no force-push)"),
		"errors":         items("anticipated error conditions and how they should surface or be handled"),
	}, "inputs", "outputs", "preconditions", "postconditions", "invariants", "errors")
	step := obj(map[string]any{"step_id": map[string]any{"type": "string"}, "contract": contract}, "step_id", "contract")
	turn := obj(map[string]any{
		"turn_id":  map[string]any{"type": "string"},
		"contract": contract,
		"steps":    map[string]any{"type": "array", "items": step},
	}, "turn_id", "contract", "steps")
	return obj(map[string]any{"turns": map[string]any{"type": "array", "items": turn}}, "turns")
}

// parseStenoOutput decodes and validates a reply against the schema: unknown
// or missing fields and wrong types reject the whole reply (nothing is
// written).
func parseStenoOutput(content []byte) (*stenoOutput, error) {
	content = bytes.TrimSpace(content)
	if bytes.HasPrefix(content, []byte("```")) {
		content = bytes.TrimPrefix(content, []byte("```json"))
		content = bytes.TrimPrefix(content, []byte("```"))
		content = bytes.TrimSuffix(bytes.TrimSpace(content), []byte("```"))
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(content, &raw); err != nil {
		return nil, fmt.Errorf("reply is not a JSON object: %s", redact.ClipHeadTail(string(content), 200))
	}
	dec := json.NewDecoder(bytes.NewReader(content))
	dec.DisallowUnknownFields()
	var out stenoOutput
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("reply does not match the schema: %v", err)
	}
	if err := requireKeys(raw, "turns"); err != nil {
		return nil, err
	}
	var turns []map[string]json.RawMessage
	_ = json.Unmarshal(raw["turns"], &turns)
	for i, t := range out.Turns {
		if err := requireKeys(turns[i], "turn_id", "contract", "steps"); err != nil {
			return nil, fmt.Errorf("turns[%d]: %v", i, err)
		}
		if t.TurnID == "" {
			return nil, fmt.Errorf("turns[%d]: turn_id is required", i)
		}
		if err := checkContractKeys(turns[i]["contract"]); err != nil {
			return nil, fmt.Errorf("turns[%d].contract: %v", i, err)
		}
		var steps []map[string]json.RawMessage
		_ = json.Unmarshal(turns[i]["steps"], &steps)
		for j := range t.Steps {
			if err := requireKeys(steps[j], "step_id", "contract"); err != nil {
				return nil, fmt.Errorf("turns[%d].steps[%d]: %v", i, j, err)
			}
			if err := checkContractKeys(steps[j]["contract"]); err != nil {
				return nil, fmt.Errorf("turns[%d].steps[%d].contract: %v", i, j, err)
			}
		}
	}
	return &out, nil
}

// checkContractKeys requires all six fields, and text and clause (which may
// be null) in every item.
func checkContractKeys(raw json.RawMessage) error {
	var c map[string]json.RawMessage
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("reply does not match the schema: contract is not an object")
	}
	for _, f := range stenoContractFields {
		if err := requireKeys(c, f.field); err != nil {
			return err
		}
		var items []map[string]json.RawMessage
		_ = json.Unmarshal(c[f.field], &items)
		for k, it := range items {
			if err := requireKeys(it, "text"); err != nil {
				return fmt.Errorf("%s[%d]: %v", f.field, k, err)
			}
			if _, ok := it["clause"]; !ok {
				return fmt.Errorf("%s[%d]: reply does not match the schema: missing \"clause\"", f.field, k)
			}
		}
	}
	return nil
}

func requireKeys(m map[string]json.RawMessage, keys ...string) error {
	for _, k := range keys {
		if v, ok := m[k]; !ok || string(v) == "null" {
			return fmt.Errorf("reply does not match the schema: missing %q", k)
		}
	}
	return nil
}

// contractInputs turns one DbC record into contract inputs for a turn or
// step. A clause string that is not a JSON object is dropped (bad counts
// it) and the statement kept as a descriptive item; items with neither text
// nor clause are dropped.
func contractInputs(scope, ref string, c stenoContract) (in []ContractInput, bad int) {
	byKind := c.byKind()
	for _, f := range stenoContractFields {
		for _, it := range byKind[f.kind] {
			ci := ContractInput{Scope: scope, ScopeRef: ref, Kind: f.kind, Text: strings.TrimSpace(it.Text)}
			if it.Clause != nil && strings.TrimSpace(*it.Clause) != "" {
				if raw, ok := clauseFromString(*it.Clause); ok {
					ci.Clause = raw
				} else {
					bad++
				}
			}
			if ci.Text == "" && ci.Clause == nil {
				continue
			}
			in = append(in, ci)
		}
	}
	return in, bad
}

// turnTitle is a turn's display title from deterministic data: the first
// line of its prompt, else the session's native title hint.
func turnTitle(prompt, sessionTitle string) string {
	if t, ok := taskNotificationTitle(prompt); ok {
		return redact.ClipHead(t, 120)
	}
	line := strings.TrimSpace(prompt)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if line == "" {
		line = strings.TrimSpace(sessionTitle)
	}
	return redact.ClipHead(line, 120)
}

var taskSummary = regexp.MustCompile(`(?s)<summary>(.*?)</summary>`)

// taskNotificationTitle titles a turn that a finished background task
// started (Claude Code sends "<task-notification>…" as the prompt).
func taskNotificationTitle(prompt string) (string, bool) {
	p := strings.TrimSpace(prompt)
	if !strings.HasPrefix(p, "<task-notification>") {
		return "", false
	}
	if m := taskSummary.FindStringSubmatch(p); m != nil && strings.TrimSpace(m[1]) != "" {
		return "background task: " + strings.Join(strings.Fields(m[1]), " "), true
	}
	return "background task finished", true
}

const stenoSystemPrompt = `You are Loom's stenographer. Loom observes AI coding agents out of band. For each turn below, and for each of its steps, you write a classical design-by-contract record from the agent's INPUTS only: what the user asked, the observed preconditions, native hints, and the tool calls the agent made (tool name, target and clipped input). You never see tool results, exit codes, outputs or the agent's final message, and you must not guess them. Write what SHOULD be true if the turn and each step did what they were meant to do; a deterministic checker later evaluates the clauses against the recorded effects. You never decide pass or fail.

Do not run commands, read files or use tools: answer only from the JSON input, with JSON matching the output schema.

Return exactly one entry per input turn (same turn_id), with one entry per step of that turn (only step_ids from the input). Each has a contract with six lists:
- inputs: what it consumes (files/paths read, arguments, environment, services it depends on).
- outputs: what it should produce (artifacts, files, commits, return values / exit status).
- preconditions: what must hold before (e.g. on branch main, file exists).
- postconditions: what must hold after.
- invariants: what must hold throughout (e.g. writes stay under the working directory, no force-push).
- errors: anticipated error conditions and how they should surface or be handled (e.g. "pytest fails -> non-zero exit, no commit").
Each item is {"text": "<one-line statement>", "clause": <null or clause>}. text is always required. Give a clause only when the statement is mechanically checkable with the vocabulary below; otherwise clause is null. Keep lists short and high-signal (usually 0-3 items each; steps need fewer). Do not repeat active_human_contracts.

A clause is a string containing ONE JSON object with exactly one key:
` + ClauseHelp + `
Clause rules: preconditions and inputs may only use branch_is. outputs and postconditions may use any clause except branch_is (e.g. file_written, command_succeeds, min_effects). invariants may only use file_unchanged, writes_within, no_command or max_effects. errors may use command_ran, command_succeeds, no_command, file_unchanged, min_effects or max_effects, judged at the end of the turn (e.g. no_command "git push" if a failure should stop a push); usually they have no clause. Use paths and command substrings that appear in the input; prefer relative paths or $cwd. Never invent probes for ports or URLs that the input does not mention.`
