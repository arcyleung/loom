package notes

import (
	"errors"
	"loom/internal/fleet"
	"path/filepath"
	"testing"
	"time"
)

func TestNotesStorePersistsAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.json")
	s, err := OpenNotesStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if snap := s.Get(); snap.Version != 0 || snap.HasUserData {
		t.Fatalf("fresh store: %+v", snap)
	}
	data := newNotesMap()
	AppendChild(data["nodeData"].(map[string]any), map[string]any{"id": "note-1", "topic": "hello"})
	snap, err := s.Put(0, data, nil)
	if err != nil || snap.Version != 1 || !snap.HasUserData {
		t.Fatalf("put: %+v %v", snap, err)
	}
	s2, err := OpenNotesStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.Get(); got.Version != 1 || !got.HasUserData || IndexNotes(got.Data["nodeData"].(map[string]any)).Nodes["note-1"] == nil {
		t.Fatalf("reload lost data: %s", mustJSON(got))
	}
}

func TestNotesStoreConflictOnlyForUserEdits(t *testing.T) {
	s, _ := OpenNotesStore("")
	sock := "/tmp/tmux-0/default"
	if _, err := s.Put(0, newNotesMap(), nil); err != nil { // v1 (user)
		t.Fatal(err)
	}
	// A live merge (v2) must not make a browser save based on v1 conflict.
	if err := s.MergeLive(notesStates(fleet.Pane{Socket: sock, SessionName: "a", PaneID: "%1", Agent: "claude"})); err != nil {
		t.Fatal(err)
	}
	if v := s.Get().Version; v != 2 {
		t.Fatalf("live merge version = %d", v)
	}
	// An unchanged live merge does not bump the version.
	_ = s.MergeLive(notesStates(fleet.Pane{Socket: sock, SessionName: "a", PaneID: "%1", Agent: "claude"}))
	if v := s.Get().Version; v != 2 {
		t.Fatalf("no-op merge bumped version to %d", v)
	}
	if _, err := s.Put(1, newNotesMap(), nil); err != nil {
		t.Fatalf("save after live merge should be accepted: %v", err)
	}
	// An MCP edit (v4) makes a save based on v3 stale.
	if _, err := s.Update(func(d map[string]any) (bool, error) {
		_, n := ApplyNotesOperations(d, []NotesOperation{{Op: "add_note", Text: "from agent"}})
		return n > 0, nil
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := s.Put(3, newNotesMap(), nil)
	if !errors.Is(err, ErrNotesConflict) || snap.Version != 4 {
		t.Fatalf("expected conflict at v4, got %v %+v", err, snap)
	}
}

func TestNotesStoreSubscribe(t *testing.T) {
	s, _ := OpenNotesStore("")
	ch, cancel := s.Subscribe()
	defer cancel()
	_, _ = s.Put(0, newNotesMap(), nil)
	select {
	case v := <-ch:
		if v != 1 {
			t.Fatalf("got version %d", v)
		}
	case <-time.After(time.Second):
		t.Fatal("no notification")
	}
}
