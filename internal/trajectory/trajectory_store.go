package trajectory

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"loom/internal/event"
	"loom/internal/redact"
	"strings"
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
CREATE TABLE IF NOT EXISTS turns (
  turn_id         TEXT PRIMARY KEY,
  run_id          TEXT NOT NULL,
  seq_start       INTEGER,
  seq_end         INTEGER,
  started         TEXT NOT NULL,
  ended           TEXT,
  prompt          TEXT NOT NULL DEFAULT '',
  prompt_source   TEXT NOT NULL DEFAULT 'terminal',
  outcome         TEXT NOT NULL DEFAULT 'running',
  summary         TEXT NOT NULL DEFAULT '',
  cwd             TEXT NOT NULL DEFAULT '',
  git_branch      TEXT NOT NULL DEFAULT '',
  permission_mode TEXT NOT NULL DEFAULT '',
  transcribed_at  TEXT,
  steno_job_id    TEXT,
  spool_start     INTEGER
);
CREATE INDEX IF NOT EXISTS turns_run ON turns(run_id, started);
CREATE INDEX IF NOT EXISTS turns_transcribed ON turns(transcribed_at);
CREATE TABLE IF NOT EXISTS steps (
  step_id     TEXT PRIMARY KEY,
  turn_id     TEXT NOT NULL,
  seq         INTEGER NOT NULL,
  ts          TEXT NOT NULL,
  tool        TEXT NOT NULL,
  target      TEXT NOT NULL DEFAULT '',
  input_clip  TEXT NOT NULL DEFAULT '',
  ok          INTEGER,
  exit_code   INTEGER,
  duration_ms INTEGER,
  error_clip  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS steps_turn ON steps(turn_id);
CREATE TABLE IF NOT EXISTS effects (
  effect_id INTEGER PRIMARY KEY AUTOINCREMENT,
  step_id   TEXT NOT NULL,
  seq       INTEGER NOT NULL,
  ts        TEXT NOT NULL,
  kind      TEXT NOT NULL,
  target    TEXT NOT NULL DEFAULT '',
  basename  TEXT NOT NULL DEFAULT '',
  detail    TEXT
);
CREATE INDEX IF NOT EXISTS effects_kind ON effects(kind, basename, seq);
CREATE INDEX IF NOT EXISTS effects_target ON effects(target);
`

// trajectoryMigrations add columns that later steps introduced to databases
// created before them (CREATE TABLE IF NOT EXISTS does not alter tables).
var trajectoryMigrations = []struct{ table, column, decl string }{
	{"turns", "spool_start", "INTEGER"},
	{"contracts", "text", "TEXT NOT NULL DEFAULT ''"},
}

// trajectoryIndexes run after the migrations, since they may use new columns.
const trajectoryIndexes = `
CREATE INDEX IF NOT EXISTS effects_step ON effects(step_id);
CREATE INDEX IF NOT EXISTS effects_ts ON effects(ts);
CREATE INDEX IF NOT EXISTS turns_ended ON turns(ended);
`

func migrateColumns(db *sql.DB) error {
	for _, m := range trajectoryMigrations {
		rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, m.table)
		if err != nil {
			return err
		}
		found := false
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			found = found || name == m.column
		}
		rows.Close()
		if found {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE ` + m.table + ` ADD COLUMN ` + m.column + ` ` + m.decl); err != nil {
			return fmt.Errorf("add %s.%s: %w", m.table, m.column, err)
		}
	}
	_, err := db.Exec(trajectoryIndexes)
	return err
}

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

func paneIDFromKey(paneKey string) string {
	if i := strings.LastIndexByte(paneKey, '|'); i >= 0 {
		return paneKey[i+1:]
	}
	return ""
}

func tsOrNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t
}

// promptSource reports "mcp" when the prompt matches a send/ask Loom logged
// for this agent, else "terminal".
func promptSource(ctx context.Context, tx *sql.Tx, agentID, raw string) string {
	raw = strings.TrimSpace(raw)
	if agentID == "" || raw == "" {
		return "terminal"
	}
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM events WHERE agent_id = ? AND kind IN (?, ?) AND trim(text) = ? LIMIT 1`, agentID, event.EventSend, event.EventAsk, raw).Scan(&one)
	if err == nil {
		return "mcp"
	}
	return "terminal"
}

// applyTrajOps writes parser output: each turn start/end, step and effect
// gets an events row first, and its row carries that seq. It returns the
// number of events written.
func applyTrajOps(ctx context.Context, tx *sql.Tx, ins *eventInserter, run *Run, ops []trajOp) (int, error) {
	n := 0
	base := event.Event{SiteID: run.SiteID, AgentID: run.AgentID, PaneID: paneIDFromKey(run.PaneKey), Source: "transcript"}
	event := func(kind string, ts time.Time, text, commit string, attrs map[string]any) (int64, error) {
		e := base
		e.Kind, e.TS, e.Text, e.Commit, e.Attrs = kind, tsOrNow(ts), text, commit, attrs
		e.Attrs["run_id"] = run.RunID
		out, err := ins.insert(ctx, e)
		n++
		return out.Seq, err
	}
	for _, op := range ops {
		switch op.Kind {
		case EventTurnStart:
			t := op.Turn
			src := promptSource(ctx, tx, run.AgentID, t.promptRaw)
			seq, err := event(EventTurnStart, t.Started, t.Prompt, "", map[string]any{"turn_id": t.ID, "prompt_source": src})
			if err != nil {
				return n, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO turns (turn_id, run_id, seq_start, started, prompt, prompt_source, outcome, cwd, git_branch, permission_mode, spool_start) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				t.ID, run.RunID, seq, formatTS(tsOrNow(t.Started)), t.Prompt, src, OutcomeRunning, t.CWD, t.GitBranch, t.PermissionMode, t.SpoolStart); err != nil {
				return n, err
			}
		case EventTurnEnd:
			t := op.Turn
			text := t.Summary
			if text == "" {
				text = op.Outcome
			}
			seq, err := event(EventTurnEnd, op.TS, text, "", map[string]any{"turn_id": t.ID, "outcome": op.Outcome})
			if err != nil {
				return n, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE turns SET seq_end=?, ended=?, outcome=?, summary=?, cwd=?, permission_mode=? WHERE turn_id=?`,
				seq, formatTS(tsOrNow(op.TS)), op.Outcome, t.Summary, t.CWD, t.PermissionMode, t.ID); err != nil {
				return n, err
			}
		case "turn_summary":
			if _, err := tx.ExecContext(ctx, `UPDATE turns SET summary=? WHERE turn_id=?`, op.Turn.Summary, op.Turn.ID); err != nil {
				return n, err
			}
		case EventStep:
			s := op.Step
			text := strings.TrimSpace(s.Tool + " " + redact.ClipHead(s.Target, 300))
			seq, err := event(EventStep, s.TS, text, "", map[string]any{"turn_id": s.TurnID, "step_id": s.ID, "tool": s.Tool})
			if err != nil {
				return n, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO steps (step_id, turn_id, seq, ts, tool, target, input_clip) VALUES (?,?,?,?,?,?,?)`,
				s.ID, s.TurnID, seq, formatTS(tsOrNow(s.TS)), s.Tool, s.Target, s.Input); err != nil {
				return n, err
			}
		case "step_result":
			s := op.Step
			if _, err := tx.ExecContext(ctx, `UPDATE steps SET ok=?, exit_code=?, duration_ms=?, error_clip=? WHERE step_id=?`, s.OK, s.ExitCode, s.DurationMs, s.Error, s.ID); err != nil {
				return n, err
			}
		case EventArtifact:
			f := op.Effect
			attrs := map[string]any{"turn_id": f.TurnID, "step_id": f.StepID, "effect": f.Kind}
			for k, v := range f.Detail {
				attrs[k] = v
			}
			seq, err := event(EventArtifact, f.TS, strings.TrimSpace(f.Kind+" "+redact.ClipHead(f.Target, 300)), f.Commit, attrs)
			if err != nil {
				return n, err
			}
			var detail any
			if len(f.Detail) > 0 {
				b, _ := json.Marshal(f.Detail)
				detail = string(b)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO effects (step_id, seq, ts, kind, target, basename, detail) VALUES (?,?,?,?,?,?,?)`,
				f.StepID, seq, formatTS(tsOrNow(f.TS)), f.Kind, f.Target, f.Basename, detail); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}
