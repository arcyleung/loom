package server

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/notes"
	"strings"
	"time"
)

// Write tools: only listed and callable when the head runs with
// MCP_READONLY=false. Graph edits touch user notes only; live site and agent
// nodes belong to discovery.

func isLiveNode(n map[string]any) bool {
	meta, _ := n["metadata"].(map[string]any)
	return meta != nil && meta["loom"] != nil
}

func cleanNoteText(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("text is required")
	}
	if r := []rune(text); len(r) > notes.MaxNoteLength {
		return "", fmt.Errorf("text is longer than %d characters", notes.MaxNoteLength)
	}
	return text, nil
}

// editableNote returns the user note nodeID with its parent, or an error for
// the root, live nodes and unknown ids.
func editableNote(idx notes.NotesNodeIndex, nodeID string) (map[string]any, map[string]any, error) {
	n := idx.Nodes[nodeID]
	switch {
	case n == nil:
		return nil, nil, fmt.Errorf("no node %q in the Notes graph", nodeID)
	case nodeID == notes.NotesRootID:
		return nil, nil, fmt.Errorf("the root node cannot be changed")
	case isLiveNode(n):
		return nil, nil, fmt.Errorf("%s is a live site/agent node managed by Loom; only user notes can be changed (add a child note instead)", nodeID)
	}
	return n, idx.Parents[nodeID], nil
}

func removeChild(parent map[string]any, id string) {
	kept := []any{}
	for _, c := range notes.Children(parent) {
		if m, _ := c.(map[string]any); m != nil && m["id"] == id {
			continue
		}
		kept = append(kept, c)
	}
	parent["children"] = kept
}

func (s *Server) editNotes(fn func(root map[string]any, idx notes.NotesNodeIndex) (any, error)) (any, error) {
	var result any
	snap, err := s.Notes.Update(func(data map[string]any) (bool, error) {
		root, _ := data["nodeData"].(map[string]any)
		if root == nil {
			return false, fmt.Errorf("the Notes graph is empty")
		}
		r, err := fn(root, notes.IndexNotes(root))
		if err != nil {
			return false, err
		}
		result = r
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"result": result, "version": snap.Version}, nil
}

func (s *Server) mcpWriteTools(withAgent func(map[string]any) map[string]any) []mcpTool {
	return []mcpTool{
		{
			name: "add_note", title: "Add note", write: true,
			description: "Add a note to the Notes graph as a child of parent_id (a site, an agent node from list_agents, another note, or 'loom-root'). Visible live to everyone viewing the graph.",
			schema:      objSchema([]string{"parent_id", "text"}, map[string]any{"parent_id": strProp("node id to attach the note under"), "text": strProp("note text; may be multi-line")}),
			handler: func(_ context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				var a struct {
					ParentID string `json:"parent_id"`
					Text     string `json:"text"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				text, err := cleanNoteText(a.Text)
				if err != nil {
					return nil, err
				}
				return s.editNotes(func(root map[string]any, idx notes.NotesNodeIndex) (any, error) {
					parent := idx.Nodes[a.ParentID]
					if parent == nil {
						return nil, fmt.Errorf("no node %q in the Notes graph", a.ParentID)
					}
					node := map[string]any{"id": notes.NewNoteID(), "topic": text}
					notes.AppendChild(parent, node)
					if parent["expanded"] == false {
						parent["expanded"] = true
					}
					return map[string]any{"node_id": node["id"], "parent_id": a.ParentID}, nil
				})
			},
		},
		{
			name: "update_note", title: "Update note", write: true,
			description: "Replace the text of a user note. Live site/agent nodes cannot be changed.",
			schema:      objSchema([]string{"node_id", "text"}, map[string]any{"node_id": strProp("note id (note-...)"), "text": strProp("new text")}),
			handler: func(_ context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				var a struct {
					NodeID string `json:"node_id"`
					Text   string `json:"text"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				text, err := cleanNoteText(a.Text)
				if err != nil {
					return nil, err
				}
				return s.editNotes(func(_ map[string]any, idx notes.NotesNodeIndex) (any, error) {
					n, _, err := editableNote(idx, a.NodeID)
					if err != nil {
						return nil, err
					}
					n["topic"] = text
					return map[string]any{"node_id": a.NodeID}, nil
				})
			},
		},
		{
			name: "delete_note", title: "Delete note", write: true, destructive: true,
			description: "Delete a user note and everything under it. Live site/agent nodes and the root cannot be deleted.",
			schema:      objSchema([]string{"node_id"}, map[string]any{"node_id": strProp("note id (note-...)")}),
			handler: func(_ context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				var a struct {
					NodeID string `json:"node_id"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				return s.editNotes(func(_ map[string]any, idx notes.NotesNodeIndex) (any, error) {
					n, parent, err := editableNote(idx, a.NodeID)
					if err != nil {
						return nil, err
					}
					// A live node may have been moved under this note; deleting it
					// would only make it reappear at its site, so refuse instead.
					var hasLive bool
					var walk func(m map[string]any)
					walk = func(m map[string]any) {
						for _, c := range notes.Children(m) {
							if cm, _ := c.(map[string]any); cm != nil {
								hasLive = hasLive || isLiveNode(cm)
								walk(cm)
							}
						}
					}
					walk(n)
					if hasLive {
						return nil, fmt.Errorf("%s contains live site/agent nodes; move them out first", a.NodeID)
					}
					removeChild(parent, a.NodeID)
					return map[string]any{"deleted": a.NodeID}, nil
				})
			},
		},
		{
			name: "move_note", title: "Move note", write: true,
			description: "Move a user note (with its children) under another node.",
			schema:      objSchema([]string{"node_id", "new_parent_id"}, map[string]any{"node_id": strProp("note id to move"), "new_parent_id": strProp("node id of the new parent")}),
			handler: func(_ context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				var a struct {
					NodeID      string `json:"node_id"`
					NewParentID string `json:"new_parent_id"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				return s.editNotes(func(_ map[string]any, idx notes.NotesNodeIndex) (any, error) {
					n, parent, err := editableNote(idx, a.NodeID)
					if err != nil {
						return nil, err
					}
					target := idx.Nodes[a.NewParentID]
					if target == nil {
						return nil, fmt.Errorf("no node %q in the Notes graph", a.NewParentID)
					}
					for p := target; p != nil; p = idx.Parents[fmt.Sprint(p["id"])] {
						if p["id"] == a.NodeID {
							return nil, fmt.Errorf("cannot move a note under itself")
						}
					}
					removeChild(parent, a.NodeID)
					notes.AppendChild(target, n)
					return map[string]any{"node_id": a.NodeID, "parent_id": a.NewParentID}, nil
				})
			},
		},
		{
			name: "set_agent_tag", title: "Set agent tag", write: true,
			description: "Set (or clear with an empty tag) the reminder tag and color shown for an agent in Loom and in its tmux pane title.",
			schema:      objSchema([]string{"agent_id", "tag"}, withAgent(map[string]any{"tag": strProp("short label, max 64 characters; empty clears it"), "color": strProp("#rrggbb, optional")})),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				var a struct {
					AgentID string `json:"agent_id"`
					PaneID  string `json:"pane_id"`
					Tag     string `json:"tag"`
					Color   string `json:"color"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				agent, err := s.Manager.ResolveAgent(a.AgentID, a.PaneID)
				if err != nil {
					return nil, err
				}
				req := fleet.TagRequest{SocketID: fleet.SocketID(agent.SiteID, agent.Pane.Socket), PaneID: agent.PaneID, Tag: a.Tag, Color: a.Color}
				if err := s.Manager.SetPaneTag(ctx, agent.SiteID, req); err != nil {
					return nil, err
				}
				return map[string]any{"agent_id": agent.AgentID, "pane_id": agent.PaneID, "tag": strings.TrimSpace(a.Tag), "color": a.Color}, nil
			},
		},
		{
			name: "send_to_agent", title: "Send prompt to agent", write: true,
			description: "Type a prompt into an agent's session and (by default) submit it, without waiting for the answer. Refused while the agent is working unless force is true. The message is logged on the Loom head. This runs work on the remote machine: only do it when the user asked for it.",
			schema: objSchema([]string{"agent_id", "text"}, withAgent(map[string]any{
				"text":   strProp("prompt text (max 4 KB; newlines allowed)"),
				"submit": map[string]any{"type": "boolean", "description": "press Enter after the text (default true)"},
				"force":  map[string]any{"type": "boolean", "description": "send even if the agent is working (default false)"},
			})),
			handler: func(ctx context.Context, call *mcpCall, args json.RawMessage) (any, error) {
				a := struct {
					AgentID string `json:"agent_id"`
					PaneID  string `json:"pane_id"`
					Text    string `json:"text"`
					Submit  *bool  `json:"submit"`
					Force   bool   `json:"force"`
				}{}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				submit := a.Submit == nil || *a.Submit
				agent, err := s.sendChecked(ctx, a.AgentID, a.PaneID, a.Text, submit, a.Force)
				if err != nil {
					return nil, err
				}
				evs := s.RecordEvents([]event.Event{{SiteID: agent.SiteID, AgentID: agent.AgentID, PaneID: agent.PaneID, Kind: event.EventSend, Source: "mcp", Actor: call.client, Text: a.Text, Attrs: map[string]any{"submit": submit, "force": a.Force}}})
				out := map[string]any{"sent": true, "agent_id": agent.AgentID, "site_id": agent.SiteID, "pane_id": agent.PaneID}
				if len(evs) == 1 {
					out["seq"] = evs[0].Seq
				}
				return out, nil
			},
		},
		{
			name: "ask_agent", title: "Ask agent and wait", write: true,
			description: "Send a prompt to an agent, wait until it finishes its turn (working -> idle) or timeout_s passes, and return the new screen output. On timeout returns status 'still_working' with partial output; call read_agent_screen later. Prompt and reply are logged on the Loom head. This runs work on the remote machine: only do it when the user asked for it.",
			schema: objSchema([]string{"agent_id", "text"}, withAgent(map[string]any{
				"text":      strProp("prompt text (max 4 KB; newlines allowed)"),
				"timeout_s": intProp("seconds to wait for the answer (default 60)", 5, 600),
				"force":     map[string]any{"type": "boolean", "description": "send even if the agent is working (default false)"},
			})),
			handler: s.toolAskAgent,
		},
	}
}

// sendChecked resolves the agent, refuses busy agents unless forced, and
// types the text.
func (s *Server) sendChecked(ctx context.Context, agentID, paneID, text string, submit, force bool) (fleet.AgentPane, error) {
	agent, err := s.Manager.ResolveAgent(agentID, paneID)
	if err != nil {
		return fleet.AgentPane{}, err
	}
	if act, ok := s.Manager.PaneState(agent); ok && act.State == fleet.ActivityWorking && !force {
		return fleet.AgentPane{}, fmt.Errorf("%s on %s is working (for %s); wait for it to go idle, or pass force=true", agent.AgentID, agent.SiteID, time.Since(act.Since).Round(time.Second))
	}
	if err := s.Manager.SendText(ctx, agent, text, submit); err != nil {
		return fleet.AgentPane{}, err
	}
	return agent, nil
}

func (s *Server) toolAskAgent(ctx context.Context, call *mcpCall, args json.RawMessage) (any, error) {
	a := struct {
		AgentID  string `json:"agent_id"`
		PaneID   string `json:"pane_id"`
		Text     string `json:"text"`
		TimeoutS int    `json:"timeout_s"`
		Force    bool   `json:"force"`
	}{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	timeout := 60 * time.Second
	if a.TimeoutS > 0 {
		timeout = time.Duration(min(max(a.TimeoutS, 5), 600)) * time.Second
	}
	agent, err := s.Manager.ResolveAgent(a.AgentID, a.PaneID)
	if err != nil {
		return nil, err
	}
	before := s.Manager.CapturePanes(ctx, []fleet.AgentPane{agent}, 300)[fleet.CaptureKey(agent)]
	if _, err := s.sendChecked(ctx, a.AgentID, a.PaneID, a.Text, true, a.Force); err != nil {
		return nil, err
	}
	sent := time.Now()
	s.RecordEvents([]event.Event{{SiteID: agent.SiteID, AgentID: agent.AgentID, PaneID: agent.PaneID, Kind: event.EventAsk, Source: "mcp", Actor: call.client, Text: a.Text, Attrs: map[string]any{"timeout_s": int(timeout / time.Second)}}})

	// Wait for working -> idle. Activity is sampled every 2s; an agent that
	// never shows "working" within 20s is treated as done (instant answer or
	// an agent without an activity marker).
	status := "done"
	sawWorking := false
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
wait:
	for {
		select {
		case <-ctx.Done():
			status = "still_working"
			break wait
		case <-ticker.C:
		}
		act, _ := s.Manager.PaneState(agent)
		working := act.State == fleet.ActivityWorking && act.Since.After(sent.Add(-2*time.Second))
		if working {
			sawWorking = true
		}
		switch {
		case sawWorking && act.State == fleet.ActivityIdle:
			break wait
		case !sawWorking && time.Since(sent) > 20*time.Second:
			break wait
		case time.Since(sent) > timeout:
			status = "still_working"
			break wait
		}
	}
	// Use a fresh context: the request context may be done on cancellation,
	// but the partial output is still worth logging.
	capCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	after := s.Manager.CapturePanes(capCtx, []fleet.AgentPane{agent}, 300)[fleet.CaptureKey(agent)]
	reply := fleet.TrimTUIFooter(fleet.CompactScreen(fleet.ReplyAfterPrompt(before, after, a.Text)))
	kind := event.EventReply
	if status != "done" {
		kind = event.EventTimeout
	}
	evs := s.RecordEvents([]event.Event{{SiteID: agent.SiteID, AgentID: agent.AgentID, PaneID: agent.PaneID, Kind: kind, Source: "mcp", Actor: call.client, Text: reply, Attrs: map[string]any{"waited_s": int(time.Since(sent).Seconds())}}})
	out := map[string]any{"status": status, "agent_id": agent.AgentID, "site_id": agent.SiteID, "pane_id": agent.PaneID, "waited": time.Since(sent).Round(time.Second).String(), "reply": reply}
	if len(evs) == 1 {
		out["seq"] = evs[0].Seq
	}
	return out, nil
}
