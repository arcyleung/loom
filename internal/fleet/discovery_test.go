package fleet

import "testing"

func TestParseDiscoveryAndAgentAncestry(t *testing.T) {
	output := "SOCKET\t/tmp/tmux-0/default\n" +
		"SOCKET\t/tmp/tmux-0/default\n" +
		"PANE|$0|work|@0|main|%0|100|bash\n" +
		"PROC\t100\t90\tbash\n" +
		"PROC\t90\t1\tclaude\n"
	d, err := ParseDiscovery(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Sockets) != 1 || len(d.Panes) != 1 {
		t.Fatalf("unexpected discovery: %#v", d)
	}
	if d.Panes[0].Agent != "claude" || d.Panes[0].Socket != "/tmp/tmux-0/default" {
		t.Fatalf("agent ancestry not detected: %#v", d.Panes[0])
	}
}

func TestShellQuote(t *testing.T) {
	if got, want := ShellQuote("a'b"), "'a'\\''b'"; got != want {
		t.Fatalf("shellQuote() = %q, want %q", got, want)
	}
}

func TestParseDiscoveryPaneTags(t *testing.T) {
	output := "SOCKET\t/tmp/tmux-0/default\n" +
		"PANE|$0|work|@0|main|%0|100|claude|#22c55e|auth | refactor\n" +
		"PANE|$0|work|@0|main|%1|101|codex|bogus|\n"
	d, err := ParseDiscovery(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Panes[0]; got.Tag != "auth | refactor" || got.Color != "#22c55e" {
		t.Fatalf("tag not parsed: %#v", got)
	}
	if got := d.Panes[1]; got.Tag != "" || got.Color != "" {
		t.Fatalf("invalid color should be dropped: %#v", got)
	}
}

func TestParseDiscoveryTitleAndCWD(t *testing.T) {
	output := "HOST\tgx10-0fd3\n" +
		"SOCKET\t/tmp/tmux-0/default\n" +
		"PANE|$0|0|@0|main|%0|100|claude\n" +
		"PANE|$0|0|@0|main|%1|101|codex|#22c55e|auth\n" +
		"PANE|$0|0|@0|main|%2|102|bash\n" +
		"TITLE|%0|✳ SDXL inference | server\n" +
		"TITLE|%1|auth\n" +
		"TITLE|%2|gx10-0fd3\n" +
		"CWD|%0|/shared/a|b dir\n" +
		"CWD|%1|/home/bmc\n"
	d, err := ParseDiscovery(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Panes[0]; got.Title != "SDXL inference | server" || got.CWD != "/shared/a|b dir" {
		t.Fatalf("title/cwd not parsed: %#v", got)
	}
	if got := d.Panes[1]; got.Title != "" || got.CWD != "/home/bmc" {
		t.Fatalf("title mirroring tag should be dropped: %#v", got)
	}
	if got := d.Panes[2]; got.Title != "" || got.CWD != "" {
		t.Fatalf("hostname title should be dropped: %#v", got)
	}
}

func TestParseDiscoveryDeletedCWD(t *testing.T) {
	// Real output from a pane whose shell sat in a MooseFS directory when the
	// FUSE mount was replaced: the kernel reports the path relative to the
	// detached mount and appends " (deleted)".
	output := "SOCKET\t/tmp/tmux-0/default\n" +
		"PANE|$1|1|@1|claude|%20|4105861|claude||loom-dev\n" +
		"PANE|$1|1|@1|claude|%21|3081270|bash||\n" +
		"CWD|%20|/arthur/loom (deleted)\n" +
		"CWD|%21|/srv/a (deleted)/b\n"
	d, err := ParseDiscovery(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Panes[0]; got.CWD != "/arthur/loom" || !got.CWDDeleted {
		t.Fatalf("deleted cwd not normalized: %#v", got)
	}
	if got := d.Panes[1]; got.CWD != "/srv/a (deleted)/b" || got.CWDDeleted {
		t.Fatalf("suffix only counts at the end: %#v", got)
	}
}

func TestNormalizeCWD(t *testing.T) {
	for _, c := range []struct {
		in, want string
		deleted  bool
	}{
		{"/work/repo", "/work/repo", false},
		{"/work/repo (deleted)", "/work/repo", true},
		{"/ (deleted)", "/", true},
		{"/a b (deleted) (deleted)", "/a b (deleted)", true},
		{" (deleted)", " (deleted)", false},
		{"", "", false},
	} {
		got, del := NormalizeCWD(c.in)
		if got != c.want || del != c.deleted {
			t.Errorf("NormalizeCWD(%q) = %q, %v; want %q, %v", c.in, got, del, c.want, c.deleted)
		}
	}
}

func TestParseDiscoveryServerPID(t *testing.T) {
	output := "SOCKET\t/tmp/tmux-0/default\n" +
		"PANE|$0|work|@0|main|%3|100|claude||\n" +
		"SRV|%3|4242\n"
	d, err := ParseDiscovery(output)
	if err != nil {
		t.Fatal(err)
	}
	if d.Panes[0].ServerPID != 4242 {
		t.Fatalf("server pid not parsed: %#v", d.Panes[0])
	}
	if got := PaneKeyOf("s", d.Panes[0]); got != "s|/tmp/tmux-0/default|4242|%3" {
		t.Fatalf("pane key = %q", got)
	}
}
