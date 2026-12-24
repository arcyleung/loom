package trajectory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
)

// Data migrations that rewrite derived rows (effects, checks) after the
// extraction or checking logic changed. Each runs once per database; the
// version reached is kept in loom_meta.

const metaSchema = `
CREATE TABLE IF NOT EXISTS loom_meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`

// checkerVersion is bumped when effect extraction or clause evaluation
// changes in a way that should be applied to existing turns.
//
//	2: file writes extracted from shell commands; relative globs match as a
//	   path suffix; a missing write named by a shell command is unknown.
const checkerVersion = 2

const migrateBatch = 200

func (l *EventLog) metaInt(ctx context.Context, key string) (int, error) {
	var v string
	err := l.w.QueryRowContext(ctx, `SELECT value FROM loom_meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

func (l *EventLog) setMeta(ctx context.Context, key, value string) error {
	_, err := l.w.ExecContext(ctx, `INSERT INTO loom_meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// MigrationResult reports what MigrateChecks changed.
type MigrationResult struct {
	Ran         bool
	ShellWrites int // file_write effects added from shell commands
	Turns       int // turns re-checked
}

// MigrateChecks brings existing effects and checks up to checkerVersion. It
// works in small transactions so ingest can interleave, and is safe to run
// again after an interruption (the version is only recorded at the end).
func (l *EventLog) MigrateChecks(ctx context.Context) (MigrationResult, error) {
	var res MigrationResult
	v, err := l.metaInt(ctx, "checker_version")
	if err != nil || v >= checkerVersion {
		return res, err
	}
	res.Ran = true
	if v < 2 {
		n, err := l.backfillShellWrites(ctx)
		res.ShellWrites = n
		if err != nil {
			return res, err
		}
	}
	n, err := l.recheckEndedTurns(ctx)
	res.Turns = n
	if err != nil {
		return res, err
	}
	return res, l.setMeta(ctx, "checker_version", strconv.Itoa(checkerVersion))
}

// backfillShellWrites adds the file writes visible in successful shell
// commands recorded before they were extracted. The new effects reuse the
// exec effect's seq, so their evidence is the command's artifact event.
func (l *EventLog) backfillShellWrites(ctx context.Context) (int, error) {
	type execRow struct {
		id            int64
		step, ts, cmd string
		seq           int64
	}
	added := 0
	var after int64
	for {
		rows, err := l.w.QueryContext(ctx, `SELECT e.effect_id, e.step_id, e.seq, e.ts, e.target, coalesce(e.detail, '') FROM effects e JOIN steps s USING (step_id)
			WHERE e.kind = 'exec' AND s.ok = 1 AND e.effect_id > ? ORDER BY e.effect_id LIMIT ?`, after, migrateBatch)
		if err != nil {
			return added, err
		}
		var batch []execRow
		scanned := 0
		for rows.Next() {
			var r execRow
			var detail string
			if err := rows.Scan(&r.id, &r.step, &r.seq, &r.ts, &r.cmd, &detail); err != nil {
				rows.Close()
				return added, err
			}
			scanned++
			after = r.id
			var d struct {
				Exit *int `json:"exit_code"`
			}
			if detail != "" && json.Unmarshal([]byte(detail), &d) == nil && d.Exit != nil && *d.Exit != 0 {
				continue
			}
			batch = append(batch, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return added, err
		}
		if scanned == 0 {
			return added, nil
		}
		err = l.tx(ctx, func(tx *sql.Tx) error {
			for _, r := range batch {
				for _, p := range shellWrites(r.cmd) {
					var one int
					if tx.QueryRowContext(ctx, `SELECT 1 FROM effects WHERE step_id = ? AND kind IN ('file_write', 'file_edit') AND target = ?`, r.step, p).Scan(&one) == nil {
						continue
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO effects (step_id, seq, ts, kind, target, basename, detail) VALUES (?,?,?,?,?,?,?)`,
						r.step, r.seq, r.ts, EffectFileWrite, p, effectBasename(EffectFileWrite, p), `{"via":"shell"}`); err != nil {
						return err
					}
					added++
				}
			}
			return nil
		})
		if err != nil {
			return added, err
		}
	}
}

// recheckEndedTurns re-evaluates every contract on every ended turn.
func (l *EventLog) recheckEndedTurns(ctx context.Context) (int, error) {
	n := 0
	after := ""
	for {
		var ids []string
		rows, err := l.w.QueryContext(ctx, `SELECT turn_id FROM turns WHERE ended IS NOT NULL AND turn_id > ? ORDER BY turn_id LIMIT ?`, after, migrateBatch)
		if err != nil {
			return n, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return n, err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if len(ids) == 0 {
			return n, rows.Err()
		}
		after = ids[len(ids)-1]
		if err := l.ingestTx(ctx, func(tx *sql.Tx, ins *eventInserter) error { return checkTurnsTx(ctx, tx, ins, ids) }); err != nil {
			return n, err
		}
		n += len(ids)
	}
}
