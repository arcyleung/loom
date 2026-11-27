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
