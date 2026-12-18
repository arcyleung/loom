package server

import (
	"context"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/notes"
	"loom/internal/trajectory"
	"strings"
	"testing"
	"time"
)

type sendRunner struct {
	captureRunner
	cmds []string
}

func (r *sendRunner) Run(ctx context.Context, site fleet.Site, cmd string) ([]byte, error) {
	r.cmds = append(r.cmds, cmd)
	return r.captureRunner.Run(ctx, site, cmd)
}

func TestMCPWriteToolsRefusedWhenReadOnly(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = true
	res := callTool(t, h, "add_note", map[string]any{"parent_id": notes.NotesRootID, "text": "x"})
	if res["isError"] != true || !strings.Contains(mustJSON(res), "MCP_READONLY") {
		t.Fatalf("write allowed in read-only mode: %s", mustJSON(res))
	}
}

func TestMCPNoteEditing(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = false
	_ = s.Notes.MergeLive(s.Manager.Snapshot())
	agentID := fleet.SessionNodeID("bmc-40003", liveSock, "0")
	ch, cancel := s.Notes.Subscribe()
	defer cancel()

	add := callTool(t, h, "add_note", map[string]any{"parent_id": agentID, "text": "owns the SDXL deployment"})["structuredContent"].(map[string]any)
	noteID := add["result"].(map[string]any)["node_id"].(string)
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("browsers were not notified of the MCP edit")
	}
	if got := userNotes(s.Notes.Get().Data, agentID); len(got) != 1 || got[0] != "owns the SDXL deployment" {
		t.Fatalf("note not attached: %v", got)
	}
	callTool(t, h, "update_note", map[string]any{"node_id": noteID, "text": "owns SDXL (port 8010)"})
	other := callTool(t, h, "add_note", map[string]any{"parent_id": notes.NotesRootID, "text": "inbox"})["structuredContent"].(map[string]any)["result"].(map[string]any)["node_id"].(string)
	callTool(t, h, "move_note", map[string]any{"node_id": noteID, "new_parent_id": other})
	if res := callTool(t, h, "move_note", map[string]any{"node_id": other, "new_parent_id": noteID}); res["isError"] != true {
		t.Fatalf("cycle allowed: %s", mustJSON(res))
	}
	if res := callTool(t, h, "update_note", map[string]any{"node_id": agentID, "text": "x"}); res["isError"] != true || !strings.Contains(mustJSON(res), "live") {
		t.Fatalf("live node edited: %s", mustJSON(res))
	}
	if res := callTool(t, h, "delete_note", map[string]any{"node_id": notes.NotesRootID}); res["isError"] != true {
		t.Fatalf("root deleted: %s", mustJSON(res))
	}
	callTool(t, h, "delete_note", map[string]any{"node_id": other})
	if idx := notes.IndexNotes(s.Notes.Get().Data["nodeData"].(map[string]any)); idx.Nodes[other] != nil || idx.Nodes[noteID] != nil {
		t.Fatal("delete did not remove the subtree")
	}
}

func TestMCPSendToAgent(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = false
	runner := &sendRunner{}
	s.Manager.Runner = runner
	agentID := fleet.SessionNodeID("bmc-40003", liveSock, "0")
	b, _ := mcpPost(t, h, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"claude-code"}}}`, bearer)
	session := map[string]string{"Authorization": "Bearer test-token", "Mcp-Session-Id": b.Header().Get("Mcp-Session-Id")}
	rec, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_to_agent","arguments":{"agent_id":"`+agentID+`","text":"line one\nit's line two"}}}`, session)
	if rec.Code != 200 || strings.Contains(mustJSON(resp.Result), `"isError":true`) {
		t.Fatalf("send: %s", rec.Body.String())
	}
	cmd := runner.cmds[len(runner.cmds)-1]
	for _, want := range []string{"load-buffer -b loom-", "paste-buffer -p -d", "-t '%2'", "send-keys -t '%2' Enter", `'line one` + "\n" + `it'\''s line two'`} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("command %q missing %q", cmd, want)
		}
	}
	evs, _ := s.Events.Query(context.Background(), trajectory.EventQuery{AgentIDs: []string{agentID}, Kinds: []string{event.EventSend}})
	if len(evs) != 1 || evs[0].Actor != "claude-code" || evs[0].Source != "mcp" {
		t.Fatalf("send not logged with actor: %+v", evs)
	}
	// Busy agents are refused unless forced.
	s.Manager.States["bmc-40003"].Activity[fleet.ActivityKey(liveSock, "%2")] = fleet.PaneActivity{State: fleet.ActivityWorking, Since: time.Now()}
	if res := callTool(t, h, "send_to_agent", map[string]any{"agent_id": agentID, "text": "hi"}); res["isError"] != true || !strings.Contains(mustJSON(res), "working") {
		t.Fatalf("busy agent not refused: %s", mustJSON(res))
	}
	if res := callTool(t, h, "send_to_agent", map[string]any{"agent_id": agentID, "text": "hi", "force": true}); res["isError"] == true {
		t.Fatalf("force refused: %s", mustJSON(res))
	}
	if res := callTool(t, h, "send_to_agent", map[string]any{"agent_id": agentID, "text": "evil\x1b[2J", "force": true}); res["isError"] != true {
		t.Fatalf("control characters accepted: %s", mustJSON(res))
	}
}

func TestReplyAfterPrompt(t *testing.T) {
	before := "old output\n> "
	after := "old output\n> what port is the server on?\n● It listens on 127.0.0.1:8010.\n> "
	if got := fleet.ReplyAfterPrompt(before, after, "what port is the server on?"); got != "● It listens on 127.0.0.1:8010.\n>" {
		t.Fatalf("reply = %q", got)
	}
	// Prompt scrolled away: fall back to lines not seen before.
	if got := fleet.ReplyAfterPrompt("a\nb", "b\nc\nd", "zzz"); got != "c\nd" {
		t.Fatalf("fallback = %q", got)
	}
}

func TestTrimTUIFooter(t *testing.T) {
	in := "● I'm in /shared/sdxl.\n✻ Cooked for 2s\n❯\u00a0\n  ⏵⏵ auto mode on (shift+tab to cycle)"
	if got := fleet.TrimTUIFooter(in); got != "● I'm in /shared/sdxl.\n✻ Cooked for 2s" {
		t.Fatalf("trim = %q", got)
	}
	if got := fleet.TrimTUIFooter("plain answer"); got != "plain answer" {
		t.Fatalf("no footer = %q", got)
	}
}
