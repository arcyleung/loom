package trajectory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"loom/internal/redact"
	"strings"
	"time"
)

// The inbox lists finished turns (done, aborted or interrupted) newest first,
// each one a notification with a read state, like a mail inbox.
//
// Read state is a watermark plus per-turn marks. A turn is read when it has
// a mark saying so, or, without a mark, when it ended at or before the
// watermark. "Mark all read" moves the watermark to now and drops the marks,
// so the table stays small. A new database starts with the watermark 24h in
// the past, so the inbox opens with the last day unread instead of the whole
// history.

const inboxSchema = `
CREATE TABLE IF NOT EXISTS inbox_marks (
  turn_id TEXT PRIMARY KEY,
  state   TEXT NOT NULL CHECK (state IN ('read', 'unread')),
  at      TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS inbox_meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`

const (
	inboxInitialWindow = 24 * time.Hour
	inboxDefaultLimit  = 50
	inboxMaxLimit      = 200
	inboxPreviewClip   = 280
)

// InboxItem is one notification: a finished turn with its read state and a
// preview of the agent's final message.
type InboxItem struct {
	TurnSummary
	Kind    string `json:"kind"` // turn_ended
	Read    bool   `json:"read"`
	Preview string `json:"preview,omitempty"`
}

// InboxQuery filters ListInbox.
type InboxQuery struct {
	UnreadOnly bool
	AgentID    string
	Before     time.Time // on ended, for paging
	Limit      int       // default 50, max 200
}

// InboxPage is one page of the inbox.
type InboxPage struct {
	Items      []InboxItem `json:"items"`
	Unread     int         `json:"unread"`
	ReadBefore time.Time   `json:"read_before"`
	More       bool        `json:"more"`
}

// initInbox creates the inbox tables and seeds the watermark once.
func initInbox(db *sql.DB, now time.Time) error {
	if _, err := db.Exec(inboxSchema); err != nil {
		return err
	}
	_, err := db.Exec(`INSERT OR IGNORE INTO inbox_meta (key, value) VALUES ('read_before', ?)`, formatTS(now.Add(-inboxInitialWindow)))
	return err
}

func (l *EventLog) inboxWatermark(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM inbox_meta WHERE key = 'read_before'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return formatTS(time.Time{}), nil
	}
	return v, err
}

// inboxFinished selects finished turns of named agents (turns whose run has
// no agent are not shown anywhere else either).
const inboxFinished = `t.ended IS NOT NULL AND t.outcome <> 'running' AND r.agent_id <> ''`

// inboxUnread is true for unread turns; its one parameter is the watermark.
const inboxUnread = `(CASE WHEN m.state IS NOT NULL THEN m.state = 'unread' ELSE t.ended > ? END)`

// ListInbox returns finished turns newest first with read state and the
// total unread count.
func (l *EventLog) ListInbox(ctx context.Context, q InboxQuery) (InboxPage, error) {
	page := InboxPage{Items: []InboxItem{}}
	wm, err := l.inboxWatermark(ctx, l.r)
	if err != nil {
		return page, err
	}
	page.ReadBefore, _ = time.Parse(tsLayout, wm)
	from := ` FROM turns t JOIN runs r USING (run_id) LEFT JOIN inbox_marks m ON m.turn_id = t.turn_id WHERE ` + inboxFinished
	countQ, countArgs := `SELECT count(*)`+from+` AND `+inboxUnread, []any{wm}
	if q.AgentID != "" {
		countQ, countArgs = countQ+` AND r.agent_id = ?`, append(countArgs, q.AgentID)
	}
	if err := l.r.QueryRowContext(ctx, countQ, countArgs...).Scan(&page.Unread); err != nil {
		return page, err
	}
	where, args := "", []any{wm}
	if q.UnreadOnly {
		where, args = where+` AND `+inboxUnread, append(args, wm)
	}
	if q.AgentID != "" {
		where, args = where+` AND r.agent_id = ?`, append(args, q.AgentID)
	}
	if !q.Before.IsZero() {
		where, args = where+` AND t.ended < ?`, append(args, formatTS(q.Before))
	}
	limit := q.Limit
	if limit <= 0 {
		limit = inboxDefaultLimit
	}
	limit = min(limit, inboxMaxLimit)
	rows, err := l.r.QueryContext(ctx, `SELECT `+turnSummaryCols+`, `+inboxUnread+`, t.summary`+from+where+
		fmt.Sprintf(` ORDER BY t.ended DESC, t.turn_id DESC LIMIT %d`, limit+1), args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var it InboxItem
		var unread bool
		var summary string
		ts, err := scanTurnSummary(extraScanner{rows, []any{&unread, &summary}}, 300)
		if err != nil {
			return page, err
		}
		it.TurnSummary, it.Kind, it.Read = ts, "turn_ended", !unread
		it.Preview = redact.ClipHead(strings.TrimSpace(summary), inboxPreviewClip)
		page.Items = append(page.Items, it)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items, page.More = page.Items[:limit], true
	}
	return page, nil
}

// MarkInbox sets the read state of the given turns. Unknown turn ids are
// ignored.
func (l *EventLog) MarkInbox(ctx context.Context, turnIDs []string, read bool) (int, error) {
	state := "unread"
	if read {
		state = "read"
	}
	now := formatTS(time.Now())
	n := 0
	err := l.tx(ctx, func(tx *sql.Tx) error {
		for _, id := range turnIDs {
			res, err := tx.ExecContext(ctx, `INSERT INTO inbox_marks (turn_id, state, at) SELECT turn_id, ?, ? FROM turns WHERE turn_id = ?
				ON CONFLICT (turn_id) DO UPDATE SET state = excluded.state, at = excluded.at`, state, now, id)
			if err != nil {
				return err
			}
			k, _ := res.RowsAffected()
			n += int(k)
		}
		return nil
	})
	return n, err
}

// MarkInboxAllRead marks every turn that has ended so far read.
func (l *EventLog) MarkInboxAllRead(ctx context.Context, now time.Time) error {
	return l.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_meta (key, value) VALUES ('read_before', ?)
			ON CONFLICT (key) DO UPDATE SET value = max(value, excluded.value)`, formatTS(now)); err != nil {
			return err
		}
		// Marks on turns that ended later than now (none, unless clocks
		// disagree) still matter; everything else is covered by the watermark.
		_, err := tx.ExecContext(ctx, `DELETE FROM inbox_marks WHERE turn_id IN (SELECT turn_id FROM turns WHERE ended IS NOT NULL AND ended <= ?)`, formatTS(now))
		return err
	})
}

// extraScanner scans a turn summary row that has extra trailing columns.
type extraScanner struct {
	r     rowScanner
	extra []any
}

func (e extraScanner) Scan(dest ...any) error { return e.r.Scan(append(dest, e.extra...)...) }

// tx runs fn in one write transaction.
func (l *EventLog) tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := l.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
