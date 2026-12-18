package loom

import "testing"

func TestParseDiscoveryAndAgentAncestry(t *testing.T) {
	output := "SOCKET\t/tmp/tmux-0/default\n" +
		"SOCKET\t/tmp/tmux-0/default\n" +
		"PANE|$0|work|@0|main|%0|100|bash\n" +
		"PROC\t100\t90\tbash\n" +
		"PROC\t90\t1\tclaude\n"
	d, err := parseDiscovery(output)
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
	if got, want := shellQuote("a'b"), "'a'\\''b'"; got != want {
		t.Fatalf("shellQuote() = %q, want %q", got, want)
	}
}

func TestParseDiscoveryPaneTags(t *testing.T) {
	output := "SOCKET\t/tmp/tmux-0/default\n" +
		"PANE|$0|work|@0|main|%0|100|claude|#22c55e|auth | refactor\n" +
		"PANE|$0|work|@0|main|%1|101|codex|bogus|\n"
	d, err := parseDiscovery(output)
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
	d, err := parseDiscovery(output)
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
