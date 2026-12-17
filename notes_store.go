package loom

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// NotesStore holds the Notes mind map on the Loom head. Browsers and MCP
// clients read and write it through the head, so every client sees one graph.
//
// Versions increase on every change. userVersion is the version of the last
// change made by a person or agent (a browser save or an MCP edit), as opposed
// to a live merge from discovery. A save based on an older userVersion is a
// conflict; a save that only missed live merges is accepted and re-merged,
// because the live merge owns those fields anyway.
type NotesStore struct {
	mu          sync.Mutex
	path        string
	version     int64
	userVersion int64
	hasUserData bool
	updatedAt   time.Time
	data        map[string]any
	subs        map[chan int64]struct{}
}

// ErrNotesConflict is returned when a save is based on a stale user version.
var ErrNotesConflict = errors.New("notes changed since base_version")

type notesFile struct {
	Version     int64          `json:"version"`
	UserVersion int64          `json:"user_version"`
	HasUserData bool           `json:"has_user_data"`
	UpdatedAt   time.Time      `json:"updated_at"`
	Data        map[string]any `json:"data"`
}

// NotesSnapshot is a copy of the store's state; Data may be modified freely.
type NotesSnapshot struct {
	Version     int64          `json:"version"`
	HasUserData bool           `json:"has_user_data"`
	UpdatedAt   time.Time      `json:"updated_at"`
	Data        map[string]any `json:"data"`
}

// OpenNotesStore loads path, or starts empty when it does not exist. An empty
// path keeps the store in memory only (tests, or no data dir configured).
func OpenNotesStore(path string) (*NotesStore, error) {
	s := &NotesStore{path: path, data: newNotesMap(), subs: map[chan int64]struct{}{}}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read notes store: %w", err)
	}
	var f notesFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse notes store %s: %w", path, err)
	}
	if root, _ := f.Data["nodeData"].(map[string]any); root != nil {
		s.data = f.Data
	}
	s.version, s.userVersion, s.hasUserData, s.updatedAt = f.Version, f.UserVersion, f.HasUserData, f.UpdatedAt
	return s, nil
}

func cloneJSON(v map[string]any) map[string]any {
	b, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func (s *NotesStore) snapshotLocked() NotesSnapshot {
	return NotesSnapshot{Version: s.version, HasUserData: s.hasUserData, UpdatedAt: s.updatedAt, Data: cloneJSON(s.data)}
}

func (s *NotesStore) Get() NotesSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

// commitLocked persists data as the next version and notifies subscribers.
func (s *NotesStore) commitLocked(data map[string]any, user bool) error {
	next := s.version + 1
	f := notesFile{Version: next, UserVersion: s.userVersion, HasUserData: s.hasUserData, UpdatedAt: time.Now().UTC(), Data: data}
	if user {
		f.UserVersion, f.HasUserData = next, true
	}
	if s.path != "" {
		if err := writeFileAtomic(s.path, f); err != nil {
			return err
		}
	}
	s.data, s.version, s.userVersion, s.hasUserData, s.updatedAt = data, next, f.UserVersion, f.HasUserData, f.UpdatedAt
	for ch := range s.subs {
		select {
		case ch <- next:
		default: // subscriber is behind; it re-reads the latest version anyway
		}
	}
	return nil
}

// writeFileAtomic writes v as JSON to path through a temp file (mode 0600)
// and a rename.
func writeFileAtomic(path string, v any) error {
	base := filepath.Base(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s dir: %w", base, err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+strings.TrimSuffix(base, filepath.Ext(base))+"-*.json")
	if err != nil {
		return fmt.Errorf("write %s: %w", base, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", base, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", base, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write %s: %w", base, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", base, err)
	}
	return nil
}

// Put replaces the map with data from a client that last saw baseVersion.
// Live fields are re-merged from states before saving.
func (s *NotesStore) Put(baseVersion int64, data map[string]any, states []SiteState) (NotesSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if baseVersion < s.userVersion {
		return s.snapshotLocked(), ErrNotesConflict
	}
	merged := mergeNotes(cloneJSON(data), states)
	if err := s.commitLocked(merged, true); err != nil {
		return NotesSnapshot{}, err
	}
	return s.snapshotLocked(), nil
}

// Update applies fn to a copy of the current map and saves the result as a
// user change when fn reports a change. Used by MCP edits and the Notes chat.
func (s *NotesStore) Update(fn func(data map[string]any) (bool, error)) (NotesSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := cloneJSON(s.data)
	changed, err := fn(data)
	if err != nil {
		return s.snapshotLocked(), err
	}
	if changed {
		if err := s.commitLocked(data, true); err != nil {
			return NotesSnapshot{}, err
		}
	}
	return s.snapshotLocked(), nil
}

// MergeLive refreshes live site and session nodes; it bumps the version only
// when something actually changed.
func (s *NotesStore) MergeLive(states []SiteState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, _ := json.Marshal(s.data)
	merged := mergeNotes(cloneJSON(s.data), states)
	after, _ := json.Marshal(merged)
	if bytes.Equal(before, after) {
		return nil
	}
	return s.commitLocked(merged, false)
}

// Subscribe returns a channel that receives new versions until cancel is called.
func (s *NotesStore) Subscribe() (<-chan int64, func()) {
	ch := make(chan int64, 1)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}
}

// Notify wakes subscribers without changing the map, e.g. after a new agent
// log entry, so open Notes views refresh their side pane.
func (s *NotesStore) Notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- s.version:
		default:
		}
	}
}
