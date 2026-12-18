package trajectory

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/fleet"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeTranscript is a remote transcript in fakeIngestRunner.
type fakeTranscript struct {
	inode uint64
	data  []byte
}

// fakeIngestRunner answers the ingest script like the real one would, from
// canned mappings (by pane id) and in-memory transcripts.
type fakeIngestRunner struct {
	mu    sync.Mutex
	maps  map[string]mapResult // pane id → mapping
	files map[string]*fakeTranscript
	reqs  []ingestRequest
}

func decodeIngestCommand(cmd string) (ingestRequest, error) {
	var req ingestRequest
	i := strings.LastIndex(cmd, " '")
	if !strings.HasPrefix(cmd, "python3 -I -c ") || i < 0 {
		return req, fmt.Errorf("unexpected command %.40q", cmd)
	}
	arg := strings.ReplaceAll(cmd[i+2:len(cmd)-1], `'\''`, `'`)
	return req, json.Unmarshal([]byte(arg), &req)
}

func (r *fakeIngestRunner) Run(_ context.Context, _ fleet.Site, cmd string) ([]byte, error) {
	req, err := decodeIngestCommand(cmd)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
	var b strings.Builder
	b.WriteString("motd noise\n")
	files := map[string]ingestFile{}
	for k, v := range req.Files {
		files[k] = v
	}
	for _, p := range req.Panes {
		m, ok := r.maps[p.PaneID]
		if !ok {
			m = mapResult{Status: "none"}
		}
		m.I = p.I
		js, _ := json.Marshal(m)
		b.WriteString(req.Marker + "MAP\t" + string(js) + "\n")
		if m.Status == "exact" {
			if _, ok := files[m.Path]; !ok {
				files[m.Path] = ingestFile{}
			}
		}
	}
	for path, k := range files {
		f, ok := r.files[path]
		if !ok {
			b.WriteString(req.Marker + `FILE	{"path":"` + path + `","error":"no such file"}` + "\n")
			continue
		}
		off := k.Offset
		if (k.Inode != 0 && f.inode != k.Inode) || int64(len(f.data)) < off {
			off = 0
		}
		n := int64(len(f.data)) - off
		if n > req.Cap {
			n = req.Cap
		}
		body := f.data[off : off+n]
		js, _ := json.Marshal(fileChunk{Path: path, Size: int64(len(f.data)), Inode: f.inode, Start: off, Len: len(body)})
		b.WriteString(req.Marker + "FILE\t" + string(js) + "\n" + string(body) + "\n")
	}
	return []byte(b.String()), nil
}

func (r *fakeIngestRunner) Append(path, s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[path].data = append(r.files[path].data, s...)
}

const testSock = "/tmp/tmux-1000/default"

func ingestTestSetup(t *testing.T, runner *fakeIngestRunner, maxBytes int64) (*Ingestor, *EventLog, fleet.SiteState, string) {
	t.Helper()
	dir := t.TempDir()
	l, err := OpenEventLog(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	m := &fleet.Manager{Runner: runner, ScanInterval: time.Second, States: map[string]*fleet.SiteState{}}
	ing, err := NewIngestor(m, l, IngestOptions{SpoolDir: filepath.Join(dir, "raw"), MaxBytes: maxBytes, Redact: true})
	if err != nil {
		t.Fatal(err)
	}
	st := fleet.SiteState{Site: fleet.Site{ID: "bmc-40003"}, Status: "healthy", Discovery: fleet.Discovery{Panes: []fleet.Pane{
		{Socket: testSock, ServerPID: 3697670, SessionName: "0", PaneID: "%2", PanePID: 100, Agent: "claude", CWD: "/w/sdxl"},
		{Socket: testSock, ServerPID: 3697670, SessionName: "0", PaneID: "%0", PanePID: 101, Agent: "bash"},
	}}}
	return ing, l, st, dir
}

func queryInt(t *testing.T, l *EventLog, q string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := l.w.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestTailAdvance(t *testing.T) {
	cases := []struct {
		name      string
		data      string
		start     int64
		skip      bool
		cap       int64
		lines     string
		offset    int64
		skipAfter bool
	}{
		{"complete", "a\nb\n", 10, false, 100, "a\nb\n", 14, false},
		{"partial last line", "a\nb", 10, false, 100, "a\n", 12, false},
		{"only partial", "abc", 10, false, 100, "", 10, false},
		{"line longer than cap", "abcd", 10, false, 4, "", 14, true},
		{"skip until newline", "cd\ne\n", 14, true, 4, "e\n", 19, false},
		{"skip continues", "cdef", 14, true, 4, "", 18, true},
		{"skip then partial", "x\nyz", 0, true, 100, "", 2, false},
		{"empty", "", 5, false, 100, "", 5, false},
	}
	for _, c := range cases {
		lines, off, skip := tailAdvance(fileChunk{Start: c.start, Data: []byte(c.data)}, c.skip, c.cap)
		if string(lines) != c.lines || off != c.offset || skip != c.skipAfter {
			t.Errorf("%s: got (%q, %d, %v), want (%q, %d, %v)", c.name, lines, off, skip, c.lines, c.offset, c.skipAfter)
		}
	}
}

func TestParseIngestOutput(t *testing.T) {
	out := "noise MKX\nMKMAP\t{\"i\":0,\"status\":\"exact\",\"agent\":\"claude\",\"path\":\"/p\"}\n" +
		"MKFILE\t{\"path\":\"/p\",\"size\":9,\"inode\":7,\"start\":0,\"len\":9}\nMKFILE\tx\n\n" +
		"MKFILE\t{\"path\":\"/q\",\"error\":\"gone\"}\n"
	maps, files, err := parseIngestOutput([]byte(out), "MK")
	if err != nil {
		t.Fatal(err)
	}
	if len(maps) != 1 || maps[0].Status != "exact" || maps[0].Path != "/p" {
		t.Fatalf("maps = %+v", maps)
	}
	// The body contains the marker itself; length framing keeps it data.
	if len(files) != 2 || string(files[0].Data) != "MKFILE\tx\n" || files[0].Inode != 7 || files[1].Error != "gone" {
		t.Fatalf("files = %+v", files)
	}
	if _, _, err := parseIngestOutput([]byte("MKFILE\t{\"path\":\"/p\",\"len\":50}\nshort"), "MK"); err == nil {
		t.Fatal("expected truncated body error")
	}
}

func TestSpoolAppendTruncatesUncommittedTail(t *testing.T) {
	sp, err := NewSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n, err := sp.Append("site", "run-1", 0, []byte("a\n"))
	if err != nil || n != 2 {
		t.Fatalf("append: %d %v", n, err)
	}
	// Simulate a crash after a spool write that never reached the database.
	if _, err := sp.Append("site", "run-1", 2, []byte("lost\n")); err != nil {
		t.Fatal(err)
	}
	n, err = sp.Append("site", "run-1", 2, []byte("b\n"))
	if err != nil || n != 4 {
		t.Fatalf("append after crash: %d %v", n, err)
	}
	b, _ := sp.Read("site", "run-1", 0, 4)
	if string(b) != "a\nb\n" {
		t.Fatalf("spool = %q", b)
	}
	p, _ := sp.path("site", "run-1")
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("spool mode = %v", st.Mode())
	}
	if _, err := sp.Append("../x", "run", 0, nil); err == nil {
		t.Fatal("expected invalid name error")
	}
}

func TestIngestTailsRotatesAndResumes(t *testing.T) {
	const path = "/home/u/.claude/projects/-w-sdxl/s1.jsonl"
	runner := &fakeIngestRunner{
		maps:  map[string]mapResult{"%2": {Status: "exact", Agent: "claude", Path: path, SessionID: "s1"}},
		files: map[string]*fakeTranscript{path: {inode: 11, data: []byte(`{"type":"mode"}` + "\n" + `{"type":"perm`)}},
	}
	ing, l, st, dir := ingestTestSetup(t, runner, 64)
	ctx := context.Background()
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	runs, _ := l.OpenRuns(ctx)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	r := runs[0]
	wantKey := "bmc-40003|" + testSock + "|3697670|%2"
	if r.Offset != 16 || r.SpoolSize != 16 || r.Inode != 11 || r.PaneKey != wantKey || r.AgentID != fleet.SessionNodeID("bmc-40003", testSock, "0") || r.AgentKind != "claude" || r.SessionID != "s1" {
		t.Fatalf("run after first scan = %+v", r)
	}
	// The partial line completes; the next read starts at the stored offset.
	runner.Append(path, `ission-mode"}`+"\n")
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	if got := runner.reqs[1].Files[path]; got.Offset != 16 || got.Inode != 11 {
		t.Fatalf("second request = %+v", got)
	}
	spool, _ := os.ReadFile(filepath.Join(dir, "raw", "bmc-40003", r.RunID+".jsonl"))
	if string(spool) != `{"type":"mode"}`+"\n"+`{"type":"permission-mode"}`+"\n" {
		t.Fatalf("spool = %q", spool)
	}
	// A restarted head resumes from the stored offset.
	ing2, err := NewIngestor(ing.mgr, l, IngestOptions{SpoolDir: filepath.Join(dir, "raw"), MaxBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	if err := ing2.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	if got := runner.reqs[2].Files[path]; got.Offset != 43 {
		t.Fatalf("resumed request = %+v", got)
	}
	// Truncation (same inode, smaller size) starts a new run from byte 0.
	runner.files[path].data = []byte(`{"type":"x"}` + "\n")
	if err := ing2.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	runs, _ = l.OpenRuns(ctx)
	if len(runs) != 1 || runs[0].RunID == r.RunID || runs[0].Offset != 13 {
		t.Fatalf("runs after truncation = %+v", runs)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM runs WHERE run_id = ? AND ended IS NOT NULL`, r.RunID); n != 1 {
		t.Fatal("old run not ended after truncation")
	}
	// Rotation (new inode) also starts a new run.
	second := runs[0].RunID
	runner.files[path] = &fakeTranscript{inode: 12, data: []byte(`{"type":"y"}` + "\n" + `{"type":"z"}` + "\n")}
	if err := ing2.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	runs, _ = l.OpenRuns(ctx)
	if len(runs) != 1 || runs[0].RunID == second || runs[0].Inode != 12 || runs[0].Offset != 26 {
		t.Fatalf("runs after rotation = %+v", runs)
	}
}

func TestIngestCapAndOversizedLine(t *testing.T) {
	const path = "/t.jsonl"
	long := strings.Repeat("x", 40)
	runner := &fakeIngestRunner{
		maps:  map[string]mapResult{"%2": {Status: "exact", Agent: "claude", Path: path}},
		files: map[string]*fakeTranscript{path: {inode: 1, data: []byte("a\nb\n" + long + "\nc\n")}},
	}
	ing, l, st, _ := ingestTestSetup(t, runner, 16)
	ctx := context.Background()
	var offsets []int64
	for i := 0; i < 5; i++ {
		if err := ing.ScanSite(ctx, st); err != nil {
			t.Fatal(err)
		}
		runs, _ := l.OpenRuns(ctx)
		offsets = append(offsets, runs[0].Offset)
	}
	// 4 bytes of short lines; then 16-byte reads inside the long line are
	// skipped; then the rest of it and "c".
	if fmt.Sprint(offsets) != "[4 20 36 47 47]" {
		t.Fatalf("offsets = %v", offsets)
	}
	runs, _ := l.OpenRuns(ctx)
	if b, _ := ing.spool.Read("bmc-40003", runs[0].RunID, 0, runs[0].SpoolSize); string(b) != "a\nb\nc\n" {
		t.Fatalf("spool = %q", b)
	}
	for _, r := range runner.reqs {
		if r.Cap != 16 {
			t.Fatalf("cap = %d", r.Cap)
		}
	}
}

func TestIngestMappingEventsAndAmbiguity(t *testing.T) {
	const path = "/c.jsonl"
	runner := &fakeIngestRunner{
		maps: map[string]mapResult{
			"%2": {Status: "exact", Agent: "codex", Path: path},
			"%3": {Status: "exact", Agent: "codex", Path: path},
			"%4": {Status: "ambiguous", Agent: "codex", Candidates: []string{"/a", "/b"}},
		},
		files: map[string]*fakeTranscript{path: {inode: 1, data: []byte("{}\n")}},
	}
	ing, l, st, _ := ingestTestSetup(t, runner, 1024)
	st.Discovery.Panes = []fleet.Pane{
		{Socket: testSock, ServerPID: 9, SessionName: "a", PaneID: "%2", PanePID: 1, Agent: "codex", CWD: "/w"},
		{Socket: testSock, ServerPID: 9, SessionName: "b", PaneID: "%3", PanePID: 2, Agent: "codex", CWD: "/w"},
		{Socket: testSock, ServerPID: 9, SessionName: "c", PaneID: "%4", PanePID: 3, Agent: "codex", CWD: "/v"},
	}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := ing.ScanSite(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	// Two panes claiming one thread are both ambiguous; nothing is guessed.
	if runs, _ := l.OpenRuns(ctx); len(runs) != 0 {
		t.Fatalf("runs = %+v", runs)
	}
	for _, m := range ing.Mappings() {
		if m.Status != "ambiguous" {
			t.Fatalf("mapping = %+v", m)
		}
	}
	// One event per pane, not one per scan.
	if n := queryInt(t, l, `SELECT count(*) FROM events WHERE kind = ? AND text = 'ambiguous'`, EventTranscriptMapping); n != 3 {
		t.Fatalf("mapping events = %d", n)
	}
}

func TestIngestEndsUnmappedRunAfterCatchUp(t *testing.T) {
	const path = "/t.jsonl"
	runner := &fakeIngestRunner{
		maps:  map[string]mapResult{"%2": {Status: "exact", Agent: "claude", Path: path}},
		files: map[string]*fakeTranscript{path: {inode: 1, data: []byte("a\n")}},
	}
	ing, l, st, _ := ingestTestSetup(t, runner, 1024)
	ctx := context.Background()
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	// The agent exits; its last lines are still read, then the run ends.
	delete(runner.maps, "%2")
	runner.Append(path, "b\n")
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	if runs, _ := l.OpenRuns(ctx); len(runs) != 0 {
		t.Fatalf("open runs = %+v", runs)
	}
	if n := queryInt(t, l, `SELECT spool_size FROM runs`); n != 4 {
		t.Fatalf("spool_size = %d", n)
	}
}

// TestIngestScriptTail runs the real remote script locally (when python3 is
// available) against a fake home, checking the tail half of it.
func TestIngestScriptTail(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	home := t.TempDir()
	p := filepath.Join(home, "t.jsonl")
	if err := os.WriteFile(p, []byte("one\ntwo\nthr"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	inode := statInode(st)
	run := func(files map[string]ingestFile) fileChunk {
		t.Helper()
		cmd, err := ingestCommand(ingestRequest{Marker: "MK1", Cap: 5, Files: files})
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command("sh", "-c", cmd)
		c.Env = append(os.Environ(), "HOME="+home)
		out, err := c.Output()
		if err != nil {
			t.Fatalf("script: %v", err)
		}
		_, chunks, err := parseIngestOutput(out, "MK1")
		if err != nil || len(chunks) != 1 {
			t.Fatalf("chunks %+v err %v", chunks, err)
		}
		return chunks[0]
	}
	if c := run(map[string]ingestFile{p: {Offset: 4, Inode: inode}}); c.Start != 4 || string(c.Data) != "two\nt" || c.Size != 11 || c.Inode != inode {
		t.Fatalf("chunk = %+v %q", c, c.Data)
	}
	// Another inode, or an offset past the end, restarts at 0.
	if c := run(map[string]ingestFile{p: {Offset: 4, Inode: inode + 1}}); c.Start != 0 {
		t.Fatalf("rotated chunk = %+v", c)
	}
	if c := run(map[string]ingestFile{p: {Offset: 50, Inode: inode}}); c.Start != 0 {
		t.Fatalf("truncated chunk = %+v", c)
	}
	if c := run(map[string]ingestFile{filepath.Join(home, "missing"): {}}); c.Error == "" {
		t.Fatalf("missing file chunk = %+v", c)
	}
}

func statInode(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino)
	}
	return 0
}
