package loom

import (
	"context"
	"database/sql"
	"time"
)

// Agent trajectories live in the same SQLite file as the event log. A run is
// one transcript file of one agent; see docs/stenographer-spec.md.
const trajectorySchema = `
CREATE TABLE IF NOT EXISTS runs (
  run_id               TEXT PRIMARY KEY,
  agent_id             TEXT NOT NULL DEFAULT '',
  pane_key             TEXT NOT NULL DEFAULT '',
  site_id              TEXT NOT NULL,
  agent_kind           TEXT NOT NULL,
  session_id           TEXT NOT NULL DEFAULT '',
  transcript_path      TEXT NOT NULL,
  inode                INTEGER NOT NULL DEFAULT 0,
  "offset"             INTEGER NOT NULL DEFAULT 0,
  skip_partial         INTEGER NOT NULL DEFAULT 0,
  spool_size           INTEGER NOT NULL DEFAULT 0,
  spool_parsed_to      INTEGER NOT NULL DEFAULT 0,
  spool_transcribed_to INTEGER NOT NULL DEFAULT 0,
  mapping              TEXT NOT NULL DEFAULT 'exact',
  title                TEXT NOT NULL DEFAULT '',
  parse_state          TEXT,
  started              TEXT NOT NULL,
  ended                TEXT,
  updated              TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS runs_agent ON runs(agent_id, started);
CREATE INDEX IF NOT EXISTS runs_site_path ON runs(site_id, transcript_path);
`

// Run is one transcript being (or having been) ingested.
type Run struct {
	RunID       string
	AgentID     string
	PaneKey     string
	SiteID      string
	AgentKind   string
	SessionID   string
	Path        string
	Inode       uint64
	Offset      int64
	SkipPartial bool
	SpoolSize   int64
	ParsedTo    int64
	Mapping     string
	Title       string
	ParseState  string
	Started     time.Time
	Ended       time.Time
}

const runColumns = `run_id, agent_id, pane_key, site_id, agent_kind, session_id, transcript_path, inode, "offset", skip_partial, spool_size, spool_parsed_to, mapping, title, coalesce(parse_state, ''), started, coalesce(ended, '')`

// OpenRuns returns the runs that have not ended, for resuming after a restart.
func (l *EventLog) OpenRuns(ctx context.Context) ([]Run, error) {
	rows, err := l.w.QueryContext(ctx, `SELECT `+runColumns+` FROM runs WHERE ended IS NULL ORDER BY started`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var inode int64
		var started, ended string
		if err := rows.Scan(&r.RunID, &r.AgentID, &r.PaneKey, &r.SiteID, &r.AgentKind, &r.SessionID, &r.Path, &inode, &r.Offset, &r.SkipPartial, &r.SpoolSize, &r.ParsedTo, &r.Mapping, &r.Title, &r.ParseState, &started, &ended); err != nil {
			return nil, err
		}
		r.Inode = uint64(inode)
		r.Started, _ = time.Parse(tsLayout, started)
		if ended != "" {
			r.Ended, _ = time.Parse(tsLayout, ended)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func insertRunTx(ctx context.Context, tx *sql.Tx, r Run) error {
	now := formatTS(time.Now())
	_, err := tx.ExecContext(ctx, `INSERT INTO runs (run_id, agent_id, pane_key, site_id, agent_kind, session_id, transcript_path, inode, "offset", skip_partial, spool_size, spool_parsed_to, mapping, title, parse_state, started, updated) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.RunID, r.AgentID, r.PaneKey, r.SiteID, r.AgentKind, r.SessionID, r.Path, int64(r.Inode), r.Offset, r.SkipPartial, r.SpoolSize, r.ParsedTo, r.Mapping, r.Title, nullString(r.ParseState), formatTS(r.Started), now)
	return err
}

// saveRunTx stores a run's identity and progress.
func saveRunTx(ctx context.Context, tx *sql.Tx, r Run) error {
	var ended any
	if !r.Ended.IsZero() {
		ended = formatTS(r.Ended)
	}
	_, err := tx.ExecContext(ctx, `UPDATE runs SET agent_id=?, pane_key=?, session_id=?, inode=?, "offset"=?, skip_partial=?, spool_size=?, spool_parsed_to=?, mapping=?, title=?, parse_state=?, ended=?, updated=? WHERE run_id=?`,
		r.AgentID, r.PaneKey, r.SessionID, int64(r.Inode), r.Offset, r.SkipPartial, r.SpoolSize, r.ParsedTo, r.Mapping, r.Title, nullString(r.ParseState), ended, formatTS(time.Now()), r.RunID)
	return err
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ingestTx runs fn in one write transaction with an event inserter, so runs,
// trajectory rows and their events commit together.
func (l *EventLog) ingestTx(ctx context.Context, fn func(tx *sql.Tx, ins *eventInserter) error) error {
	tx, err := l.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ins, err := newEventInserter(ctx, tx)
	if err != nil {
		return err
	}
	defer ins.Close()
	if err := fn(tx, ins); err != nil {
		return err
	}
	return tx.Commit()
}
