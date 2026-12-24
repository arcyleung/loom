package trajectory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"loom/internal/redact"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The deterministic parser turns transcript lines (Claude Code JSONL or Codex
// rollouts) into trajectory operations: turns, steps (tool calls paired with
// their results) and effects. It is incremental: its state between scans is
// kept in runs.parse_state. Everything it keeps is already redacted and
// clipped, because parse_state is stored in SQLite too.

// Event kinds written by the parser.
const (
	EventTurnStart = "turn_start"
	EventTurnEnd   = "turn_end"
	EventStep      = "step"
	EventArtifact  = "artifact"
)

// Turn outcomes.
const (
	OutcomeRunning     = "running"
	OutcomeDone        = "done"
	OutcomeAborted     = "aborted"
	OutcomeInterrupted = "interrupted"
)

type parseState struct {
	Turn     *turnState              `json:"turn,omitempty"`
	LastTurn *turnState              `json:"last_turn,omitempty"` // closed; late records attach to it
	Pending  map[string]*pendingStep `json:"pending,omitempty"`   // by tool call id
	Count    int                     `json:"count"`
	Steps    int                     `json:"steps"`
	CWD      string                  `json:"cwd,omitempty"`
	// CodexTasks is set once a Codex task_started was seen; from then on
	// turns are delimited by task events only.
	CodexTasks bool `json:"codex_tasks,omitempty"`
	// Message is the grok agent message being streamed in chunks.
	Message string `json:"message,omitempty"`
	// Calls are agy tool calls awaiting their results, which carry no id and
	// arrive in call order. Tasks maps agy background task ids to calls.
	Calls []string          `json:"calls,omitempty"`
	Tasks map[string]string `json:"tasks,omitempty"`
}

type turnState struct {
	ID             string    `json:"id"`
	Native         string    `json:"native,omitempty"` // Claude promptId / Codex turn_id
	Emitted        bool      `json:"emitted,omitempty"`
	Started        time.Time `json:"started"`
	Prompt         string    `json:"prompt,omitempty"`
	CWD            string    `json:"cwd,omitempty"`
	GitBranch      string    `json:"git_branch,omitempty"`
	PermissionMode string    `json:"permission_mode,omitempty"`
	Summary        string    `json:"summary,omitempty"`
	Interrupted    bool      `json:"interrupted,omitempty"`
	// SpoolStart is the logical spool offset of the line that started the
	// turn, so the spool can be discarded up to the first untranscribed turn.
	SpoolStart int64  `json:"spool_start,omitempty"`
	promptRaw  string // unredacted, only for matching logged sends; never stored
}

type pendingStep struct {
	StepID   string   `json:"step_id"`
	TurnID   string   `json:"turn_id"`
	Kind     string   `json:"kind"`
	Tool     string   `json:"tool"`
	Target   string   `json:"target,omitempty"`
	Commands []string `json:"commands,omitempty"`
	Paths    []string `json:"paths,omitempty"`
}

type stepRow struct {
	ID, TurnID string
	TS         time.Time
	Tool       string
	Target     string
	Input      string
	OK         *bool
	ExitCode   *int
	DurationMs *int64
	Error      string
}

type effectRow struct {
	StepID   string
	TurnID   string
	TS       time.Time
	Kind     string
	Target   string
	Basename string
	Detail   map[string]any
	Commit   string
}

type trajOp struct {
	Kind    string // turn_start, turn_end, turn_summary, step, step_result, artifact
	TS      time.Time
	Turn    turnState
	Outcome string
	Step    stepRow
	Effect  effectRow
}

type trajParser struct {
	runID  string
	agent  string // claude | codex | grok | agy
	st     *parseState
	redact bool
	ops    []trajOp
	title  string
	// base is the logical spool offset of the data being parsed; cur is the
	// offset of the current line.
	base, cur int64
}

func newTrajParser(runID, agent string, st *parseState, redact bool) *trajParser {
	if st.Pending == nil {
		st.Pending = map[string]*pendingStep{}
	}
	return &trajParser{runID: runID, agent: agent, st: st, redact: redact}
}

func (p *trajParser) clean(s string, n int) string {
	if p.redact {
		s = redact.RedactSecrets(s)
	}
	return redact.ClipHeadTail(s, n)
}

// parse handles complete lines; malformed lines (e.g. a torn write) are
// skipped.
func (p *trajParser) parse(data []byte) {
	off := p.base
	for _, line := range bytes.Split(data, []byte("\n")) {
		p.cur = off
		off += int64(len(line)) + 1
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var r map[string]any
		if err := json.Unmarshal(line, &r); err != nil {
			continue
		}
		switch p.agent {
		case "codex":
			p.codexLine(r)
		case "grok":
			p.grokLine(r)
		case "agy":
			p.agyLine(r)
		default:
			p.claudeLine(r)
		}
	}
}

// --- shared turn/step bookkeeping ---

func (p *trajParser) startTurn(native string, ts time.Time) *turnState {
	p.st.Count++
	t := &turnState{ID: fmt.Sprintf("%s:t%d", p.runID, p.st.Count), Native: native, Started: ts, CWD: p.st.CWD, SpoolStart: p.cur}
	// Results for tool calls of earlier turns will not come any more.
	p.st.Pending = map[string]*pendingStep{}
	p.st.Turn = t
	return t
}

func (p *trajParser) emitStart(t *turnState) {
	if t.Emitted {
		return
	}
	t.Emitted = true
	p.ops = append(p.ops, trajOp{Kind: EventTurnStart, TS: t.Started, Turn: *t})
}

func (p *trajParser) closeTurn(ts time.Time, outcome string) {
	t := p.st.Turn
	if t == nil {
		return
	}
	p.emitStart(t)
	if outcome == "" {
		outcome = OutcomeDone
		if t.Interrupted {
			outcome = OutcomeInterrupted
		}
	}
	if ts.Before(t.Started) {
		ts = t.Started
	}
	p.ops = append(p.ops, trajOp{Kind: EventTurnEnd, TS: ts, Turn: *t, Outcome: outcome})
	p.st.LastTurn, p.st.Turn = t, nil
}

// stepTurn is the turn a new step belongs to: the open one, else the last
// closed one, else an implicit turn (a transcript picked up mid-way).
func (p *trajParser) stepTurn(ts time.Time) *turnState {
	if t := p.st.Turn; t != nil {
		p.emitStart(t)
		return t
	}
	if p.st.LastTurn != nil {
		return p.st.LastTurn
	}
	t := p.startTurn("", ts)
	p.emitStart(t)
	return t
}

func (p *trajParser) setSummary(text string, ts time.Time) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if t := p.st.Turn; t != nil {
		t.Summary = p.clean(text, redact.ClipSummary)
		return
	}
	if t := p.st.LastTurn; t != nil {
		t.Summary = p.clean(text, redact.ClipSummary)
		p.ops = append(p.ops, trajOp{Kind: "turn_summary", TS: ts, Turn: *t})
	}
}

func (p *trajParser) hasPending(turnID string) bool {
	for _, ps := range p.st.Pending {
		if ps.TurnID == turnID {
			return true
		}
	}
	return false
}

// addStep records a tool call. target, input and commands are raw here and
// are redacted and clipped before they are kept.
func (p *trajParser) addStep(callID, tool, kind, target, input string, commands, paths []string, ts time.Time) {
	t := p.stepTurn(ts)
	p.st.Steps++
	id := fmt.Sprintf("%s:s%d", p.runID, p.st.Steps)
	if callID != "" {
		id = p.runID + ":" + callID
	}
	ps := &pendingStep{StepID: id, TurnID: t.ID, Kind: kind, Tool: tool, Target: p.clean(target, redact.ClipTarget)}
	for _, c := range commands {
		ps.Commands = append(ps.Commands, p.clean(c, 4*redact.ClipCommand))
	}
	for _, path := range paths {
		ps.Paths = append(ps.Paths, p.clean(path, redact.ClipTarget))
	}
	if callID != "" {
		p.st.Pending[callID] = ps
	}
	p.ops = append(p.ops, trajOp{Kind: EventStep, TS: ts, Step: stepRow{ID: id, TurnID: t.ID, TS: ts, Tool: tool, Target: ps.Target, Input: p.clean(input, redact.ClipCommand)}})
	if callID == "" {
		p.finish(ps, true, nil, nil, "", "", ts)
	}
}

// finishStep pairs a result with its call. output is read for effects (a
// commit SHA) and never stored; only errText is kept, clipped.
func (p *trajParser) finishStep(callID string, ok bool, exit *int, durMs *int64, errText, output string, ts time.Time) {
	ps, found := p.st.Pending[callID]
	if !found {
		return
	}
	delete(p.st.Pending, callID)
	p.finish(ps, ok, exit, durMs, errText, output, ts)
}

func (p *trajParser) finish(ps *pendingStep, ok bool, exit *int, durMs *int64, errText, output string, ts time.Time) {
	okv := ok
	row := stepRow{ID: ps.StepID, TurnID: ps.TurnID, TS: ts, OK: &okv, ExitCode: exit, DurationMs: durMs}
	if !ok {
		row.Error = p.clean(strings.TrimSpace(errText), redact.ClipError)
	}
	p.ops = append(p.ops, trajOp{Kind: "step_result", TS: ts, Step: row})
	for _, e := range stepEffects(ps, ok, exit, output) {
		target := redact.ClipHeadTail(e.Target, redact.ClipTarget)
		p.ops = append(p.ops, trajOp{Kind: EventArtifact, TS: ts, Effect: effectRow{StepID: ps.StepID, TurnID: ps.TurnID, TS: ts, Kind: e.Kind, Target: target, Basename: effectBasename(e.Kind, target), Detail: e.Detail, Commit: e.Commit}})
	}
}

// --- Claude Code ---

var claudeExitCode = regexp.MustCompile(`(?m)^Exit code:? (-?\d+)`)

func (p *trajParser) claudeLine(r map[string]any) {
	typ := str(r["type"])
	ts := parseTS(str(r["timestamp"]))
	switch typ {
	case "ai-title":
		if t := str(r["aiTitle"]); t != "" {
			p.title = t
		}
		return
	case "user", "assistant":
	default:
		return
	}
	if r["isSidechain"] == true {
		return
	}
	msg, _ := r["message"].(map[string]any)
	if typ == "user" {
		if r["isMeta"] == true {
			return
		}
		tur, _ := r["toolUseResult"].(map[string]any)
		var texts []string
		hadResult := false
		switch c := msg["content"].(type) {
		case string:
			texts = append(texts, c)
		case []any:
			for _, it := range c {
				item, _ := it.(map[string]any)
				switch str(item["type"]) {
				case "tool_result":
					hadResult = true
					p.claudeResult(item, tur, ts)
				case "text":
					texts = append(texts, str(item["text"]))
				}
			}
		}
		if hadResult {
			return
		}
		text := strings.TrimSpace(strings.Join(texts, "\n"))
		switch {
		case text == "":
			return
		case strings.HasPrefix(text, "[Request interrupted by user"):
			if t := p.st.Turn; t != nil {
				t.Interrupted = true
				p.closeTurn(ts, OutcomeInterrupted)
			}
			return
		case strings.HasPrefix(text, "<local-command-"), strings.HasPrefix(text, "<bash-stdout>"), strings.HasPrefix(text, "<bash-stderr>"):
			return // output of a slash or ! command, not a prompt
		}
		native := str(r["promptId"])
		if native == "" {
			native = str(r["uuid"])
		}
		if t := p.st.Turn; t != nil && t.Native == native {
			return
		}
		p.closeTurn(ts, "")
		if cwd := str(r["cwd"]); cwd != "" {
			p.st.CWD = cwd
		}
		t := p.startTurn(native, ts)
		t.Prompt, t.promptRaw = p.clean(text, redact.ClipPrompt), text
		t.GitBranch, t.PermissionMode = str(r["gitBranch"]), str(r["permissionMode"])
		p.emitStart(t)
		return
	}
	items, _ := msg["content"].([]any)
	for _, it := range items {
		item, _ := it.(map[string]any)
		switch str(item["type"]) {
		case "text":
			p.setSummary(str(item["text"]), ts)
		case "tool_use":
			input, _ := item["input"].(map[string]any)
			name := str(item["name"])
			kind, target, in, cmds, paths := claudeToolSpec(name, input)
			p.addStep(str(item["id"]), name, kind, target, in, cmds, paths, ts)
		}
	}
	if str(msg["stop_reason"]) == "end_turn" && p.st.Turn != nil && !p.hasPending(p.st.Turn.ID) {
		p.closeTurn(ts, "")
	}
}

func (p *trajParser) claudeResult(item, tur map[string]any, ts time.Time) {
	id := str(item["tool_use_id"])
	ps, found := p.st.Pending[id]
	if !found {
		return
	}
	isErr := item["is_error"] == true
	text := contentText(item["content"])
	ok := !isErr
	interrupted := tur["interrupted"] == true
	if interrupted {
		ok = false
		if t := p.st.Turn; t != nil {
			t.Interrupted = true
		}
	}
	var exit *int
	if ps.Kind == stepExec && ps.Tool == "Bash" {
		if m := claudeExitCode.FindStringSubmatch(text); m != nil {
			n, _ := strconv.Atoi(m[1])
			exit = &n
		} else if !isErr && !interrupted {
			n := 0
			exit = &n
		}
	}
	var dur *int64
	if d, isNum := tur["durationMs"].(float64); isNum {
		n := int64(d)
		dur = &n
	}
	errText := ""
	if !ok {
		errText = text
		if errText == "" && interrupted {
			errText = "interrupted"
		}
	}
	p.finishStep(id, ok, exit, dur, errText, text, ts)
}

// claudeToolSpec describes a Claude Code tool call: its step kind, main
// target, a compact input summary (never file contents), the shell commands
// it runs and the files a patch touches.
func claudeToolSpec(name string, in map[string]any) (kind, target, input string, commands, paths []string) {
	pick := func(keys ...string) map[string]any {
		o := map[string]any{}
		for _, k := range keys {
			if v, ok := in[k]; ok {
				o[k] = v
			}
		}
		return o
	}
	switch name {
	case "Bash":
		cmd := str(in["command"])
		paths = nil
		if strings.Contains(cmd, "apply_patch") {
			paths = patchPaths(cmd)
		}
		return stepExec, cmd, compactJSON(pick("command", "description", "run_in_background", "timeout")), []string{cmd}, paths
	case "Write":
		return stepWrite, str(in["file_path"]), compactJSON(pick("file_path")), nil, nil
	case "Edit", "MultiEdit":
		return stepEdit, str(in["file_path"]), compactJSON(pick("file_path", "replace_all")), nil, nil
	case "NotebookEdit":
		return stepEdit, str(in["notebook_path"]), compactJSON(pick("notebook_path", "cell_id", "edit_mode")), nil, nil
	case "WebFetch":
		return stepFetch, str(in["url"]), compactJSON(pick("url")), nil, nil
	case "Read":
		return stepOther, str(in["file_path"]), compactJSON(pick("file_path", "offset", "limit")), nil, nil
	}
	return stepOther, firstString(in), summarizeInput(in), nil, nil
}

// --- Codex ---

var (
	codexExitCode = regexp.MustCompile(`(?:Process exited with code|[Ee]xit code:?)\s*(-?\d+)`)
	codexWallTime = regexp.MustCompile(`Wall time:?\s*([0-9.]+)\s*s`)
	codexJSCmd    = regexp.MustCompile("\\bcmd\"?\\s*:\\s*(\"(?:\\\\.|[^\"\\\\])*\"|'(?:\\\\.|[^'\\\\])*'|`[^`]*`)")
)

func (p *trajParser) codexLine(r map[string]any) {
	ts := parseTS(str(r["timestamp"]))
	pl, _ := r["payload"].(map[string]any)
	pt := str(pl["type"])
	switch str(r["type"]) {
	case "session_meta":
		if cwd := str(pl["cwd"]); cwd != "" {
			p.st.CWD = cwd
		}
	case "turn_context":
		cwd := str(pl["cwd"])
		if t := p.st.Turn; t != nil && (str(pl["turn_id"]) == "" || t.Native == str(pl["turn_id"])) {
			if cwd != "" {
				t.CWD = cwd
			}
			mode := str(pl["approval_policy"])
			if sp, _ := pl["sandbox_policy"].(map[string]any); str(sp["type"]) != "" {
				mode = strings.Trim(mode+"/"+str(sp["type"]), "/")
			}
			t.PermissionMode = mode
		}
		if cwd != "" {
			p.st.CWD = cwd
		}
	case "event_msg":
		switch pt {
		case "task_started":
			p.st.CodexTasks = true
			p.closeTurn(ts, OutcomeAborted)
			p.startTurn(str(pl["turn_id"]), ts)
		case "user_message":
			p.codexPrompt(str(pl["message"]), ts)
		case "item_completed":
			if item, _ := pl["item"].(map[string]any); str(item["type"]) == "UserMessage" {
				p.codexPrompt(contentText(item["content"]), ts)
			}
		case "agent_message":
			p.setSummary(str(pl["message"]), ts)
		case "task_complete":
			if p.st.Turn == nil {
				return
			}
			p.setSummary(str(pl["last_agent_message"]), ts)
			outcome := OutcomeDone
			if pl["error"] != nil {
				outcome = OutcomeAborted
			}
			p.closeTurn(ts, outcome)
		case "turn_aborted":
			outcome := OutcomeAborted
			if str(pl["reason"]) == "interrupted" {
				outcome = OutcomeInterrupted
			}
			p.closeTurn(ts, outcome)
		case "exec_command_end":
			n, isNum := pl["exit_code"].(float64)
			if !isNum {
				return
			}
			exit := int(n)
			out := str(pl["aggregated_output"])
			if out == "" {
				out = str(pl["stdout"]) + "\n" + str(pl["stderr"])
			}
			p.finishStep(str(pl["call_id"]), exit == 0, &exit, codexDuration(pl["duration"]), out, out, ts)
		case "patch_apply_end":
			ok := pl["success"] == true
			p.finishStep(str(pl["call_id"]), ok, nil, nil, str(pl["stderr"]), "", ts)
		}
	case "response_item":
		switch pt {
		case "message":
			text := contentText(pl["content"])
			switch str(pl["role"]) {
			case "assistant":
				p.setSummary(text, ts)
			case "user":
				// Older rollouts have no task events; user messages then
				// start turns, except injected context blocks.
				t := strings.TrimSpace(text)
				if !p.st.CodexTasks && t != "" && !strings.HasPrefix(t, "<") && !strings.HasPrefix(t, "# AGENTS.md") {
					p.codexPrompt(t, ts)
				}
			}
		case "function_call":
			p.codexToolCall(str(pl["name"]), str(pl["arguments"]), codexCallID(pl), ts)
		case "custom_tool_call":
			p.codexCustomCall(str(pl["name"]), str(pl["input"]), codexCallID(pl), ts)
		case "local_shell_call":
			action, _ := pl["action"].(map[string]any)
			cmd := commandString(action["command"])
			p.addStep(codexCallID(pl), "local_shell", stepExec, cmd, cmd, []string{cmd}, nil, ts)
		case "web_search_call":
			action, _ := pl["action"].(map[string]any)
			if u := str(action["url"]); u != "" {
				p.addStep("", "web_search", stepFetch, u, u, nil, nil, ts)
			} else {
				q := str(action["query"])
				p.addStep("", "web_search", stepOther, q, q, nil, nil, ts)
			}
		case "function_call_output", "custom_tool_call_output":
			p.codexResult(codexCallID(pl), pl["output"], ts)
		}
	}
}

func codexCallID(pl map[string]any) string {
	if id := str(pl["call_id"]); id != "" {
		return id
	}
	return str(pl["id"])
}

func (p *trajParser) codexPrompt(text string, ts time.Time) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	t := p.st.Turn
	if t == nil {
		if p.st.CodexTasks {
			return // a message outside any task (e.g. replayed history)
		}
		p.closeTurn(ts, "")
		t = p.startTurn("", ts)
	} else if t.Prompt != "" || t.Emitted {
		return
	}
	t.Prompt, t.promptRaw = p.clean(text, redact.ClipPrompt), text
	p.emitStart(t)
}

func (p *trajParser) codexToolCall(name, rawArgs, callID string, ts time.Time) {
	var args map[string]any
	_ = json.Unmarshal([]byte(rawArgs), &args)
	switch name {
	case "exec_command", "shell", "container.exec", "local_shell":
		cmd := commandString(args["cmd"])
		if cmd == "" {
			cmd = commandString(args["command"])
		}
		var paths []string
		if strings.Contains(cmd, "apply_patch") {
			paths = patchPaths(cmd)
		}
		input := cmd
		if wd := str(args["workdir"]); wd != "" {
			input = cmd + "  (in " + wd + ")"
		}
		p.addStep(callID, name, stepExec, cmd, input, []string{cmd}, paths, ts)
	case "apply_patch":
		patch := str(args["input"])
		if patch == "" {
			patch = rawArgs
		}
		paths := patchPaths(patch)
		p.addStep(callID, name, stepPatch, strings.Join(paths, ", "), "apply_patch "+strings.Join(paths, " "), nil, paths, ts)
	default:
		p.addStep(callID, name, stepOther, firstString(args), summarizeInput(args), nil, nil, ts)
	}
}

func (p *trajParser) codexCustomCall(name, input, callID string, ts time.Time) {
	switch name {
	case "apply_patch":
		paths := patchPaths(input)
		p.addStep(callID, name, stepPatch, strings.Join(paths, ", "), "apply_patch "+strings.Join(paths, " "), nil, paths, ts)
	case "exec":
		var cmds []string
		for _, m := range codexJSCmd.FindAllStringSubmatch(input, -1) {
			if c := unquoteJS(m[1]); c != "" {
				cmds = append(cmds, c)
			}
		}
		paths := patchPaths(input)
		target, in := input, input
		if len(cmds) > 0 {
			target, in = cmds[0], strings.Join(cmds, "\n")
		}
		p.addStep(callID, name, stepExec, target, in, cmds, paths, ts)
	default:
		p.addStep(callID, name, stepOther, input, input, nil, nil, ts)
	}
}

func (p *trajParser) codexResult(callID string, output any, ts time.Time) {
	if _, found := p.st.Pending[callID]; !found {
		return
	}
	text := contentText(output)
	var exit *int
	var dur *int64
	// Older Codex: {"output": "...", "metadata": {"exit_code": 0, "duration_seconds": 0.1}}.
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
		var o struct {
			Output   string `json:"output"`
			Metadata struct {
				ExitCode *int     `json:"exit_code"`
				Duration *float64 `json:"duration_seconds"`
			} `json:"metadata"`
		}
		if json.Unmarshal([]byte(text), &o) == nil && o.Metadata.ExitCode != nil {
			exit = o.Metadata.ExitCode
			if o.Metadata.Duration != nil {
				n := int64(*o.Metadata.Duration * 1000)
				dur = &n
			}
			text = o.Output
		}
	}
	if exit == nil {
		if m := codexExitCode.FindStringSubmatch(text); m != nil {
			n, _ := strconv.Atoi(m[1])
			exit = &n
		}
	}
	if dur == nil {
		if m := codexWallTime.FindStringSubmatch(text); m != nil {
			if f, err := strconv.ParseFloat(m[1], 64); err == nil {
				n := int64(f * 1000)
				dur = &n
			}
		}
	}
	ok := true
	low := strings.ToLower(strings.TrimSpace(text))
	switch {
	case exit != nil:
		ok = *exit == 0
	case strings.HasPrefix(low, "script failed"), strings.HasPrefix(low, "error"), strings.HasPrefix(low, "failed"), strings.Contains(low, "verification failed"):
		ok = false
	}
	p.finishStep(callID, ok, exit, dur, text, text, ts)
}

func codexDuration(v any) *int64 {
	switch d := v.(type) {
	case map[string]any: // {"secs": 1, "nanos": 5}
		s, _ := d["secs"].(float64)
		ns, _ := d["nanos"].(float64)
		n := int64(s*1000 + ns/1e6)
		return &n
	case float64:
		n := int64(d * 1000)
		return &n
	}
	return nil
}

// --- helpers ---

func str(v any) string {
	s, _ := v.(string)
	return s
}

func parseTS(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// contentText joins the text of a message content value: a string or a list
// of {type: text|input_text|output_text, text}.
func contentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, it := range c {
			if item, ok := it.(map[string]any); ok {
				if t := str(item["text"]); t != "" {
					parts = append(parts, t)
				}
			} else if s, ok := it.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// commandString renders a command given as a string or an argv list;
// ["bash", "-lc", "x"] becomes "x".
func commandString(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var argv []string
		for _, a := range c {
			argv = append(argv, str(a))
		}
		if len(argv) == 3 && (argv[1] == "-lc" || argv[1] == "-c") && strings.HasSuffix(argv[0], "sh") {
			return argv[2]
		}
		return strings.Join(argv, " ")
	}
	return ""
}

func unquoteJS(q string) string {
	if len(q) < 2 {
		return ""
	}
	switch q[0] {
	case '"':
		var s string
		if json.Unmarshal([]byte(q), &s) == nil {
			return s
		}
	case '\'':
		inner := q[1 : len(q)-1]
		inner = strings.ReplaceAll(inner, `\'`, `'`)
		var s string
		if json.Unmarshal([]byte(`"`+strings.ReplaceAll(inner, `"`, `\"`)+`"`), &s) == nil {
			return s
		}
		return inner
	case '`':
		return q[1 : len(q)-1]
	}
	return ""
}

var targetKeys = []string{"command", "cmd", "file_path", "path", "notebook_path", "url", "query", "pattern", "description", "subject", "name", "prompt"}

func firstString(in map[string]any) string {
	for _, k := range targetKeys {
		if s := str(in[k]); s != "" {
			return s
		}
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s := str(in[k]); s != "" {
			return s
		}
	}
	return ""
}

// summarizeInput renders tool input with long strings cut and nested values
// elided, so file contents never end up in the head's database.
func summarizeInput(in map[string]any) string {
	o := map[string]any{}
	for k, v := range in {
		switch x := v.(type) {
		case string:
			o[k] = redact.ClipHead(x, 200)
		case float64, bool, nil:
			o[k] = x
		default:
			o[k] = "…"
		}
	}
	return compactJSON(o)
}

func compactJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimSpace(b.String())
}
