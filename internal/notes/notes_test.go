package notes

import (
	"encoding/json"
	"loom/internal/fleet"
	"strings"
	"testing"
)

func notesStates(panes ...fleet.Pane) []fleet.SiteState {
	return []fleet.SiteState{{
		Site:      fleet.Site{ID: "node-a", Name: "node A"},
		Status:    "healthy",
		Discovery: fleet.Discovery{Sockets: []string{"/tmp/tmux-0/default"}, Panes: panes},
	}}
}

func findNote(t *testing.T, data map[string]any, id string) map[string]any {
	t.Helper()
	n := IndexNotes(data["nodeData"].(map[string]any)).Nodes[id]
	if n == nil {
		t.Fatalf("node %q not found in %s", id, mustJSON(data))
	}
	return n
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestMergeNotesBuildsLiveTree(t *testing.T) {
	sock := "/tmp/tmux-0/default"
	data := mergeNotes(nil, notesStates(
		fleet.Pane{Socket: sock, SessionName: "review", PaneID: "%1", Agent: "claude", Tag: "auth fix", Color: "#22c55e"},
		fleet.Pane{Socket: sock, SessionName: "review", PaneID: "%2", Agent: "claude"},
		fleet.Pane{Socket: sock, SessionName: "shell", PaneID: "%3"},
	))
	site := findNote(t, data, siteNodeID("node-a"))
	if site["topic"] != "node A" || len(Children(site)) != 1 {
		t.Fatalf("site node wrong: %s", mustJSON(site))
	}
	agent := findNote(t, data, fleet.SessionNodeID("node-a", sock, "review"))
	if agent["topic"] != "review · claude" || !strings.Contains(mustJSON(agent["tags"]), `"text":"auth fix"`) || !strings.Contains(mustJSON(agent["style"]), "#22c55e") {
		t.Fatalf("agent node wrong: %s", mustJSON(agent))
	}
}

func TestMergeNotesKeepsUserNotesAndMarksOffline(t *testing.T) {
	sock := "/tmp/tmux-0/default"
	review := fleet.SessionNodeID("node-a", sock, "review")
	data := mergeNotes(nil, notesStates(fleet.Pane{Socket: sock, SessionName: "review", PaneID: "%1", Agent: "claude"}))
	data, _ = ApplyNotesOperations(data, []NotesOperation{{Op: "add_note", ParentID: review, Text: "line one\nline two"}})
	// Round-trip through JSON like the browser's localStorage does.
	var saved map[string]any
	if err := json.Unmarshal([]byte(mustJSON(data)), &saved); err != nil {
		t.Fatal(err)
	}
	// Users may move live nodes; the merge must not move them back.
	root := saved["nodeData"].(map[string]any)
	site := findNote(t, saved, siteNodeID("node-a"))
	moved := Children(site)[0]
	site["children"] = []any{}
	AppendChild(root, moved.(map[string]any))

	merged := mergeNotes(saved, notesStates(
		fleet.Pane{Socket: sock, SessionName: "review", PaneID: "%1", Agent: "codex", Tag: "now tagged"},
		fleet.Pane{Socket: sock, SessionName: "new", PaneID: "%4", Agent: "claude"},
	))
	agent := findNote(t, merged, review)
	if agent["topic"] != "review · codex" || !strings.Contains(mustJSON(agent["tags"]), "now tagged") {
		t.Fatalf("live fields not refreshed: %s", mustJSON(agent))
	}
	if idx := IndexNotes(merged["nodeData"].(map[string]any)); idx.Parents[review]["id"] != NotesRootID {
		t.Fatal("merge moved a user-positioned live node")
	}
	if kids := Children(agent); len(kids) != 1 || kids[0].(map[string]any)["topic"] != "line one\nline two" {
		t.Fatalf("user note lost: %s", mustJSON(agent))
	}
	findNote(t, merged, fleet.SessionNodeID("node-a", sock, "new"))

	gone := mergeNotes(merged, notesStates())
	agent = findNote(t, gone, review)
	if agent["metadata"].(map[string]any)["live"] != false || !strings.Contains(mustJSON(agent["tags"]), "offline") || len(Children(agent)) != 1 {
		t.Fatalf("vanished session should be kept and marked offline: %s", mustJSON(agent))
	}
}

func TestApplyNotesOperations(t *testing.T) {
	data := mergeNotes(nil, nil)
	data, n := ApplyNotesOperations(data, []NotesOperation{
		{Op: "add_note", ParentID: "missing", Text: "falls back to root"},
		{Op: "add_note", Text: "   "},
		{Op: "delete_everything", Text: "x"},
	})
	root := data["nodeData"].(map[string]any)
	if n != 1 || len(Children(root)) != 1 || Children(root)[0].(map[string]any)["topic"] != "falls back to root" {
		t.Fatalf("unexpected result (%d applied): %s", n, mustJSON(data))
	}
	if !strings.Contains(NotesOutline(data), "falls back to root") {
		t.Fatal("outline missing note")
	}
}

func TestMergeNotesShowsAgentCWD(t *testing.T) {
	sock := "/tmp/tmux-0/default"
	data := mergeNotes(nil, notesStates(
		fleet.Pane{Socket: sock, SessionName: "0", PaneID: "%2", Agent: "claude", CWD: "/shared/sdxl", Title: "SDXL inference server deployment"},
		fleet.Pane{Socket: sock, SessionName: "multi", PaneID: "%4", Agent: "claude", CWD: "/a"},
		fleet.Pane{Socket: sock, SessionName: "multi", PaneID: "%5", Agent: "codex", CWD: "/b"},
	))
	agent := findNote(t, data, fleet.SessionNodeID("node-a", sock, "0"))
	if agent["topic"] != "0 · claude\n/shared/sdxl" {
		t.Fatalf("topic = %q", agent["topic"])
	}
	meta := agent["metadata"].(map[string]any)
	if meta["site_id"] != "node-a" || !strings.Contains(mustJSON(meta["panes"]), `"title":"SDXL inference server deployment"`) {
		t.Fatalf("metadata wrong: %s", mustJSON(meta))
	}
	multi := findNote(t, data, fleet.SessionNodeID("node-a", sock, "multi"))
	if multi["topic"] != "multi · claude\nclaude /a\ncodex /b" {
		t.Fatalf("multi topic = %q", multi["topic"])
	}
}
