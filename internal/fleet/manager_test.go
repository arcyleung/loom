package fleet

import (
	"os"
	"path/filepath"
	"testing"
)

// A forward whose ssh process died must be restarted on the next discovery
// pass instead of staying in the error state forever.
func TestReconcileRestartsFailedForward(t *testing.T) {
	bin := t.TempDir()
	// Fake ssh that stays alive like `ssh -N` would.
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	site := Site{ID: "s1", Host: "example.invalid", User: "u", Port: 22}
	m := &Manager{runtimeDir: t.TempDir(), forwards: map[string]*Forward{}}
	state := &SiteState{Site: site, Discovery: Discovery{Sockets: []string{"/tmp/tmux-1000/default"}}}
	key := site.ID + "\x00/tmp/tmux-1000/default"

	m.mu.Lock()
	m.forwards[key] = &Forward{SiteID: site.ID, RemoteSocket: "/tmp/tmux-1000/default", Status: "error", Error: "exit status 255"}
	m.reconcileForwardsLocked(state)
	f := m.forwards[key]
	m.mu.Unlock()

	if f == nil || f.Status != "healthy" || f.cmd == nil {
		t.Fatalf("forward not restarted: %+v", f)
	}
	m.mu.Lock()
	m.stopForwardLocked(key, f)
	m.mu.Unlock()
}
