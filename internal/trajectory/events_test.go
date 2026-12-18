package trajectory

import (
	"context"
	"loom/internal/event"
	"loom/internal/fleet"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestEvents(t *testing.T) *EventLog {
	t.Helper()
	l, err := OpenEventLog(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestEventLogAppendQueryOrder(t *testing.T) {
	l := openTestEvents(t)
	ctx := context.Background()
	got, err := l.Append(ctx,
		event.Event{AgentID: "agent-10", SiteID: "s1", Kind: "git_push", Source: "ingest", Repo: "sdxl", Ref: "main", Commit: "abc123", Text: "pushed fix for VAE dtype"},
		event.Event{Kind: "ci", Source: "ingest", Repo: "sdxl", Text: "pipeline 42 started"},
		event.Event{AgentID: "agent-20", SiteID: "s2", Kind: event.EventActivity, Source: "activity", Text: "working"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Seq >= got[1].Seq || got[1].Seq >= got[2].Seq || got[0].ObservedTS.IsZero() {
		t.Fatalf("seq not increasing: %+v", got)
	}
	// Everything after agent-10's push, in head order.
	after, err := l.Query(ctx, EventQuery{AfterSeq: got[0].Seq})
	if err != nil || len(after) != 2 || after[0].Kind != "ci" || after[1].AgentID != "agent-20" {
		t.Fatalf("after push: %+v %v", after, err)
	}
	byRepo, _ := l.Query(ctx, EventQuery{Repo: "sdxl", Desc: true})
	if len(byRepo) != 2 || byRepo[0].Kind != "ci" || byRepo[1].Commit != "abc123" {
		t.Fatalf("by repo: %+v", byRepo)
	}
	fts, err := l.Query(ctx, EventQuery{Text: "vae"})
	if err != nil || len(fts) != 1 || fts[0].AgentID != "agent-10" {
		t.Fatalf("fts prefix: %+v %v", fts, err)
	}
	if odd, err := l.Query(ctx, EventQuery{Text: `"unbalanced AND (`}); err != nil || len(odd) != 0 {
		t.Fatalf("fts must not error on odd input: %+v %v", odd, err)
	}
	win, _ := l.Query(ctx, EventQuery{Since: got[0].TS.Add(-time.Second), Until: time.Now().Add(time.Second), Kinds: []string{event.EventActivity}})
	if len(win) != 1 {
		t.Fatalf("time window: %+v", win)
	}
}

func TestEventLogPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	l, err := OpenEventLog(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = l.Append(context.Background(), event.Event{Kind: event.EventSend, AgentID: "a", Text: "hello", Attrs: map[string]any{"client": "claude-code"}})
	_ = l.Close()
	l, err = OpenEventLog(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got, _ := l.Query(context.Background(), EventQuery{AgentIDs: []string{"a"}})
	if len(got) != 1 || got[0].Attrs["client"] != "claude-code" {
		t.Fatalf("reopen: %+v", got)
	}
}

func TestEventLogTruncatesLongText(t *testing.T) {
	l := openTestEvents(t)
	got, _ := l.Append(context.Background(), event.Event{Kind: event.EventReply, Text: strings.Repeat("é", maxEventTextLength)})
	if !got[0].Truncated || len(got[0].Text) > maxEventTextLength || !strings.HasSuffix(got[0].Text, "é") {
		t.Fatalf("truncation broke text: len=%d truncated=%v", len(got[0].Text), got[0].Truncated)
	}
}

func TestEventLogSQLIsReadOnly(t *testing.T) {
	l := openTestEvents(t)
	ctx := context.Background()
	_, _ = l.Append(ctx, event.Event{Kind: event.EventSend, AgentID: "a", Text: "x"}, event.Event{Kind: event.EventSend, AgentID: "b", Text: "y"})
	res, err := l.QuerySQL(ctx, "SELECT agent_id, count(*) AS n FROM events GROUP BY agent_id ORDER BY agent_id;", 10)
	if err != nil || len(res.Rows) != 2 || res.Columns[1] != "n" || res.Rows[0][0] != "a" {
		t.Fatalf("select: %+v %v", res, err)
	}
	for _, q := range []string{
		"DELETE FROM events",
		"WITH x AS (SELECT 1) DELETE FROM events",
		"SELECT 1; DELETE FROM events",
	} {
		if _, err := l.QuerySQL(ctx, q, 10); err == nil {
			t.Fatalf("write accepted: %s", q)
		}
	}
	if got, _ := l.Query(ctx, EventQuery{}); len(got) != 2 {
		t.Fatalf("rows changed: %d", len(got))
	}
}

func TestDiscoveryEvents(t *testing.T) {
	site := fleet.Site{ID: "bmc-40003"}
	sock := "/tmp/tmux-1000/default"
	claude := fleet.Pane{Socket: sock, SessionName: "0", PaneID: "%2", Agent: "claude", CWD: "/a", Title: "one"}
	shell := fleet.Pane{Socket: sock, SessionName: "0", PaneID: "%0"}

	first := fleet.DiscoveryEvents(site, "connecting", "healthy", "", nil, []fleet.Pane{shell, claude}, false, true)
	if len(first) != 2 || first[0].Kind != event.EventSiteStatus || first[1].Kind != event.EventSessionStart || first[1].Attrs["at_head_startup"] != true {
		t.Fatalf("first scan: %+v", first)
	}
	if first[1].AgentID != fleet.SessionNodeID("bmc-40003", sock, "0") {
		t.Fatalf("agent id: %+v", first[1])
	}

	moved := claude
	moved.CWD, moved.Title = "/b", "two"
	ev := fleet.DiscoveryEvents(site, "healthy", "healthy", "", []fleet.Pane{shell, claude}, []fleet.Pane{shell, moved}, true, true)
	if len(ev) != 2 || ev[0].Kind != event.EventCWD || ev[0].Text != "/b" || ev[0].Attrs["from"] != "/a" || ev[1].Kind != event.EventTitle {
		t.Fatalf("changes: %+v", ev)
	}
	if ev := fleet.DiscoveryEvents(site, "healthy", "healthy", "", []fleet.Pane{claude}, []fleet.Pane{claude}, true, true); len(ev) != 0 {
		t.Fatalf("no-op rescan emitted: %+v", ev)
	}

	codex := fleet.Pane{Socket: sock, SessionName: "new", PaneID: "%5", Agent: "codex"}
	ev = fleet.DiscoveryEvents(site, "healthy", "healthy", "", []fleet.Pane{claude}, []fleet.Pane{codex}, true, true)
	if len(ev) != 2 || ev[0].Kind != event.EventSessionStart || ev[0].Attrs["at_head_startup"] != nil || ev[1].Kind != event.EventSessionEnd {
		t.Fatalf("start/end: %+v", ev)
	}

	ev = fleet.DiscoveryEvents(site, "healthy", "error", "timeout", []fleet.Pane{claude}, nil, true, false)
	if len(ev) != 1 || ev[0].Text != "error: timeout" {
		t.Fatalf("site error: %+v", ev)
	}
}
