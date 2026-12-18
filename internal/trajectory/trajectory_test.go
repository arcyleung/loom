package trajectory

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/redact"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/*.golden.json")

// trajectoryDump renders everything the parser stored for a run, with the
// random run id replaced, for comparison with a golden file.
func trajectoryDump(t *testing.T, l *EventLog, runID string) []byte {
	t.Helper()
	rows := func(q string) []map[string]any {
		r, err := l.r.Query(q, runID)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		cols, _ := r.Columns()
		var out []map[string]any
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			m := map[string]any{}
			for i, c := range cols {
				v := vals[i]
				if b, ok := v.([]byte); ok {
					v = string(b)
				}
				if s, ok := v.(string); ok {
					v = strings.ReplaceAll(s, runID, "RUN")
				}
				m[c] = v
			}
			out = append(out, m)
		}
		return out
	}
	dump := map[string]any{
		"run": rows(`SELECT title, agent_kind, session_id, mapping, spool_parsed_to = spool_size AS parsed_all FROM runs WHERE run_id = ?`),
		"turns": rows(`SELECT turn_id, seq_start IS NOT NULL AS has_seq_start, seq_end IS NOT NULL AS has_seq_end, started, ended, prompt, prompt_source, outcome, summary, cwd, git_branch, permission_mode, transcribed_at, steno_job_id
			FROM turns WHERE run_id = ? ORDER BY seq_start`),
		"steps": rows(`SELECT s.step_id, s.turn_id, s.ts, s.tool, s.target, s.input_clip, s.ok, s.exit_code, s.duration_ms, s.error_clip
			FROM steps s JOIN turns t USING (turn_id) WHERE t.run_id = ? ORDER BY s.seq`),
		"effects": rows(`SELECT e.step_id, e.ts, e.kind, e.target, e.basename, e.detail FROM effects e
			JOIN steps s USING (step_id) JOIN turns t USING (turn_id) WHERE t.run_id = ? ORDER BY e.seq`),
		"events": rows(`SELECT kind, text, commit_sha, json_extract(attrs, '$.turn_id') AS turn_id FROM events
			WHERE json_extract(attrs, '$.run_id') = ? ORDER BY seq`),
	}
	b, err := json.MarshalIndent(dump, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *updateGolden {
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test -update to create it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from golden output:\n%s", name, got)
	}
}

// ingestFixture feeds a fixture transcript (whose last line is partial)
// through the ingestor with the given read cap, so the parser runs over
// many scans with its state carried in runs.parse_state.
func ingestFixture(t *testing.T, fixture, agent string, maxBytes int64, beforeScan func(*EventLog, string)) (*EventLog, *fakeIngestRunner, *Ingestor, fleet.SiteState, string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", fixture))
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.TrimRight(data, "\n") // the last line stays partial
	const path = "/home/u/transcript.jsonl"
	runner := &fakeIngestRunner{
		maps:  map[string]mapResult{"%2": {Status: "exact", Agent: agent, Path: path, SessionID: "sess-1"}},
		files: map[string]*fakeTranscript{path: {inode: 5, data: data}},
	}
	ing, l, st, _ := ingestTestSetup(t, runner, maxBytes)
	st.Discovery.Panes[0].Agent = agent
	if beforeScan != nil {
		beforeScan(l, fleet.SessionNodeID("bmc-40003", testSock, "0"))
	}
	ctx := context.Background()
	for i := 0; i < 200; i++ {
		if err := ing.ScanSite(ctx, st); err != nil {
			t.Fatal(err)
		}
		runs, _ := l.OpenRuns(ctx)
		if len(runs) == 1 && runs[0].Offset == int64(bytes.LastIndexByte(data, '\n')+1) {
			return l, runner, ing, st, runs[0].RunID
		}
	}
	t.Fatal("transcript was not consumed")
	return nil, nil, nil, st, ""
}

func TestParseClaudeGolden(t *testing.T) {
	// A prompt Loom itself sent over MCP is attributed to "mcp".
	sent := func(l *EventLog, agentID string) {
		if _, err := l.Append(context.Background(), event.Event{AgentID: agentID, Kind: event.EventSend, Text: "fetch the release notes"}); err != nil {
			t.Fatal(err)
		}
	}
	var golden []byte
	for _, maxBytes := range []int64{1 << 20, 700, 2500} {
		l, runner, ing, st, runID := ingestFixture(t, "claude_session.jsonl", "claude", maxBytes, sent)
		got := trajectoryDump(t, l, runID)
		if golden == nil {
			golden = got
			checkGolden(t, "claude_session.golden.json", got)
		} else if !bytes.Equal(got, golden) {
			t.Fatalf("cap %d gives different output:\n%s", maxBytes, got)
		}
		// Nothing secret or file content reached SQLite.
		assertNotInDB(t, l, "sk-testabcdefghij", "abcdefghijklmnopqrstuvwxyz", "SECRET_FILE_CONTENT", "return {'ok': True}", "rm -rf /", "echo sidechain")
		// Completing the partial last line starts the next turn.
		runner.Append("/home/u/transcript.jsonl", `iting"},"uuid":"u-301","timestamp":"2026-12-01T10:04:00.000Z","promptId":"p-004","sessionId":"s"}`+"\n")
		if err := ing.ScanSite(context.Background(), st); err != nil {
			t.Fatal(err)
		}
		if n := queryInt(t, l, `SELECT count(*) FROM turns WHERE prompt = 'this prompt is still being writing' AND outcome = 'running'`); n != 1 {
			t.Fatalf("completed partial line not parsed (cap %d)", maxBytes)
		}
	}
}

func TestParseCodexGolden(t *testing.T) {
	var golden []byte
	for _, maxBytes := range []int64{1 << 20, 600} {
		l, _, _, _, runID := ingestFixture(t, "codex_rollout.jsonl", "codex", maxBytes, nil)
		got := trajectoryDump(t, l, runID)
		if golden == nil {
			golden = got
			checkGolden(t, "codex_rollout.golden.json", got)
		} else if !bytes.Equal(got, golden) {
			t.Fatalf("cap %d gives different output:\n%s", maxBytes, got)
		}
		assertNotInDB(t, l, "ghp_abcdefghij", "b3BlbnNzaC1rZXktdjEAAAAA", "from .config import load_config as load")
	}
}

// assertNotInDB fails if any needle appears in any text column of the
// trajectory tables or the event log.
func assertNotInDB(t *testing.T, l *EventLog, needles ...string) {
	t.Helper()
	queries := []string{
		`SELECT coalesce(title,'') || ' ' || coalesce(parse_state,'') FROM runs`,
		`SELECT prompt || ' ' || summary FROM turns`,
		`SELECT target || ' ' || input_clip || ' ' || error_clip FROM steps`,
		`SELECT target || ' ' || coalesce(detail,'') FROM effects`,
		`SELECT text || ' ' || coalesce(attrs,'') FROM events`,
	}
	for _, q := range queries {
		rows, err := l.r.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s sql.NullString
			_ = rows.Scan(&s)
			for _, n := range needles {
				if strings.Contains(s.String, n) {
					rows.Close()
					t.Fatalf("%q stored in SQLite (%s): %.200s", n, q, s.String)
				}
			}
		}
		rows.Close()
	}
}

func TestEffectsClassifier(t *testing.T) {
	zero, one := 0, 1
	cases := []struct {
		cmd    string
		exit   *int
		output string
		want   string
	}{
		{"ls -la", &zero, "", "exec"},
		{"git commit -m 'x'", &zero, "[main (root-commit) abc1234] x", "exec git_commit:abc1234"},
		{"cd repo && git -c user.name=a commit -qm x", &zero, "", "exec git_commit:"},
		{"git -C /r commit -m x", &zero, "[dev 0123abcd] x", "exec git_commit:0123abcd"},
		{"git commit -m x", &one, "nothing to commit", "exec"},
		{"git push -u origin main", &zero, "", "exec git_push:-u origin main"},
		{"echo 'git commit is a command'", &zero, "", "exec"},
		{"git log --grep commit", &zero, "", "exec"},
	}
	for _, c := range cases {
		var got []string
		for _, e := range execEffects(c.cmd, c.exit, true, c.output) {
			s := e.Kind
			if e.Kind != EffectExec {
				s += ":" + e.Target
			}
			got = append(got, s)
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%q: got %q, want %q", c.cmd, strings.Join(got, " "), c.want)
		}
	}
	paths := patchPaths("*** Begin Patch\n*** Update File: a/b.go\n*** Move to: a/c.go\n*** Delete File: d.txt\n*** Add File: a/b.go\n*** End Patch")
	if strings.Join(paths, ",") != "a/b.go,a/c.go,d.txt" {
		t.Fatalf("patch paths = %v", paths)
	}
	// Patch text embedded in a JSON or JS string.
	if p := patchPaths(`{"input":"*** Begin Patch\n*** Add File: x.py\n+print(1)\n*** End Patch"}`); len(p) != 1 || p[0] != "x.py" {
		t.Fatalf("embedded patch paths = %v", p)
	}
}

func TestRedactSecrets(t *testing.T) {
	cases := map[string]string{
		"export OPENAI_API_KEY=sk-abc123abc123abc123abc123":                          "export OPENAI_API_KEY=[REDACTED]",
		"GITHUB_TOKEN=ghp_0123456789abcdefghijklmnopqrstuvwxyz make":                 "GITHUB_TOKEN=[REDACTED] make",
		"curl -H 'Authorization: Bearer eyJhbGciOi.xyz' http://x":                    "curl -H 'Authorization: [REDACTED]' http://x",
		`{"api_key": "abcd1234", "model": "m"}`:                                      `{"api_key": [REDACTED], "model": "m"}`,
		"mysql --password=hunter2 -u root":                                           "mysql --password=[REDACTED] -u root",
		"git clone https://user:s3cret@github.com/o/r":                               "git clone https://user:[REDACTED]@github.com/o/r",
		"key AKIAABCDEFGHIJKLMNOP here":                                              "key [REDACTED] here",
		"a\n-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----\nb": "a\n[REDACTED PRIVATE KEY]\nb",
		"token: $GITHUB_TOKEN":                                                       "token: $GITHUB_TOKEN",
		"max_tokens: 1000 and monkey=banana":                                         "max_tokens: 1000 and monkey=banana",
		"hf_abcdefghijklmnopqrstuvwxyzABCDEF in logs":                                "[REDACTED] in logs",
	}
	for in, want := range cases {
		if got := redact.RedactSecrets(in); got != want {
			t.Errorf("redactSecrets(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClipHeadTail(t *testing.T) {
	s := strings.Repeat("a", 3000) + "END"
	got := redact.ClipHeadTail(s, 1024)
	if len(got) > 1024 || !strings.HasPrefix(got, "aaa") || !strings.HasSuffix(got, "END") || !strings.Contains(got, "bytes clipped") {
		t.Fatalf("clip = %d bytes %q…", len(got), got[:40])
	}
	if redact.ClipHeadTail("short", 1024) != "short" {
		t.Fatal("short strings must be unchanged")
	}
	u := strings.Repeat("é", 2000)
	if got := redact.ClipHeadTail(u, 1001); !utf8.ValidString(got) || len(got) > 1001 {
		t.Fatal("clip must cut at rune boundaries")
	}
}
