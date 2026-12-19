package trajectory

import (
	"encoding/json"
	"loom/internal/redact"
	"strconv"
	"strings"
	"time"
)

// grokLine parses one line of a Grok session's updates.jsonl: Agent Client
// Protocol session updates. Subagents write their own session directories and
// are not followed.
func (p *trajParser) grokLine(r map[string]any) {
	params, _ := r["params"].(map[string]any)
	u, _ := params["update"].(map[string]any)
	kind := str(u["sessionUpdate"])
	ts := time.Time{}
	if n, ok := r["timestamp_us"].(float64); ok {
		ts = time.UnixMicro(int64(n)).UTC()
	} else if n, ok := r["timestamp"].(float64); ok {
		ts = time.Unix(int64(n), 0).UTC()
	}
	if kind != "agent_message_chunk" && kind != "" {
		p.st.Message = ""
	}
	switch kind {
	case "user_message_chunk":
		content, _ := u["content"].(map[string]any)
		meta, _ := u["_meta"].(map[string]any)
		native := ""
		if n, ok := meta["promptIndex"].(float64); ok {
			native = "p" + strconv.Itoa(int(n))
		}
		p.grokPrompt(str(content["text"]), native, ts)
	case "agent_message_chunk":
		content, _ := u["content"].(map[string]any)
		if t := p.st.Turn; t != nil {
			p.emitStart(t)
		}
		p.st.Message = redact.ClipHeadTail(p.st.Message+str(content["text"]), 2*redact.ClipSummary)
		p.setSummary(p.st.Message, ts)
	case "tool_call":
		in, _ := u["rawInput"].(map[string]any)
		name := str(u["title"])
		k, target, input, cmds, paths := grokToolSpec(name, in)
		p.addStep(str(u["toolCallId"]), name, k, target, input, cmds, paths, ts)
	case "tool_call_update":
		status := str(u["status"])
		if status != "completed" && status != "failed" {
			return
		}
		out, _ := u["rawOutput"].(map[string]any)
		ok := status == "completed"
		var exit *int
		if n, isNum := out["exit_code"].(float64); isNum {
			e := int(n)
			exit, ok = &e, ok && e == 0
		}
		text := str(out["output_for_prompt"])
		if text == "" {
			items, _ := u["content"].([]any)
			for _, it := range items {
				item, _ := it.(map[string]any)
				c, _ := item["content"].(map[string]any)
				text += str(c["text"])
			}
		}
		errText := ""
		if !ok {
			errText = text
		}
		p.finishStep(str(u["toolCallId"]), ok, exit, nil, errText, text, ts)
	case "turn_completed":
		if p.st.Turn == nil {
			return
		}
		outcome := OutcomeAborted
		switch str(u["stop_reason"]) {
		case "end_turn":
			outcome = OutcomeDone
		case "cancelled":
			outcome = OutcomeInterrupted
		}
		p.closeTurn(ts, outcome)
	case "agent_thought_chunk", "plan":
		if t := p.st.Turn; t != nil {
			p.emitStart(t)
		}
	}
}

func (p *trajParser) grokPrompt(text, native string, ts time.Time) {
	text = strings.TrimSpace(text)
	if text == "" || strings.HasPrefix(text, "<system-reminder>") {
		return
	}
	if t := p.st.Turn; t != nil && native != "" && t.Native == native {
		return // a later chunk of the same prompt
	}
	p.closeTurn(ts, OutcomeAborted)
	t := p.startTurn(native, ts)
	t.Prompt, t.promptRaw = p.clean(text, redact.ClipPrompt), text
	p.emitStart(t)
}

// grokToolSpec is claudeToolSpec for Grok's tools.
func grokToolSpec(name string, in map[string]any) (kind, target, input string, commands, paths []string) {
	only := func(keys ...string) string {
		o := map[string]any{}
		for _, k := range keys {
			if v, ok := in[k]; ok {
				o[k] = v
			}
		}
		b, _ := json.Marshal(o)
		return string(b)
	}
	switch name {
	case "run_terminal_command", "monitor":
		cmd := str(in["command"])
		if strings.Contains(cmd, "apply_patch") {
			paths = patchPaths(cmd)
		}
		return stepExec, cmd, only("command", "description"), []string{cmd}, paths
	case "search_replace":
		kind = stepEdit
		if old, ok := in["old_string"].(string); ok && old == "" {
			kind = stepWrite // an empty old_string creates the file
		}
		return kind, str(in["file_path"]), only("file_path"), nil, nil
	case "write", "write_file":
		return stepWrite, str(in["file_path"]), only("file_path"), nil, nil
	case "web_fetch":
		return stepFetch, str(in["url"]), only("url"), nil, nil
	case "read_file":
		return stepOther, str(in["target_file"]), only("target_file", "offset", "limit"), nil, nil
	}
	return stepOther, firstString(in), summarizeInput(in), nil, nil
}
