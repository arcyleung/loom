package server

import (
	"context"
	"encoding/json"
	"loom/internal/fleet"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildSiteViewShowsOnlyAgentPanes(t *testing.T) {
	state := fleet.SiteState{
		Site:   fleet.Site{ID: "node-a", Name: "7.156.133.55", Host: "7.156.133.55"},
		Status: "healthy",
		Discovery: fleet.Discovery{
			Sockets: []string{"/tmp/tmux-0/default"},
			Panes: []fleet.Pane{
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
	m := &fleet.Manager{States: map[string]*fleet.SiteState{
		"node-a": {
			Site: fleet.Site{ID: "node-a", Host: "7.156.133.55", User: "root"},
			Discovery: fleet.Discovery{
				Sockets: []string{"/tmp/tmux-0/default"},
				Panes: []fleet.Pane{
					{Socket: "/tmp/tmux-0/default", SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%1", Agent: "claude"},
					{Socket: "/tmp/tmux-0/default", SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%2"},
				},
			},
		},
	}}
	socketRef := fleet.SocketID("node-a", "/tmp/tmux-0/default")
	site, socket, session, target, pane, ok := m.LookupTargetPane("node-a", socketRef, "$1", "")
	if !ok || site.ID != "node-a" || socket == "" || session != "review" || target != "review:@1.%1" || pane != "%1" {
		t.Fatalf("unexpected target: site=%#v socket=%q session=%q target=%q pane=%q ok=%v", site, socket, session, target, pane, ok)
	}
	if _, _, _, _, _, ok := m.LookupTargetPane("node-a", socketRef, "$1", "%2"); ok {
		t.Fatal("non-agent pane should not be a valid target")
	}
}

type recordingRunner struct{ commands []string }

func (r *recordingRunner) Run(_ context.Context, _ fleet.Site, cmd string) ([]byte, error) {
	r.commands = append(r.commands, cmd)
	return nil, nil
}

func taggedManager(runner fleet.CommandRunner) *fleet.Manager {
	return &fleet.Manager{Runner: runner, DisableFwd: true, States: map[string]*fleet.SiteState{
		"node-a": {
			Site: fleet.Site{ID: "node-a", Host: "h", User: "root"},
			Discovery: fleet.Discovery{
				Sockets: []string{"/tmp/tmux-0/default"},
				Panes: []fleet.Pane{
					{Socket: "/tmp/tmux-0/default", SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%1", Agent: "claude"},
					{Socket: "/tmp/tmux-0/default", SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%2"},
				},
			},
		},
	}}
}

func TestSetPaneTagSyncsTmuxTitle(t *testing.T) {
	runner := &recordingRunner{}
	m := taggedManager(runner)
	socketRef := fleet.SocketID("node-a", "/tmp/tmux-0/default")
	if err := m.SetPaneTag(context.Background(), "node-a", fleet.TagRequest{SocketID: socketRef, PaneID: "%1", Tag: " fix 'auth' ", Color: "#22C55E"}); err != nil {
		t.Fatal(err)
	}
	cmd := runner.commands[0]
	quoted := fleet.ShellQuote("fix 'auth'")
	for _, want := range []string{
		"set-option -p -t '%1' @loom_tag " + quoted,
		"set-option -p -t '%1' @loom_color '#22c55e'",
		"select-pane -t '%1' -T " + quoted,
		"set-hook -p -t '%1' pane-title-changed",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command missing %q:\n%s", want, cmd)
		}
	}

	runner.commands = nil
	m = taggedManager(runner) // the refresh above replaced discovery with the fake runner's empty output
	if err := m.SetPaneTag(context.Background(), "node-a", fleet.TagRequest{SocketID: socketRef, PaneID: "%1"}); err != nil {
		t.Fatal(err)
	}
	if cmd := runner.commands[0]; !strings.Contains(cmd, "set-option -p -u -t '%1' @loom_tag") || !strings.Contains(cmd, "select-pane -t '%1' -T ''") || !strings.Contains(cmd, "set-hook -p -u -t '%1' pane-title-changed") {
		t.Errorf("clearing tag produced unexpected command:\n%s", cmd)
	}
}

func TestSetPaneTagRejectsBadInput(t *testing.T) {
	m := taggedManager(&recordingRunner{})
	socketRef := fleet.SocketID("node-a", "/tmp/tmux-0/default")
	for name, req := range map[string]fleet.TagRequest{
		"non-agent pane": {SocketID: socketRef, PaneID: "%2", Tag: "x"},
		"bad pane id":    {SocketID: socketRef, PaneID: "%1; rm", Tag: "x"},
		"bad color":      {SocketID: socketRef, PaneID: "%1", Color: "red"},
		"control char":   {SocketID: socketRef, PaneID: "%1", Tag: "a\nb"},
		"too long":       {SocketID: socketRef, PaneID: "%1", Tag: strings.Repeat("x", fleet.MaxTagLength+1)},
		"wrong socket":   {SocketID: "nope", PaneID: "%1", Tag: "x"},
	} {
		if err := m.SetPaneTag(context.Background(), "node-a", req); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

// TestSetPaneTagAgainstRealTmux runs the generated commands against a
// throwaway tmux server: the tag must round-trip through discovery, survive a
// title escape from the pane, and never execute "#(...)" from tag text.
func TestSetPaneTagAgainstRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	dir, err := os.MkdirTemp("", "lt") // short path keeps the tag under maxTagLength
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	marker := filepath.Join(dir, "pwned")
	tmux := func(args ...string) string {
		out, err := exec.Command("tmux", append([]string{"-S", sock}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	tmux("new-session", "-d", "sleep", "60")
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", sock, "kill-server").Run() })
	paneID := tmux("display", "-p", "-t", "%0", "#{pane_id}")
	m := &fleet.Manager{Runner: localShellRunner{}, DisableFwd: true, States: map[string]*fleet.SiteState{
		"local": {Site: fleet.Site{ID: "local"}, Discovery: fleet.Discovery{Sockets: []string{sock}, Panes: []fleet.Pane{{Socket: sock, PaneID: paneID, Agent: "claude"}}}},
	}}
	tag := "fix 'auth' | #2 #(touch " + marker + ") #{pane_id}"
	var d fleet.Discovery
	if err := m.SetPaneTag(context.Background(), "local", fleet.TagRequest{SocketID: fleet.SocketID("local", sock), PaneID: paneID, Tag: tag, Color: "#22c55e"}); err != nil {
		t.Fatal(err)
	}
	if got := tmux("display", "-p", "-t", paneID, "#{pane_title}"); got != tag {
		t.Fatalf("pane title = %q, want %q", got, tag)
	}
	d, err = fleet.ParseDiscovery("SOCKET\t" + sock + "\n" + tmux("list-panes", "-a", "-F", "PANE|#{session_id}|#{session_name}|#{window_id}|#{window_name}|#{pane_id}|#{pane_pid}|#{pane_current_command}|#{@loom_color}|#{@loom_tag}"))
	if err != nil || len(d.Panes) != 1 || d.Panes[0].Tag != tag || d.Panes[0].Color != "#22c55e" {
		t.Fatalf("discovery round-trip failed: %v %#v", err, d.Panes)
	}
	tty := tmux("display", "-p", "-t", paneID, "#{pane_tty}")
	if err := os.WriteFile(tty, []byte("\x1b]2;Claude Code\x1b\\"), 0); err != nil {
		t.Fatal(err)
	}
	var title string
	for i := 0; i < 20; i++ {
		time.Sleep(50 * time.Millisecond)
		if title = tmux("display", "-p", "-t", paneID, "#{pane_title}"); title == tag {
			break
		}
	}
	if title != tag {
		t.Fatalf("title after escape = %q, want tag restored", title)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("tag text was executed as a tmux #() command")
	}
	// The refresh after SetPaneTag scans the default socket dirs, not ours.
	m.States["local"].Discovery = fleet.Discovery{Sockets: []string{sock}, Panes: []fleet.Pane{{Socket: sock, PaneID: paneID, Agent: "claude"}}}
	if err := m.SetPaneTag(context.Background(), "local", fleet.TagRequest{SocketID: fleet.SocketID("local", sock), PaneID: paneID}); err != nil {
		t.Fatal(err)
	}
	if got := tmux("display", "-p", "-t", paneID, "[#{@loom_tag}][#{@loom_color}][#{pane_title}]"); got != "[][][]" {
		t.Fatalf("clear left %s", got)
	}
}

func TestNewestTerminalClientTakesControl(t *testing.T) {
	s := &Server{Active: map[string]*terminalClient{}}
	first, second := &terminalClient{}, &terminalClient{}
	s.claimWriter("k", first)
	if !first.writer.Load() {
		t.Fatal("first client should write")
	}
	s.claimWriter("k", second)
	if first.writer.Load() || !second.writer.Load() {
		t.Fatal("newest client should take control from the previous writer")
	}
	s.releaseWriter("k", first) // a stale close must not drop the new writer
	if s.Active["k"] != second {
		t.Fatal("releasing a demoted client removed the current writer")
	}
	s.releaseWriter("k", second)
	if _, ok := s.Active["k"]; ok {
		t.Fatal("writer not released")
	}
}

type localShellRunner struct{}

func (localShellRunner) Run(ctx context.Context, _ fleet.Site, cmd string) ([]byte, error) {
	return exec.CommandContext(ctx, "sh", "-c", cmd).Output()
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
