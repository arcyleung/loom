package loom

import (
	"strings"
	"testing"
)

func TestBuildSiteViewShowsOnlyAgentPanes(t *testing.T) {
	state := SiteState{
		Site:   Site{ID: "node-a", Name: "7.156.133.55", Host: "7.156.133.55"},
		Status: "healthy",
		Discovery: Discovery{
			Sockets: []string{"/tmp/tmux-0/default"},
			Panes: []Pane{
				{Socket: "/tmp/tmux-0/default", SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%1", CurrentCommand: "claude", Agent: "claude"},
				{Socket: "/tmp/tmux-0/default", SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%2", CurrentCommand: "bash"},
				{Socket: "/tmp/tmux-0/default", SessionID: "$2", SessionName: "shell", WindowID: "@2", PaneID: "%3", CurrentCommand: "bash"},
			},
		},
	}
	view := buildSiteView(state)
	if view.Name != "7.156.133.55" || len(view.Sockets) != 1 || len(view.Sockets[0].Sessions) != 1 {
		t.Fatalf("unexpected site tree: %#v", view)
	}
	session := view.Sockets[0].Sessions[0]
	if session.Name != "review" || session.PaneID != "%1" || len(session.Windows) != 1 || len(session.Windows[0].Panes) != 1 {
		t.Fatalf("unexpected session tree: %#v", session)
	}
	if session.Windows[0].Panes[0].ID != "%1" {
		t.Fatalf("unexpected pane: %#v", session.Windows[0].Panes)
	}
}

func TestLookupTargetPaneSelectsRecognizedAgent(t *testing.T) {
	m := &Manager{states: map[string]*SiteState{
		"node-a": {
			Site: Site{ID: "node-a", Host: "7.156.133.55", User: "root"},
			Discovery: Discovery{
				Sockets: []string{"/tmp/tmux-0/default"},
				Panes: []Pane{
					{Socket: "/tmp/tmux-0/default", SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%1", Agent: "claude"},
					{Socket: "/tmp/tmux-0/default", SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%2"},
				},
			},
		},
	}}
	socketRef := socketID("node-a", "/tmp/tmux-0/default")
	site, socket, session, target, pane, ok := m.LookupTargetPane("node-a", socketRef, "$1", "")
	if !ok || site.ID != "node-a" || socket == "" || session != "review" || target != "review:@1.%1" || pane != "%1" {
		t.Fatalf("unexpected target: site=%#v socket=%q session=%q target=%q pane=%q ok=%v", site, socket, session, target, pane, ok)
	}
	if _, _, _, _, _, ok := m.LookupTargetPane("node-a", socketRef, "$1", "%2"); ok {
		t.Fatal("non-agent pane should not be a valid target")
	}
}

func TestNotesDiagramAndOperations(t *testing.T) {
	xml := notesDiagramXML([]SiteState{{Site: Site{Name: "10.0.0.1", Host: "10.0.0.1"}, Status: "healthy"}})
	if !strings.Contains(xml, "10.0.0.1") || !strings.Contains(xml, "<mxGraphModel") {
		t.Fatalf("unexpected notes XML: %s", xml)
	}
	updated := applyNotesOperations(xml, []notesOperation{{Op: "add_note", Text: "remember this"}})
	if !strings.Contains(updated, "remember this") {
		t.Fatalf("operation did not update diagram: %s", updated)
	}
}
