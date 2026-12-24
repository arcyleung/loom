package trajectory

import (
	"fmt"
	"loom/internal/redact"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	agyExitCode   = regexp.MustCompile(`(?m)^Command (?:exited|failed) with (?:exit )?code:? (-?\d+)`)
	agyTaskStart  = regexp.MustCompile(`running as a background task with task id: (\S+)`)
	agyTaskResult = regexp.MustCompile(`Task id "([^"]+)" finished with result`)
)

// agyLine parses one record of an Antigravity CLI transcript. The model's
// PLANNER_RESPONSE records carry tool calls; each following MODEL record is
// the result of the next call, in order.
func (p *trajParser) agyLine(r map[string]any) {
	ts := parseTS(str(r["created_at"]))
	content := str(r["content"])
	switch typ := str(r["type"]); {
	case typ == "USER_INPUT":
		p.agyPrompt(content, ts)
	case typ == "PLANNER_RESPONSE":
		// Calls still unanswered now will not get a result.
		for _, id := range p.st.Calls {
			delete(p.st.Pending, id)
		}
		p.st.Calls = nil
		if t := p.st.Turn; t != nil {
			p.emitStart(t)
		}
		p.setSummary(content, ts)
		calls, _ := r["tool_calls"].([]any)
		for n, c := range calls {
			call, _ := c.(map[string]any)
			args, _ := call["args"].(map[string]any)
			name := str(call["name"])
			step, _ := r["step_index"].(float64)
			id := fmt.Sprintf("c%d-%d", int(step), n)
			kind, target, input, cmds, paths := agyToolSpec(name, args)
			p.addStep(id, name, kind, target, input, cmds, paths, ts)
			p.st.Calls = append(p.st.Calls, id)
		}
		if t := p.st.Turn; len(calls) == 0 && content != "" && t != nil && !p.hasPending(t.ID) {
			p.closeTurn(ts, "")
		}
	case typ == "SYSTEM_MESSAGE":
		m := agyTaskResult.FindStringSubmatch(content)
		if m == nil {
			return
		}
		if id, ok := p.st.Tasks[m[1]]; ok {
			delete(p.st.Tasks, m[1])
			p.agyResult(id, "DONE", content, ts)
		}
	case str(r["source"]) == "MODEL":
		if len(p.st.Calls) == 0 {
			return
		}
		id := p.st.Calls[0]
		p.st.Calls = slices.Delete(p.st.Calls, 0, 1)
		status := str(r["status"])
		if status == "RUNNING" {
			// The result arrives later as a system message.
			if m := agyTaskStart.FindStringSubmatch(content); m != nil {
				if p.st.Tasks == nil {
					p.st.Tasks = map[string]string{}
				}
				p.st.Tasks[m[1]] = id
			}
			return
		}
		p.agyResult(id, status, content, ts)
	}
}

func (p *trajParser) agyResult(id, status, content string, ts time.Time) {
	ok := status == "DONE"
	var exit *int
	if m := agyExitCode.FindStringSubmatch(content); m != nil {
		n, _ := strconv.Atoi(m[1])
		exit, ok = &n, ok && n == 0
	}
	errText := ""
	if !ok {
		errText = content
	}
	p.finishStep(id, ok, exit, nil, errText, content, ts)
}

func (p *trajParser) agyPrompt(text string, ts time.Time) {
	// The record wraps the prompt and appends client metadata.
	if _, after, ok := strings.Cut(text, "<USER_REQUEST>"); ok {
		text, _, _ = strings.Cut(after, "</USER_REQUEST>")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	p.closeTurn(ts, OutcomeAborted)
	p.st.Calls, p.st.Tasks = nil, nil
	t := p.startTurn("", ts)
	t.Prompt, t.promptRaw = p.clean(text, redact.ClipPrompt), text
	p.emitStart(t)
}

// agyToolSpec is claudeToolSpec for Antigravity's tools.
func agyToolSpec(name string, in map[string]any) (kind, target, input string, commands, paths []string) {
	pick := func(keys ...string) string {
		for _, k := range keys {
			if s := str(in[k]); s != "" {
				return s
			}
		}
		return ""
	}
	switch name {
	case "run_command":
		cmd := pick("CommandLine")
		if strings.Contains(cmd, "apply_patch") {
			paths = patchPaths(cmd)
		}
		return stepExec, cmd, cmd, []string{cmd}, paths
	case "write_file", "write_to_file":
		path := pick("Path", "TargetFile")
		return stepWrite, path, name + " " + path, nil, nil
	case "edit_file", "replace_file_content", "multi_replace_file_content":
		path := pick("Path", "TargetFile")
		return stepEdit, path, name + " " + path, nil, nil
	case "read_url_content":
		url := pick("Url")
		return stepFetch, url, url, nil, nil
	case "read_file", "view_file":
		path := pick("Path", "AbsolutePath")
		return stepOther, path, name + " " + path, nil, nil
	}
	return stepOther, firstString(in), summarizeInput(in), nil, nil
}
