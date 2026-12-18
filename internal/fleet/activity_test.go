package fleet

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNextActivity(t *testing.T) {
	t0 := time.Unix(100, 0)
	t1 := t0.Add(2 * time.Second)
	// Marker agents follow the marker only; screen changes alone are not work.
	a := nextActivity(PaneActivity{}, false, "claude", activitySample{marker: true, hash: "1"}, t0)
	if a.State != ActivityWorking || !a.Since.Equal(t0) {
		t.Fatalf("marker should mean working: %#v", a)
	}
	b := nextActivity(a, true, "claude", activitySample{marker: true, hash: "2"}, t1)
	if b.State != ActivityWorking || !b.Since.Equal(t0) {
		t.Fatalf("unchanged state must keep Since: %#v", b)
	}
	c := nextActivity(b, true, "claude", activitySample{hash: "3"}, t1)
	if c.State != ActivityIdle || !c.Since.Equal(t1) {
		t.Fatalf("no marker should mean idle even if the screen changed: %#v", c)
	}
	// Agents without a marker fall back to screen changes.
	d := nextActivity(PaneActivity{}, false, "codeagentcli", activitySample{hash: "1"}, t0)
	if d.State != ActivityIdle {
		t.Fatalf("first sample has nothing to compare: %#v", d)
	}
	if e := nextActivity(d, true, "codeagentcli", activitySample{hash: "2"}, t1); e.State != ActivityWorking {
		t.Fatalf("changed screen should mean working: %#v", e)
	}
	if f := nextActivity(d, true, "codeagentcli", activitySample{hash: "1"}, t1); f.State != ActivityIdle {
		t.Fatalf("static screen should mean idle: %#v", f)
	}
}

func TestParseActivityIgnoresJunk(t *testing.T) {
	got := parseActivity("ACT|0|1|123\nACT|1|0|456\nACT|9|1|x\nnoise\nACT|x|1|1\n", 2)
	if len(got) != 2 || !got[0].marker || got[1].marker || got[1].hash != "456" {
		t.Fatalf("unexpected samples: %#v", got)
	}
}

func TestMergeActivity(t *testing.T) {
	for _, tc := range [][3]string{{"", "", ""}, {"", "idle", "idle"}, {"idle", "working", "working"}, {"working", "idle", "working"}, {"idle", "", "idle"}} {
		if got := MergeActivity(tc[0], tc[1]); got != tc[2] {
			t.Errorf("mergeActivity(%q,%q)=%q want %q", tc[0], tc[1], got, tc[2])
		}
	}
}

// TestPollActivityAgainstRealTmux runs the generated script on a throwaway
// tmux server with a Claude-like footer, then switches the pane to idle.
func TestPollActivityAgainstRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	dir, err := os.MkdirTemp("", "la")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	screen := filepath.Join(dir, "screen")
	write := func(body string) {
		if err := os.WriteFile(screen, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The transcript mentions the marker far above the footer; only the
	// footer may count.
	write("user: what does esc to interrupt do?\n" + strings.Repeat("transcript line\n", 12) + "· Envisioning… (43s)\n❯ \n  ⏵⏵ bypass permissions on · esc to interrupt\n")
	loop := "while :; do clear; cat " + screen + "; sleep 0.2; done"
	if out, err := exec.Command("tmux", "-S", sock, "new-session", "-d", "-x", "120", "-y", "40", "sh", "-c", loop).CombinedOutput(); err != nil {
		t.Fatalf("tmux: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", sock, "kill-server").Run() })
	m := &Manager{Runner: localShellRunner{}, activityBusy: map[string]bool{}, States: map[string]*SiteState{
		"local": {Site: Site{ID: "local"}, Status: "healthy", Discovery: Discovery{Sockets: []string{sock}, Panes: []Pane{{Socket: sock, PaneID: "%0", Agent: "claude"}}}},
	}}
	poll := func() PaneActivity {
		time.Sleep(600 * time.Millisecond)
		if err := m.PollActivity(context.Background(), "local"); err != nil {
			t.Fatal(err)
		}
		return m.States["local"].Activity[ActivityKey(sock, "%0")]
	}
	if a := poll(); a.State != ActivityWorking {
		t.Fatalf("footer marker not detected: %#v", a)
	}
	write("user: what does esc to interrupt do?\n" + strings.Repeat("transcript line\n", 12) + "✻ Cooked for 40s\n❯ \n  ⏵⏵ bypass permissions on\n")
	if a := poll(); a.State != ActivityIdle {
		t.Fatalf("transcript mention must not count as working: %#v", a)
	}
}

type localShellRunner struct{}

func (localShellRunner) Run(ctx context.Context, _ Site, cmd string) ([]byte, error) {
	return exec.CommandContext(ctx, "sh", "-c", cmd).Output()
}
