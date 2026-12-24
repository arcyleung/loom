package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/trajectory"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeCopier records what it was asked to copy and reads the staged files.
type fakeCopier struct {
	site     fleet.Site
	dir      string
	contents map[string]string
	stage    string
	exists   map[string]bool
	err      error
}

func (c *fakeCopier) Upload(_ context.Context, site fleet.Site, dir string, files []fleet.UploadFile) ([]fleet.UploadResult, error) {
	c.site, c.dir, c.contents = site, dir, map[string]string{}
	var out []fleet.UploadResult
	for _, f := range files {
		b, err := os.ReadFile(f.LocalPath)
		if err != nil {
			return nil, err
		}
		c.stage = filepath.Dir(f.LocalPath)
		c.contents[f.Name] = string(b)
		r := fleet.UploadResult{Name: f.Name, Size: f.Size, Status: fleet.UploadOK}
		if c.exists[f.Name] {
			r.Status, r.Error = fleet.UploadExists, "a file with this name already exists"
		}
		out = append(out, r)
	}
	return out, c.err
}

const uploadSocket = "/tmp/tmux-0/default"

func uploadServer(t *testing.T, cwd string) (*Server, http.Handler, *fakeCopier) {
	t.Helper()
	s, _ := testServer(t)
	s.Manager = &fleet.Manager{States: map[string]*fleet.SiteState{
		"node-a": {Site: fleet.Site{ID: "node-a", Host: "h", User: "root", Port: 22}, Discovery: fleet.Discovery{
			Sockets: []string{uploadSocket},
			Panes: []fleet.Pane{
				{Socket: uploadSocket, SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%1", Agent: "claude", CWD: cwd},
				{Socket: uploadSocket, SessionID: "$1", SessionName: "review", WindowID: "@1", PaneID: "%2", CWD: "/root"},
			},
		}},
	}}
	l, err := trajectory.OpenEventLog("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s.Events = l
	c := &fakeCopier{}
	s.Uploader = c
	return s, s.Handler(), c
}

type upPart struct{ name, body string }

func doUpload(t *testing.T, h http.Handler, pane string, parts ...upPart) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("note", "ignored")
	for _, p := range parts {
		hdr := textproto.MIMEHeader{}
		// Written by hand so names with separators reach the server unchanged.
		hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, p.name))
		w, err := mw.CreatePart(hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(p.body))
	}
	_ = mw.Close()
	url := "/api/v1/sites/node-a/upload?socket_id=" + fleet.SocketID("node-a", uploadSocket) + "&pane_id=" + strings.ReplaceAll(pane, "%", "%25")
	req := httptest.NewRequest(http.MethodPost, url, &buf)
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestUploadHTTP(t *testing.T) {
	s, h, c := uploadServer(t, "/work/repo")
	c.exists = map[string]bool{"old.txt": true}
	code, got := doUpload(t, h, "%1", upPart{"a b.txt", "hello"}, upPart{"../escape", "x"}, upPart{"old.txt", "new"}, upPart{"a b.txt", "dup"})
	if code != http.StatusOK {
		t.Fatalf("upload: %d %v", code, got)
	}
	if c.site.ID != "node-a" || c.dir != "/work/repo" || c.contents["a b.txt"] != "hello" || c.contents["old.txt"] != "new" || len(c.contents) != 2 {
		t.Fatalf("copier got site=%q dir=%q contents=%v", c.site.ID, c.dir, c.contents)
	}
	if _, err := os.Stat(c.stage); !os.IsNotExist(err) {
		t.Errorf("staging dir %s not removed: %v", c.stage, err)
	}
	res := got["results"].([]any)
	want := [][2]string{{"a b.txt", "uploaded"}, {"../escape", "error"}, {"old.txt", "exists"}, {"a b.txt", "error"}}
	if len(res) != len(want) {
		t.Fatalf("results: %v", res)
	}
	for i, w := range want {
		r := res[i].(map[string]any)
		if r["name"] != w[0] || r["status"] != w[1] {
			t.Errorf("result %d = %v, want %v", i, r, w)
		}
	}
	evs, err := s.Events.Query(context.Background(), trajectory.EventQuery{Kinds: []string{event.EventUpload}})
	if err != nil || len(evs) != 1 {
		t.Fatalf("events: %v %v", evs, err)
	}
	e := evs[0]
	if e.SiteID != "node-a" || e.PaneID != "%1" || e.AgentID != fleet.SessionNodeID("node-a", uploadSocket, "review") || !strings.Contains(e.Text, "uploaded 1 of 4 files to /work/repo") {
		t.Errorf("event: %#v", e)
	}
	if b, _ := json.Marshal(e); strings.Contains(string(b), "hello") {
		t.Errorf("event leaks file contents: %s", b)
	}
}

func TestUploadHTTPDeletedCWD(t *testing.T) {
	deletedServer := func() (*Server, http.Handler, *fakeCopier) {
		s, h, c := uploadServer(t, "/arthur/loom")
		s.Manager.States["node-a"].Discovery.Panes[0].CWDDeleted = true
		return s, h, c
	}

	// The directory is gone: a clear error, no copy, and the reason per file.
	s, h, c := deletedServer()
	c.err = fmt.Errorf("ssh node-a: target directory does not exist: %w", fleet.ErrUploadDirMissing)
	code, got := doUpload(t, h, "%1", upPart{"a.md", "x"})
	want := "the agent's working directory was deleted: /arthur/loom; cd the agent somewhere that exists"
	if code != http.StatusConflict || got["error"] != "cwd_deleted" || got["message"] != want || got["cwd_deleted"] != true {
		t.Fatalf("deleted cwd: %d %v", code, got)
	}
	if r := got["results"].([]any)[0].(map[string]any); r["status"] != "error" || r["error"] != want {
		t.Errorf("result: %v", r)
	}
	evs, err := s.Events.Query(context.Background(), trajectory.EventQuery{Kinds: []string{event.EventUpload}})
	if err != nil || len(evs) != 1 || evs[0].Attrs["cwd_deleted"] != true {
		t.Fatalf("events: %v %v", evs, err)
	}

	// Other copy errors keep their meaning.
	_, h, c = deletedServer()
	c.err = fmt.Errorf("ssh node-a: connection refused")
	if code, got := doUpload(t, h, "%1", upPart{"a.md", "x"}); code != http.StatusBadGateway || got["error"] != "upload_failed" {
		t.Errorf("other error: %d %v", code, got)
	}

	// A directory exists at the path again (recreated): upload there, say so.
	_, h, c = deletedServer()
	code, got = doUpload(t, h, "%1", upPart{"a.md", "x"})
	if code != http.StatusOK || c.dir != "/arthur/loom" || got["cwd_deleted"] != true || !strings.Contains(fmt.Sprint(got["notice"]), "deleted") {
		t.Errorf("recreated dir: %d dir=%q %v", code, c.dir, got)
	}

	// Without the deleted flag a missing directory is an ordinary failure.
	_, h, c = uploadServer(t, "/work/repo")
	c.err = fleet.ErrUploadDirMissing
	if code, got := doUpload(t, h, "%1", upPart{"a.md", "x"}); code != http.StatusBadGateway || got["cwd_deleted"] != nil {
		t.Errorf("missing dir, not deleted: %d %v", code, got)
	}
}

func TestUploadHTTPRejects(t *testing.T) {
	_, h, c := uploadServer(t, "/work/repo")
	if code, _ := doUpload(t, h, "%2", upPart{"a", "x"}); code != http.StatusNotFound {
		t.Errorf("non-agent pane: %d", code)
	}
	if code, _ := doUpload(t, h, "%9", upPart{"a", "x"}); code != http.StatusNotFound {
		t.Errorf("unknown pane: %d", code)
	}
	if code, _ := doUpload(t, h, "%1"); code != http.StatusBadRequest {
		t.Errorf("no files: %d", code)
	}
	big := strings.Repeat("x", MaxUploadBytes+1)
	if code, got := doUpload(t, h, "%1", upPart{"big", big}); code != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: %d %v", code, got)
	}
	if c.dir != "" {
		t.Errorf("copier called for a rejected request: %q", c.dir)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sites/node-a/upload?socket_id=x&pane_id=%251", strings.NewReader("x"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated upload: %d", rec.Code)
	}

	_, h, _ = uploadServer(t, "")
	if code, _ := doUpload(t, h, "%1", upPart{"a", "x"}); code != http.StatusConflict {
		t.Errorf("unknown cwd: %d", code)
	}
	_, h, c = uploadServer(t, "/work/repo")
	c.err = fmt.Errorf("ssh node-a: connection refused")
	code, got := doUpload(t, h, "%1", upPart{"a", "x"})
	if code != http.StatusBadGateway || !strings.Contains(fmt.Sprint(got["results"]), "connection refused") {
		t.Errorf("copy failure: %d %v", code, got)
	}
}
