package loom

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (no CGO), registers "sqlite"
)

// The event log records what happens to agents: messages sent to them, their
// replies, activity transitions, cwd/title/tag changes, session and site
// lifecycle, and (later) git/CI events posted to the ingest endpoint.
//
// Storage is SQLite in WAL mode. Every event gets a head-assigned sequence
// number (seq), which is the authoritative order across all agents and sites:
// "A happened before B" means A.seq < B.seq as observed by the head. ts is when
// the event happened according to its source (it may come from a remote clock
// for ingested events); observed_ts is when the head recorded it.

// Event kinds recorded by the head.
const (
	EventSend          = "send"
	EventAsk           = "ask"
	EventReply         = "reply"
	EventTimeout       = "timeout"
	EventActivity      = "activity"
	EventCWD           = "cwd"
	EventTitle         = "title"
	EventTag           = "tag"
	EventSessionStart  = "session_start"
	EventSessionEnd    = "session_end"
	EventSiteStatus    = "site_status"
	EventSettings      = "settings"
	maxEventTextLength = 8 << 10
)

type Event struct {
	Seq        int64          `json:"seq"`
	TS         time.Time      `json:"ts"`
	ObservedTS time.Time      `json:"observed_ts"`
	SiteID     string         `json:"site_id,omitempty"`
	AgentID    string         `json:"agent_id,omitempty"`
	PaneID     string         `json:"pane_id,omitempty"`
	Kind       string         `json:"kind"`
	Source     string         `json:"source,omitempty"` // discovery, activity, mcp, ingest, ...
	Actor      string         `json:"actor,omitempty"`  // e.g. MCP client name
	Repo       string         `json:"repo,omitempty"`
	Ref        string         `json:"ref,omitempty"`
	Commit     string         `json:"commit,omitempty"`
	Text       string         `json:"text,omitempty"`
	Truncated  bool           `json:"truncated,omitempty"`
	Attrs      map[string]any `json:"attrs,omitempty"`
}

// EventQuery filters events. Zero values mean "no filter". Results are in
// ascending seq order unless Desc is set.
type EventQuery struct {
	AgentIDs  []string
	SiteID    string
	Kinds     []string
	Repo      string
	Text      string // full-text search (FTS5); each word is a prefix match
	AfterSeq  int64  // seq > AfterSeq
	BeforeSeq int64  // seq < BeforeSeq
	Since     time.Time
	Until     time.Time
	Limit     int // default 100, max 1000
	Desc      bool
}

type EventLog struct {
	path    string
	tempDir string
	w       *sql.DB // single writer connection
	r       *sql.DB // read-only pool for queries and ad-hoc SQL
}

const eventsSchema = `
CREATE TABLE IF NOT EXISTS events (
  seq         INTEGER PRIMARY KEY AUTOINCREMENT,
  ts          TEXT NOT NULL,
  observed_ts TEXT NOT NULL,
  site_id     TEXT NOT NULL DEFAULT '',
  agent_id    TEXT NOT NULL DEFAULT '',
  pane_id     TEXT NOT NULL DEFAULT '',
  kind        TEXT NOT NULL,
  source      TEXT NOT NULL DEFAULT '',
  actor       TEXT NOT NULL DEFAULT '',
  repo        TEXT NOT NULL DEFAULT '',
  ref         TEXT NOT NULL DEFAULT '',
  commit_sha  TEXT NOT NULL DEFAULT '',
  text        TEXT NOT NULL DEFAULT '',
  truncated   INTEGER NOT NULL DEFAULT 0,
  attrs       TEXT
);
CREATE INDEX IF NOT EXISTS events_ts ON events(ts);
CREATE INDEX IF NOT EXISTS events_agent ON events(agent_id, seq);
CREATE INDEX IF NOT EXISTS events_site ON events(site_id, seq);
CREATE INDEX IF NOT EXISTS events_kind ON events(kind, seq);
CREATE INDEX IF NOT EXISTS events_repo ON events(repo, seq) WHERE repo <> '';
CREATE VIRTUAL TABLE IF NOT EXISTS events_fts USING fts5(text, content='events', content_rowid='seq');
CREATE TRIGGER IF NOT EXISTS events_ai AFTER INSERT ON events BEGIN
  INSERT INTO events_fts(rowid, text) VALUES (new.seq, new.text);
END;
CREATE TRIGGER IF NOT EXISTS events_ad AFTER DELETE ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text) VALUES ('delete', old.seq, old.text);
END;
`

// tsLayout is fixed width so timestamps sort correctly as text and stay
// readable in ad-hoc SQL.
const tsLayout = "2006-01-02T15:04:05.000000000Z"

func formatTS(t time.Time) string { return t.UTC().Format(tsLayout) }

// OpenEventLog opens (creating if needed) the SQLite event log at path. An
// empty path uses a temporary file that is removed on Close.
func OpenEventLog(path string) (*EventLog, error) {
	l := &EventLog{path: path}
	if path == "" {
		dir, err := os.MkdirTemp("", "loom-events-")
		if err != nil {
			return nil, err
		}
		l.tempDir, path = dir, filepath.Join(dir, "events.db")
		l.path = path
	} else if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create event log dir: %w", err)
	}
	// The log holds prompts and commands: keep it private like notes.json.
	// SQLite creates -wal and -shm with the database file's mode.
	if err := restrictDBFiles(path, true); err != nil {
		return nil, err
	}
	dsn := func(extra string) string {
		q := url.Values{}
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		if extra != "" {
			q.Add("_pragma", extra)
		}
		return "file:" + path + "?" + q.Encode()
	}
	w, err := sql.Open("sqlite", dsn(""))
	if err != nil {
		return nil, fmt.Errorf("open event log: %w", err)
	}
	w.SetMaxOpenConns(1)
	if _, err := w.Exec(eventsSchema + trajectorySchema + contractsSchema + stenoSchema); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("init event log schema: %w", err)
	}
	if err := migrateColumns(w); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("migrate event log schema: %w", err)
	}
	if err := restrictDBFiles(path, false); err != nil {
		_ = w.Close()
		return nil, err
	}
	// query_only makes every reader connection refuse writes, which is what
	// lets the ad-hoc SQL tool accept arbitrary SELECTs safely.
	r, err := sql.Open("sqlite", dsn("query_only(1)"))
	if err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("open event log reader: %w", err)
	}
	r.SetMaxOpenConns(4)
	l.w, l.r = w, r
	return l, nil
}

// restrictDBFiles makes the database file (created empty if create is set)
// and its -wal/-shm companions mode 0600.
func restrictDBFiles(path string, create bool) error {
	if create {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return fmt.Errorf("create event log: %w", err)
		}
		_ = f.Close()
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("restrict %s: %w", filepath.Base(p), err)
		}
	}
	return nil
}

func (l *EventLog) Close() error {
	err := errors.Join(l.r.Close(), l.w.Close())
	if l.tempDir != "" {
		_ = os.RemoveAll(l.tempDir)
	}
	return err
}

func clampEventText(e *Event) {
	if len(e.Text) > maxEventTextLength {
		cut := maxEventTextLength
		for cut > 0 && !isRuneStart(e.Text[cut]) {
			cut--
		}
		e.Text, e.Truncated = e.Text[:cut], true
	}
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// Append records events in one transaction and returns them with Seq and
// ObservedTS filled in. A zero TS defaults to the observation time.
func (l *EventLog) Append(ctx context.Context, events ...Event) ([]Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	tx, err := l.w.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ins, err := newEventInserter(ctx, tx)
	if err != nil {
		return nil, err
	}
	defer ins.Close()
	out := make([]Event, len(events))
	for i, e := range events {
		if out[i], err = ins.insert(ctx, e); err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}

// eventInserter appends events inside a caller's transaction, so other rows
// written in the same transaction can carry the events' seq.
type eventInserter struct {
	stmt *sql.Stmt
	now  time.Time
}

func newEventInserter(ctx context.Context, tx *sql.Tx) (*eventInserter, error) {
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO events (ts, observed_ts, site_id, agent_id, pane_id, kind, source, actor, repo, ref, commit_sha, text, truncated, attrs) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return nil, err
	}
	return &eventInserter{stmt: stmt, now: time.Now().UTC()}, nil
}

func (ins *eventInserter) Close() error { return ins.stmt.Close() }

func (ins *eventInserter) insert(ctx context.Context, e Event) (Event, error) {
	if e.Kind == "" {
		return e, fmt.Errorf("event kind is required")
	}
	e.ObservedTS = ins.now
	if e.TS.IsZero() {
		e.TS = ins.now
	}
	clampEventText(&e)
	var attrs any
	if len(e.Attrs) > 0 {
		b, err := json.Marshal(e.Attrs)
		if err != nil {
			return e, fmt.Errorf("event attrs: %w", err)
		}
		attrs = string(b)
	}
	res, err := ins.stmt.ExecContext(ctx, formatTS(e.TS), formatTS(e.ObservedTS), e.SiteID, e.AgentID, e.PaneID, e.Kind, e.Source, e.Actor, e.Repo, e.Ref, e.Commit, e.Text, e.Truncated, attrs)
	if err != nil {
		return e, err
	}
	e.Seq, err = res.LastInsertId()
	return e, err
}

// ftsQuery turns free text into an FTS5 query of quoted prefix terms, so user
// input can never be a syntax error: `sdxl "server` -> `"sdxl"* "server"*`.
func ftsQuery(text string) string {
	var terms []string
	for _, f := range strings.FieldsFunc(text, func(r rune) bool {
		return !(r == '_' || r == '-' || r == '.' || r == '/' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r > 127)
	}) {
		terms = append(terms, `"`+strings.ReplaceAll(f, `"`, `""`)+`"*`)
	}
	return strings.Join(terms, " ")
}

const eventColumns = `seq, ts, observed_ts, site_id, agent_id, pane_id, kind, source, actor, repo, ref, commit_sha, text, truncated, attrs`

func (l *EventLog) Query(ctx context.Context, q EventQuery) ([]Event, error) {
	var where []string
	var args []any
	if len(q.AgentIDs) > 0 {
		where = append(where, "agent_id IN (?"+strings.Repeat(",?", len(q.AgentIDs)-1)+")")
		for _, id := range q.AgentIDs {
			args = append(args, id)
		}
	}
	if len(q.Kinds) > 0 {
		where = append(where, "kind IN (?"+strings.Repeat(",?", len(q.Kinds)-1)+")")
		for _, k := range q.Kinds {
			args = append(args, k)
		}
	}
	add := func(cond string, v any) { where = append(where, cond); args = append(args, v) }
	if q.SiteID != "" {
		add("site_id = ?", q.SiteID)
	}
	if q.Repo != "" {
		add("repo = ?", q.Repo)
	}
	if q.AfterSeq > 0 {
		add("seq > ?", q.AfterSeq)
	}
	if q.BeforeSeq > 0 {
		add("seq < ?", q.BeforeSeq)
	}
	if !q.Since.IsZero() {
		add("ts >= ?", formatTS(q.Since))
	}
	if !q.Until.IsZero() {
		add("ts < ?", formatTS(q.Until))
	}
	if fts := ftsQuery(q.Text); fts != "" {
		add("seq IN (SELECT rowid FROM events_fts WHERE events_fts MATCH ?)", fts)
	} else if strings.TrimSpace(q.Text) != "" {
		return nil, nil // only punctuation: nothing can match
	}
	query := "SELECT " + eventColumns + " FROM events"
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	order := "ASC"
	if q.Desc {
		order = "DESC"
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	query += fmt.Sprintf(" ORDER BY seq %s LIMIT %d", order, limit)
	rows, err := l.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var ts, obs string
		var attrs sql.NullString
		if err := rows.Scan(&e.Seq, &ts, &obs, &e.SiteID, &e.AgentID, &e.PaneID, &e.Kind, &e.Source, &e.Actor, &e.Repo, &e.Ref, &e.Commit, &e.Text, &e.Truncated, &attrs); err != nil {
			return nil, err
		}
		e.TS, _ = time.Parse(tsLayout, ts)
		e.ObservedTS, _ = time.Parse(tsLayout, obs)
		if attrs.Valid {
			_ = json.Unmarshal([]byte(attrs.String), &e.Attrs)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SQLResult is the outcome of an ad-hoc read-only query.
type SQLResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated,omitempty"`
}

// QuerySQL runs one ad-hoc SELECT (or WITH ... SELECT) on a read-only
// connection, returning at most maxRows rows. Writes are refused by SQLite
// itself (query_only), the statement check only gives a clearer error.
func (l *EventLog) QuerySQL(ctx context.Context, query string, maxRows int) (SQLResult, error) {
	query = strings.TrimSpace(query)
	query = strings.TrimSpace(strings.TrimSuffix(query, ";"))
	head := strings.ToUpper(strings.Fields(query + " x")[0])
	if head != "SELECT" && head != "WITH" {
		return SQLResult{}, fmt.Errorf("only SELECT queries are allowed")
	}
	if strings.Contains(query, ";") {
		return SQLResult{}, fmt.Errorf("only one statement is allowed")
	}
	if maxRows <= 0 || maxRows > 1000 {
		maxRows = 200
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := l.r.QueryContext(ctx, query)
	if err != nil {
		return SQLResult{}, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return SQLResult{}, err
	}
	res := SQLResult{Columns: cols, Rows: [][]any{}}
	for rows.Next() {
		if len(res.Rows) == maxRows {
			res.Truncated = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return SQLResult{}, err
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b)
			}
		}
		res.Rows = append(res.Rows, vals)
	}
	return res, rows.Err()
}

// EventStats counts events per kind for one agent (or site), in total and
// since a cutoff (e.g. the last 24 hours).
type EventStats struct {
	Total  map[string]int64 `json:"total"`
	Recent map[string]int64 `json:"recent"`
	Since  time.Time        `json:"since"`
}

func (l *EventLog) Stats(ctx context.Context, agentID, siteID string, since time.Time) (EventStats, error) {
	st := EventStats{Total: map[string]int64{}, Recent: map[string]int64{}, Since: since}
	col, val := "agent_id", agentID
	if agentID == "" {
		col, val = "site_id", siteID
	}
	rows, err := l.r.QueryContext(ctx, `SELECT kind, count(*), coalesce(sum(ts >= ?), 0) FROM events WHERE `+col+` = ? GROUP BY kind`, formatTS(since), val)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var total, recent int64
		if err := rows.Scan(&kind, &total, &recent); err != nil {
			return st, err
		}
		st.Total[kind], st.Recent[kind] = total, recent
	}
	return st, rows.Err()
}
