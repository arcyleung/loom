package server

import (
	"encoding/json"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/notes"
	"loom/internal/trajectory"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	t.Setenv("LOOM_TOKEN", "test-token")
	m := &fleet.Manager{States: map[string]*fleet.SiteState{}}
	s, err := NewServer(m, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, s.Handler()
}

func doJSON(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestNotesHTTPGetPutConflict(t *testing.T) {
	s, h := testServer(t)
	code, got := doJSON(t, h, http.MethodGet, "/api/v1/notes", "")
	if code != 200 || got["version"].(float64) != 0 || got["has_user_data"] != false {
		t.Fatalf("GET: %d %v", code, got)
	}
	body := `{"base_version":0,"data":{"nodeData":{"id":"loom-root","topic":"Loom","children":[{"id":"note-a","topic":"mine"}]}}}`
	code, got = doJSON(t, h, http.MethodPut, "/api/v1/notes", body)
	if code != 200 || got["version"].(float64) != 1 || got["has_user_data"] != true {
		t.Fatalf("PUT: %d %v", code, got)
	}
	_, _ = s.Notes.Update(func(d map[string]any) (bool, error) {
		_, n := notes.ApplyNotesOperations(d, []notes.NotesOperation{{Op: "add_note", Text: "agent"}})
		return n > 0, nil
	})
	code, got = doJSON(t, h, http.MethodPut, "/api/v1/notes", strings.Replace(body, `"base_version":0`, `"base_version":1`, 1))
	if code != http.StatusConflict || got["version"].(float64) != 2 || !strings.Contains(mustJSON(got["data"]), `"topic":"agent"`) {
		t.Fatalf("stale PUT: %d %v", code, got)
	}
}

func TestEventsHTTPIngestQueryAndSearch(t *testing.T) {
	s, h := testServer(t)
	l, err := trajectory.OpenEventLog("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s.Events = l
	code, got := doJSON(t, h, http.MethodPost, "/api/v1/events", `{"events":[{"kind":"git_push","agent_id":"agent-10","repo":"sdxl","commit":"abc","text":"push VAE fix","source":"spoofed","seq":99}]}`)
	if code != 200 || !strings.Contains(mustJSON(got), `"source":"ingest"`) || strings.Contains(mustJSON(got), `"seq":99`) {
		t.Fatalf("ingest: %d %v", code, got)
	}
	if code, _ := doJSON(t, h, http.MethodPost, "/api/v1/events", `{"events":[{"kind":"Bad Kind"}]}`); code != 400 {
		t.Fatalf("bad kind accepted: %d", code)
	}
	s.RecordEvents([]event.Event{{Kind: event.EventActivity, AgentID: "agent-20", Text: "working"}})
	code, got = doJSON(t, h, http.MethodGet, "/api/v1/events?after=1&order=asc", "")
	if code != 200 || len(got["events"].([]any)) != 1 || !strings.Contains(mustJSON(got), `"agent_id":"agent-20"`) {
		t.Fatalf("query after: %d %v", code, got)
	}
	code, got = doJSON(t, h, http.MethodGet, "/api/v1/notes/search?q=vae", "")
	if code != 200 || len(got["log_hits"].([]any)) != 1 {
		t.Fatalf("search: %d %v", code, got)
	}
	if code, _ := doJSON(t, h, http.MethodGet, "/api/v1/events?since=yesterday", ""); code != 400 {
		t.Fatalf("bad since accepted: %d", code)
	}
}
