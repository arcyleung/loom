package trajectory

import (
	"context"
	"strings"
	"testing"
	"time"
)

type epFixture struct {
	t   *testing.T
	l   *EventLog
	seq int64
}

func (f *epFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.l.w.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// turn adds a finished turn of agent with the given effects ("kind target").
func (f *epFixture) turn(run, id, agent, cwd, branch, prompt, outcome, summary string, start time.Time, dur time.Duration, effects ...string) {
	f.t.Helper()
	ts := formatTS(start)
	f.exec(`INSERT OR IGNORE INTO runs (run_id, agent_id, site_id, agent_kind, transcript_path, started, updated) VALUES (?, ?, 'site-a', 'claude', '/t.jsonl', ?, ?)`, run, agent, ts, ts)
	var ended any
	if outcome != "running" {
		ended = formatTS(start.Add(dur))
	}
	f.seq += 10
	f.exec(`INSERT INTO turns (turn_id, run_id, seq_start, seq_end, started, ended, prompt, outcome, summary, cwd, git_branch) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		id, run, f.seq, f.seq+9, ts, ended, prompt, outcome, summary, cwd, branch)
	step := id + ":s1"
	f.exec(`INSERT INTO steps (step_id, turn_id, seq, ts, tool, target, ok) VALUES (?, ?, ?, ?, 'Bash', 'x', 1)`, step, id, f.seq+1, ts)
	for i, e := range effects {
		kind, target, _ := strings.Cut(e, " ")
		f.exec(`INSERT INTO effects (step_id, seq, ts, kind, target) VALUES (?, ?, ?, ?, ?)`, step, f.seq+2+int64(i), formatTS(start.Add(dur/2)), kind, target)
	}
}

func (f *epFixture) fail(turnID, text, reason string) {
	f.t.Helper()
	now := formatTS(time.Now())
	id := "c-" + turnID + text
	f.exec(`INSERT INTO contracts (contract_id, scope, scope_ref, turn_id, kind, clause, text, author, status, created, updated) VALUES (?, 'turn', ?, ?, 'post', '{"command_succeeds":"pytest"}', ?, 'stenographer:m:v', 'inferred', ?, ?)`, id, turnID, turnID, text, now, now)
	f.exec(`INSERT INTO checks (contract_id, agent_id, site_id, turn_id, result, reason, checked_at) VALUES (?, 'x', 'site-a', ?, 'fail', ?, ?)`, id, turnID, reason, now)
}

func TestEpisodesSegmentAndSummarize(t *testing.T) {
	l := openTestLog(t)
	f := &epFixture{t: t, l: l}
	ctx := context.Background()
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Second)
	// Agent A: two turns of one episode (edit, commit, push with a failing
	// check), then a push closes it; the next turn starts a new episode.
	f.turn("ra", "ra:t1", "agent-a", "/w/app", "main", "move session auth to JWT\nmore detail", "done", "Edited auth.", base, 10*time.Minute,
		"file_edit /w/app/auth/jwt.go", "file_write /w/app/auth/jwt_test.go")
	f.turn("ra", "ra:t2", "agent-a", "/w/app", "main", "no, keep the cookie fallback", "done", "First part.\n\nTests fail on TestRefresh; want me to revert?", base.Add(15*time.Minute), 10*time.Minute,
		"git_commit abc1234", "git_push origin main", "exec rm -rf /tmp/scratch", "exec git push --force origin main")
	f.fail("ra:t2", "tests pass", "pytest exited 1")
	f.fail("ra:t2", "lint passes", "ruff exited 1")
	f.turn("ra", "ra:t3", "agent-a", "/w/app", "main", "<task-notification>\n<summary>Agent \"lint\" finished</summary>", "done", "ok", base.Add(30*time.Minute), time.Minute)
	f.turn("ra", "ra:t4", "agent-a", "/w/app", "main", "write the docs", "done", "done", base.Add(32*time.Minute), time.Minute, "file_write /w/app/docs/auth.md")
	// Idle gap, then a branch switch: two more episodes.
	f.turn("ra", "ra:t5", "agent-a", "/w/app", "main", "why is CI red?", "aborted", "", base.Add(3*time.Hour), time.Minute)
	f.turn("ra", "ra:t6", "agent-a", "/w/app", "feat-x", "start feature x", "running", "", base.Add(3*time.Hour+5*time.Minute), 0)
	// Agent B edits the same file as agent A.
	f.turn("rb", "rb:t1", "agent-b", "/w/app", "main", "fix jwt expiry", "done", "Fixed.", base.Add(20*time.Minute), 5*time.Minute, "file_edit auth/jwt.go")

	page, err := l.ListEpisodes(ctx, EpisodeQuery{Since: base.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	byFirst := map[string]Episode{}
	for _, e := range page.Episodes {
		byFirst[e.TurnIDs[0]] = e
	}
	if len(page.Episodes) != 5 {
		for _, e := range page.Episodes {
			t.Logf("%v %s %s", e.TurnIDs, e.Break, e.Status)
		}
		t.Fatalf("episodes = %d, want 5", len(page.Episodes))
	}
	a1 := byFirst["ra:t1"]
	if strings.Join(a1.TurnIDs, ",") != "ra:t1,ra:t2" || a1.Status != EpisodeFailing || a1.Break != "start" {
		t.Fatalf("a1 = %+v", a1)
	}
	if a1.Headline != "Edited 2 files in auth, committed, pushed; 2 of 2 checks fail" {
		t.Fatalf("headline = %q", a1.Headline)
	}
	if a1.Goal != "move session auth to JWT" || a1.LeftOff != "Tests fail on TestRefresh; want me to revert?" || a1.LeftOffTurn != "ra:t2" {
		t.Fatalf("goal/left off = %q / %q", a1.Goal, a1.LeftOff)
	}
	if a1.FirstFail == nil || a1.FirstFail.Text != "tests pass" || a1.FirstFail.More != 1 {
		t.Fatalf("first fail = %+v", a1.FirstFail)
	}
	kinds := []string{}
	for _, m := range a1.Moments {
		kinds = append(kinds, m.Kind)
	}
	got := strings.Join(kinds, ",")
	for _, want := range []string{"push", "commit", "check_failed", "user_veto", "destructive"} {
		if !strings.Contains(got, want) {
			t.Errorf("moments %s lack %s", got, want)
		}
	}
	if len(a1.Why) < 2 || !strings.Contains(a1.Why[0], "git push --force") || !strings.Contains(a1.Why[1], "pushed while 2 checks failed") {
		t.Fatalf("why = %q", a1.Why)
	}
	if len(a1.Overlaps) != 1 || a1.Overlaps[0].AgentID != "agent-b" || a1.Overlaps[0].File != "/w/app/auth/jwt.go" {
		t.Fatalf("overlaps = %+v", a1.Overlaps)
	}
	if b := byFirst["rb:t1"]; b.Why == nil || len(b.Why) != 0 {
		t.Fatalf("why must be an empty list, not null: %#v", b.Why)
	}
	a2 := byFirst["ra:t3"]
	if a2.Break != "after a push" || a2.Goal != "write the docs" || a2.Status != EpisodeDone || a2.Headline != "Edited auth.md" || a2.Uncommitted != 1 {
		t.Fatalf("a2 = %+v", a2)
	}
	a3 := byFirst["ra:t5"]
	if !strings.HasPrefix(a3.Break, "idle ") || a3.Status != EpisodeAborted || !strings.Contains(a3.Headline, "aborted") {
		t.Fatalf("a3 = %+v", a3)
	}
	a4 := byFirst["ra:t6"]
	if a4.Break != "switched to branch feat-x" || a4.Status != EpisodeRunning || a4.Ended != nil || !strings.HasPrefix(a4.LeftOff, "working on: start feature x") {
		t.Fatalf("a4 = %+v", a4)
	}
	if b := byFirst["rb:t1"]; len(b.Overlaps) != 1 || b.Overlaps[0].AgentID != "agent-a" {
		t.Fatalf("b overlaps = %+v", b.Overlaps)
	}
	// New turns count against last_seen, which moves forward when set.
	if a1.NewTurns != 2 {
		t.Fatalf("new turns = %d", a1.NewTurns)
	}
	if err := l.SetStoryLastSeen(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	page, _ = l.ListEpisodes(ctx, EpisodeQuery{Since: base.Add(-time.Hour)})
	for _, e := range page.Episodes {
		if e.NewTurns != 0 {
			t.Fatalf("after seen: %s has %d new", e.ID, e.NewTurns)
		}
	}
}

func TestIsDestructiveAndTaskTitle(t *testing.T) {
	for cmd, want := range map[string]string{
		"docker run --rm --entrypoint sh img -c '/opt/x'": "",
		"echo --rm /srv":                              "",
		"sudo rm -rf /var/lib/app":                    "rm -rf /var/lib/app",
		"cd /w/repo && rm -rf /w/repo/build && make":  "rm -rf /w/repo/build",
		"git fetch; git reset --hard origin/main; ls": "git reset --hard origin/main",
	} {
		if got, _ := destructiveFragment(cmd); got != want {
			t.Errorf("destructiveFragment(%q) = %q, want %q", cmd, got, want)
		}
	}
	for cmd, want := range map[string]bool{
		"rm -rf /tmp/scratch":            false,
		"rm -rf build dist":              false,
		"rm -rf /srv/data":               true,
		"rm -fr ~":                       true,
		"rm -rf .":                       true,
		"rm -f /etc/passwd":              false,
		"docker rm -f web":               false,
		"git push --force origin main":   true,
		"git push origin main":           false,
		"git reset --hard HEAD~1":        true,
		"psql -c 'DROP TABLE users'":     true,
		"cd /w && rm -r -f /w/app/cache": true,
	} {
		if got := isDestructive(cmd); got != want {
			t.Errorf("isDestructive(%q) = %v, want %v", cmd, got, want)
		}
	}
	if got := turnTitle("<task-notification>\n<task-id>a1</task-id>\n<summary>Agent \"Review\n patches\" finished</summary>", ""); got != `background task: Agent "Review patches" finished` {
		t.Fatalf("task title = %q", got)
	}
	if got := turnTitle("<task-notification>\n<status>completed</status>", ""); got != "background task finished" {
		t.Fatalf("bare task title = %q", got)
	}
}

func TestEpisodePatterns(t *testing.T) {
	l := openTestLog(t)
	f := &epFixture{t: t, l: l}
	ctx := context.Background()
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	f.turn("r", "r:t1", "agent-a", "/w", "main", "fix the flaky test", "done", "Done.", base, 50*time.Minute,
		"exec go test ./...", "exec go test ./...", "exec go test ./...", "exec go test ./...")
	// Mark the first three test runs failed, the last one passing.
	f.exec(`UPDATE effects SET detail = '{"exit_code":1}' WHERE target = 'go test ./...' AND seq IN (SELECT seq FROM effects WHERE target = 'go test ./...' ORDER BY seq LIMIT 3)`)
	f.exec(`UPDATE effects SET detail = '{"exit_code":0}' WHERE target = 'go test ./...' AND detail IS NULL`)
	f.turn("r", "r:t2", "agent-a", "/w", "main", "commit it", "done", "Committed the fix.\n\nShould I also push it to origin, or wait for review?", base.Add(55*time.Minute), time.Minute,
		"exec git commit -am \"Fix flaky clock test\"", "git_commit 1a2b3c4")
	page, err := l.ListEpisodes(ctx, EpisodeQuery{Since: base.Add(-time.Hour)})
	if err != nil || len(page.Episodes) != 1 {
		t.Fatalf("episodes = %d %v", len(page.Episodes), err)
	}
	e := page.Episodes[0]
	if e.Status != EpisodeNeedsYou || e.Question != "Should I also push it to origin, or wait for review?" {
		t.Fatalf("status/question = %s %q", e.Status, e.Question)
	}
	texts := []string{}
	for _, m := range e.Moments {
		texts = append(texts, m.Kind+"="+m.Text)
	}
	got := strings.Join(texts, " | ")
	for _, want := range []string{"tests_failed=tests failed: go test ./...", "tests_recovered=", "long_turn=long turn: 50m", "commit=committed 1a2b3c4: Fix flaky clock test"} {
		if !strings.Contains(got, want) {
			t.Errorf("moments %q lack %q", got, want)
		}
	}
	if len(e.Why) == 0 || !strings.Contains(strings.Join(e.Why, "|"), "the same command failed 3 times: go test ./...") {
		t.Fatalf("why = %q", e.Why)
	}
	if e.Importance <= 0 {
		t.Fatalf("importance = %d", e.Importance)
	}
}

func TestCommitSubjectAndQuestion(t *testing.T) {
	for cmd, want := range map[string]string{
		`git commit -m "Add inbox"`:                                        "Add inbox",
		`git commit -am 'fix: typo'`:                                       "fix: typo",
		`git -C /w commit -q -m "a \"b\" c"`:                               `a "b" c`,
		"git commit -q -F - <<'EOF'\nSubject here\nEOF":                    "",
		"git commit -m \"$(cat <<'EOF'\nHeredoc subject\n\nbody\nEOF\n)\"": "Heredoc subject",
		`git status`: "",
	} {
		if got := commitSubject(cmd); got != want {
			t.Errorf("commitSubject(%q) = %q, want %q", cmd, got, want)
		}
	}
	for msg, want := range map[string]string{
		"Done. All tests pass.":                        "",
		"Fixed it.\n\nWant me to push? I can also tag": "Want me to push?",
		"Is this ok?\n\nI pushed it.":                  "",
		"Two options:\n\n- **A** or **B**?":            "**A** or **B**?",
	} {
		if got := endingQuestion(msg); got != want {
			t.Errorf("endingQuestion(%q) = %q, want %q", msg, got, want)
		}
	}
}
