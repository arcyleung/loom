package trajectory

import (
	"context"
	"strings"
	"testing"
	"time"
)

func insertInboxTurn(t *testing.T, l *EventLog, runID, turnID, agentID, outcome string, ended time.Time) {
	t.Helper()
	ts := formatTS(ended.Add(-time.Minute))
	if _, err := l.w.Exec(`INSERT OR IGNORE INTO runs (run_id, agent_id, site_id, agent_kind, transcript_path, started, updated) VALUES (?, ?, 'site-a', 'claude', '/t.jsonl', ?, ?)`, runID, agentID, ts, ts); err != nil {
		t.Fatal(err)
	}
	var endedArg any
	if outcome != "running" {
		endedArg = formatTS(ended)
	}
	if _, err := l.w.Exec(`INSERT INTO turns (turn_id, run_id, started, ended, prompt, outcome, summary) VALUES (?, ?, ?, ?, ?, ?, 'All done: tests pass.')`,
		turnID, runID, ts, endedArg, "prompt of "+turnID, outcome); err != nil {
		t.Fatal(err)
	}
}

func inboxIDs(p InboxPage) []string {
	var out []string
	for _, it := range p.Items {
		out = append(out, it.TurnID)
	}
	return out
}

func TestInboxReadState(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	now := time.Now().UTC()
	// The watermark starts 24h back: older turns are read, newer unread.
	insertInboxTurn(t, l, "r1", "r1:t1", "agent-a", "done", now.Add(-48*time.Hour))
	insertInboxTurn(t, l, "r1", "r1:t2", "agent-a", "aborted", now.Add(-3*time.Hour))
	insertInboxTurn(t, l, "r1", "r1:t3", "agent-a", "done", now.Add(-time.Hour))
	insertInboxTurn(t, l, "r1", "r1:t4", "agent-a", "running", now)
	insertInboxTurn(t, l, "r2", "r2:t1", "", "done", now.Add(-time.Hour)) // no agent: not listed

	page, err := l.ListInbox(ctx, InboxQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := inboxIDs(page); len(got) != 3 || got[0] != "r1:t3" || got[1] != "r1:t2" || got[2] != "r1:t1" {
		t.Fatalf("all = %v", got)
	}
	if page.Unread != 2 || page.Items[0].Read || page.Items[1].Read || !page.Items[2].Read || page.Items[0].Kind != "turn_ended" || page.Items[0].Preview != "All done: tests pass." {
		t.Fatalf("read state = %+v", page)
	}
	unread, err := l.ListInbox(ctx, InboxQuery{UnreadOnly: true})
	if err != nil || len(unread.Items) != 2 {
		t.Fatalf("unread = %v %v", inboxIDs(unread), err)
	}

	// Per-turn marks override the watermark both ways; unknown ids are ignored.
	if n, err := l.MarkInbox(ctx, []string{"r1:t3", "missing"}, true); err != nil || n != 1 {
		t.Fatalf("mark read = %d %v", n, err)
	}
	if _, err := l.MarkInbox(ctx, []string{"r1:t1"}, false); err != nil {
		t.Fatal(err)
	}
	unread, _ = l.ListInbox(ctx, InboxQuery{UnreadOnly: true})
	if got := inboxIDs(unread); unread.Unread != 2 || len(got) != 2 || got[0] != "r1:t2" || got[1] != "r1:t1" {
		t.Fatalf("after marks = %v (%d)", got, unread.Unread)
	}

	// Mark all read clears the marks; a turn ending later is unread again.
	if err := l.MarkInboxAllRead(ctx, now); err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM inbox_marks`); n != 0 {
		t.Fatalf("marks left = %d", n)
	}
	insertInboxTurn(t, l, "r1", "r1:t5", "agent-a", "interrupted", now.Add(time.Second))
	unread, _ = l.ListInbox(ctx, InboxQuery{UnreadOnly: true})
	if got := inboxIDs(unread); len(got) != 1 || got[0] != "r1:t5" || unread.Unread != 1 {
		t.Fatalf("after read all = %v", got)
	}
	// The watermark never moves backwards.
	if err := l.MarkInboxAllRead(ctx, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if p, _ := l.ListInbox(ctx, InboxQuery{UnreadOnly: true}); p.Unread != 1 {
		t.Fatalf("watermark moved back: %d unread", p.Unread)
	}
}

func TestInboxPaging(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for i := range 5 {
		insertInboxTurn(t, l, "r1", "r1:t"+string(rune('a'+i)), "agent-a", "done", now.Add(-time.Duration(i)*time.Minute))
	}
	insertInboxTurn(t, l, "r9", "r9:t1", "agent-b", "done", now)
	p1, err := l.ListInbox(ctx, InboxQuery{AgentID: "agent-a", Limit: 2})
	if err != nil || len(p1.Items) != 2 || !p1.More || p1.Unread != 5 {
		t.Fatalf("page 1 = %v more=%v unread=%d %v", inboxIDs(p1), p1.More, p1.Unread, err)
	}
	p2, err := l.ListInbox(ctx, InboxQuery{AgentID: "agent-a", Limit: 2, Before: *p1.Items[1].Ended})
	if got := inboxIDs(p2); err != nil || len(got) != 2 || got[0] != "r1:tc" || got[1] != "r1:td" {
		t.Fatalf("page 2 = %v %v", got, err)
	}
	p3, _ := l.ListInbox(ctx, InboxQuery{AgentID: "agent-a", Limit: 2, Before: *p2.Items[1].Ended})
	if got := inboxIDs(p3); len(got) != 1 || p3.More {
		t.Fatalf("page 3 = %v more=%v", got, p3.More)
	}
}

func TestInboxSearch(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	now := time.Now().UTC()
	insertInboxTurn(t, l, "r1", "r1:t1", "agent-a", "done", now.Add(-3*time.Minute))
	insertInboxTurn(t, l, "r1", "r1:t2", "agent-a", "done", now.Add(-2*time.Minute))
	insertInboxTurn(t, l, "r1", "r1:t3", "agent-a", "done", now.Add(-time.Minute))
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := l.w.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE turns SET prompt = 'Fix the Login redirect', summary = 'Changed auth/login.go; the redirect loop is gone. 100% done' WHERE turn_id = 'r1:t1'`)
	exec(`UPDATE turns SET prompt = 'deploy the head', summary = 'Deployed. The login page still loads.', git_branch = 'feat/deploy-x' WHERE turn_id = 'r1:t2'`)
	exec(`UPDATE turns SET prompt = 'tidy', summary = 'ok' WHERE turn_id = 'r1:t3'`)
	exec(`INSERT INTO steps (step_id, turn_id, seq, ts, tool, target, ok) VALUES ('s3', 'r1:t3', 1, ?, 'Edit', 'x', 1)`, formatTS(now))
	exec(`INSERT INTO effects (step_id, seq, ts, kind, target) VALUES ('s3', 2, ?, 'file_edit', '/w/docs/LOGIN_FLOW.md')`, formatTS(now))

	ids := func(search string, unread bool) ([]string, InboxPage) {
		t.Helper()
		p, err := l.ListInbox(ctx, InboxQuery{Search: search, UnreadOnly: unread})
		if err != nil {
			t.Fatal(err)
		}
		return inboxIDs(p), p
	}
	if got, p := ids("login", false); strings.Join(got, ",") != "r1:t3,r1:t2,r1:t1" || p.Matches != 3 {
		t.Fatalf("login = %v (%d matches)", got, p.Matches)
	}
	if got, _ := ids(`"redirect loop"`, false); strings.Join(got, ",") != "r1:t1" {
		t.Fatalf("phrase = %v", got)
	}
	if got, _ := ids(`login deploy`, false); strings.Join(got, ",") != "r1:t2" {
		t.Fatalf("AND = %v", got)
	}
	if got, _ := ids(`"loop redirect"`, false); len(got) != 0 {
		t.Fatalf("reversed phrase matched %v", got)
	}
	if got, _ := ids("feat/deploy", false); strings.Join(got, ",") != "r1:t2" {
		t.Fatalf("branch = %v", got)
	}
	if got, _ := ids("100%", false); strings.Join(got, ",") != "r1:t1" {
		t.Fatalf("percent literal = %v", got)
	}
	if got, _ := ids("1_0", false); len(got) != 0 {
		t.Fatalf("underscore must be literal: %v", got)
	}
	_, p := ids(`"redirect loop"`, false)
	if sn := p.Items[0].Snippet; !strings.Contains(sn, "redirect loop is gone") {
		t.Fatalf("snippet = %q", sn)
	}
	// Search combines with the unread filter.
	if _, err := l.MarkInbox(ctx, []string{"r1:t2"}, true); err != nil {
		t.Fatal(err)
	}
	if got, p := ids("login", true); strings.Join(got, ",") != "r1:t3,r1:t1" || p.Matches != 2 || p.Unread != 2 {
		t.Fatalf("unread login = %v (%d matches, %d unread)", got, p.Matches, p.Unread)
	}
}

func TestParseInboxSearch(t *testing.T) {
	for q, want := range map[string]string{
		`Login  "Redirect   Loop" auth`: "login|redirect loop|auth",
		`"unbalanced phrase`:            "unbalanced|phrase",
		`a a "a"`:                       "a",
		`  `:                            "",
	} {
		if got := strings.Join(ParseInboxSearch(q), "|"); got != want {
			t.Errorf("ParseInboxSearch(%q) = %q, want %q", q, got, want)
		}
	}
}
