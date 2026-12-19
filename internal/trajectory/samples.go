package trajectory

import (
	"context"
	"encoding/json"
	"loom/internal/event"
	"strings"
	"time"
)

// agent_id is empty for a node's own reading. data is the JSON reading, so
// ad-hoc SQL can use json_extract on it.
const samplesSchema = `
CREATE TABLE IF NOT EXISTS samples (
  id       INTEGER PRIMARY KEY AUTOINCREMENT,
  ts       TEXT NOT NULL,
  site_id  TEXT NOT NULL,
  agent_id TEXT NOT NULL DEFAULT '',
  data     TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS samples_site ON samples(site_id, agent_id, ts);
`

// SampleRow is one stored reading.
type SampleRow struct {
	TS      time.Time       `json:"ts"`
	SiteID  string          `json:"site_id"`
	AgentID string          `json:"agent_id,omitempty"`
	Data    json.RawMessage `json:"data"`
}

// SampleQuery selects readings, newest first. With no AgentID it returns the
// node's own readings.
type SampleQuery struct {
	SiteID, AgentID string
	Since, Until    time.Time
	Limit           int // default 288, max 5000
}

// AddSamples stores readings and, when retention is positive, removes the
// site's samples and health events older than that.
func (l *EventLog) AddSamples(ctx context.Context, rows []SampleRow, retention time.Duration) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := l.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO samples (ts, site_id, agent_id, data) VALUES (?,?,?,?)`, formatTS(r.TS), r.SiteID, r.AgentID, string(r.Data)); err != nil {
			return err
		}
	}
	if retention > 0 {
		site, cutoff := rows[0].SiteID, formatTS(rows[0].TS.Add(-retention))
		if _, err := tx.ExecContext(ctx, `DELETE FROM samples WHERE site_id = ? AND ts < ?`, site, cutoff); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE kind IN (?, ?) AND site_id = ? AND source = 'profile' AND ts < ?`, event.EventHealth, event.EventAgentHealth, site, cutoff); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Samples returns stored readings, newest first.
func (l *EventLog) Samples(ctx context.Context, q SampleQuery) ([]SampleRow, error) {
	where := []string{"agent_id = ?"}
	args := []any{q.AgentID}
	add := func(cond string, v any) { where = append(where, cond); args = append(args, v) }
	if q.SiteID != "" {
		add("site_id = ?", q.SiteID)
	}
	if !q.Since.IsZero() {
		add("ts >= ?", formatTS(q.Since))
	}
	if !q.Until.IsZero() {
		add("ts < ?", formatTS(q.Until))
	}
	if q.Limit <= 0 {
		q.Limit = 288
	}
	args = append(args, min(q.Limit, 5000))
	rows, err := l.r.QueryContext(ctx, "SELECT ts, site_id, agent_id, data FROM samples WHERE "+strings.Join(where, " AND ")+" ORDER BY ts DESC LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SampleRow{}
	for rows.Next() {
		var r SampleRow
		var ts, data string
		if err := rows.Scan(&ts, &r.SiteID, &r.AgentID, &data); err != nil {
			return nil, err
		}
		r.TS, _ = time.Parse(tsLayout, ts)
		r.Data = json.RawMessage(data)
		out = append(out, r)
	}
	return out, rows.Err()
}
