package trajectory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"loom/internal/redact"
	"path"
	"strings"
	"time"
)

// Read side of trajectories: the turn timeline, one turn with its steps,
// effects, DbC contracts and checks, and artifact (effect) search. The JSON
// shapes are what the Thread and Timeline views render.

// CheckCounts tallies check results; descriptive (clause-less) contracts
// count as n/a.
type CheckCounts struct {
	Pass    int `json:"pass"`
	Fail    int `json:"fail"`
	Unknown int `json:"unknown"`
}

// TurnSummary is one turn in a timeline.
type TurnSummary struct {
	TurnID        string      `json:"turn_id"`
	RunID         string      `json:"run_id"`
	AgentID       string      `json:"agent_id"`
	SiteID        string      `json:"site_id"`
	AgentKind     string      `json:"agent_kind"`
	Title         string      `json:"title"`
	SessionTitle  string      `json:"session_title,omitempty"`
	Prompt        string      `json:"prompt"`
	PromptSource  string      `json:"prompt_source"`
	Outcome       string      `json:"outcome"`
	Started       time.Time   `json:"started"`
	Ended         *time.Time  `json:"ended,omitempty"`
	SeqStart      int64       `json:"seq_start"`
	SeqEnd        int64       `json:"seq_end,omitempty"`
	CWD           string      `json:"cwd,omitempty"`
	GitBranch     string      `json:"git_branch,omitempty"`
	Steps         int         `json:"steps"`
	Effects       int         `json:"effects"`
	Artifacts     int         `json:"artifacts"` // effects other than exec
	Contracts     int         `json:"contracts"`
	Checks        CheckCounts `json:"checks"`
	TranscribedAt *time.Time  `json:"transcribed_at,omitempty"`
	StenoJobID    string      `json:"steno_job_id,omitempty"`
}

// TurnQuery filters ListTurns.
type TurnQuery struct {
	AgentID, SiteID, RunID, Outcome string
	Since, Until                    time.Time // on started
	AfterSeq, BeforeSeq             int64     // on seq_start
	Untranscribed                   bool
	Limit                           int  // default 50, max 500
	Asc                             bool // default newest first
}

const turnSummaryCols = `t.turn_id, t.run_id, r.agent_id, r.site_id, r.agent_kind, r.title, t.prompt, t.prompt_source, t.outcome, t.started, coalesce(t.ended, ''),
	coalesce(t.seq_start, 0), coalesce(t.seq_end, 0), t.cwd, t.git_branch, coalesce(t.transcribed_at, ''), coalesce(t.steno_job_id, ''),
	(SELECT count(*) FROM steps s WHERE s.turn_id = t.turn_id),
	(SELECT count(*) FROM effects e JOIN steps s USING (step_id) WHERE s.turn_id = t.turn_id),
	(SELECT count(*) FROM effects e JOIN steps s USING (step_id) WHERE s.turn_id = t.turn_id AND e.kind <> 'exec'),
	(SELECT count(*) FROM contracts c WHERE c.turn_id = t.turn_id AND c.status <> 'rejected'),
	(SELECT count(*) FROM checks ch WHERE ch.turn_id = t.turn_id AND ch.result = 'pass'),
	(SELECT count(*) FROM checks ch WHERE ch.turn_id = t.turn_id AND ch.result = 'fail'),
	(SELECT count(*) FROM checks ch WHERE ch.turn_id = t.turn_id AND ch.result = 'unknown')`

func scanTurnSummary(r rowScanner, promptClip int) (TurnSummary, error) {
	var t TurnSummary
	var started, ended, transcribed string
	if err := r.Scan(&t.TurnID, &t.RunID, &t.AgentID, &t.SiteID, &t.AgentKind, &t.SessionTitle, &t.Prompt, &t.PromptSource, &t.Outcome, &started, &ended,
		&t.SeqStart, &t.SeqEnd, &t.CWD, &t.GitBranch, &transcribed, &t.StenoJobID,
		&t.Steps, &t.Effects, &t.Artifacts, &t.Contracts, &t.Checks.Pass, &t.Checks.Fail, &t.Checks.Unknown); err != nil {
		return t, err
	}
	t.Title = turnTitle(t.Prompt, t.SessionTitle)
	if promptClip > 0 {
		t.Prompt = redact.ClipHeadTail(t.Prompt, promptClip)
	}
	t.Started, _ = time.Parse(tsLayout, started)
	if ended != "" {
		e, _ := time.Parse(tsLayout, ended)
		t.Ended = &e
	}
	if transcribed != "" {
		e, _ := time.Parse(tsLayout, transcribed)
		t.TranscribedAt = &e
	}
	return t, nil
}

// ListTurns returns turns (newest first unless Asc) with counts.
func (l *EventLog) ListTurns(ctx context.Context, q TurnQuery) ([]TurnSummary, error) {
	var where []string
	var args []any
	for _, f := range []struct{ col, v string }{{"r.agent_id", q.AgentID}, {"r.site_id", q.SiteID}, {"t.run_id", q.RunID}, {"t.outcome", q.Outcome}} {
		if f.v != "" {
			where = append(where, f.col+" = ?")
			args = append(args, f.v)
		}
	}
	if !q.Since.IsZero() {
		where, args = append(where, "t.started >= ?"), append(args, formatTS(q.Since))
	}
	if !q.Until.IsZero() {
		where, args = append(where, "t.started < ?"), append(args, formatTS(q.Until))
	}
	if q.AfterSeq > 0 {
		where, args = append(where, "t.seq_start > ?"), append(args, q.AfterSeq)
	}
	if q.BeforeSeq > 0 {
		where, args = append(where, "t.seq_start < ?"), append(args, q.BeforeSeq)
	}
	if q.Untranscribed {
		where = append(where, "t.transcribed_at IS NULL")
	}
	query := `SELECT ` + turnSummaryCols + ` FROM turns t JOIN runs r USING (run_id)`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	order := "DESC"
	if q.Asc {
		order = "ASC"
	}
	query += fmt.Sprintf(" ORDER BY t.started %s, coalesce(t.seq_start, 0) %s LIMIT %d", order, order, limit)
	rows, err := l.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TurnSummary{}
	for rows.Next() {
		t, err := scanTurnSummary(rows, 300)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Evidence is the event a check points at.
type Evidence struct {
	Seq  int64     `json:"seq"`
	TS   time.Time `json:"ts"`
	Kind string    `json:"kind"`
	Text string    `json:"text,omitempty"`
}

// ContractItem is a contract with its check on the turn being shown.
// Result is pass | fail | unknown from the checker, n/a for descriptive
// (clause-less) or rejected contracts, or pending_review for an inferred
// invariant (not enforced until accepted).
type ContractItem struct {
	ContractID  string          `json:"contract_id"`
	Scope       string          `json:"scope"`
	ScopeRef    string          `json:"scope_ref,omitempty"`
	Kind        string          `json:"kind"`
	Text        string          `json:"text,omitempty"`
	Clause      json.RawMessage `json:"clause"`
	Note        string          `json:"note,omitempty"`
	Status      string          `json:"status"`
	Author      string          `json:"author"`
	Result      string          `json:"result"`
	Reason      string          `json:"reason,omitempty"`
	EvidenceSeq int64           `json:"evidence_seq,omitempty"`
	Evidence    *Evidence       `json:"evidence,omitempty"`
	CheckedAt   *time.Time      `json:"checked_at,omitempty"`
	Detail      map[string]any  `json:"detail,omitempty"`
}

// DbCContract groups contract items by the six design-by-contract kinds
// (plus legacy step expectations).
type DbCContract struct {
	Inputs         []ContractItem `json:"inputs"`
	Outputs        []ContractItem `json:"outputs"`
	Preconditions  []ContractItem `json:"preconditions"`
	Postconditions []ContractItem `json:"postconditions"`
	Invariants     []ContractItem `json:"invariants"`
	Errors         []ContractItem `json:"errors"`
	Expects        []ContractItem `json:"expects,omitempty"`
}

func newDbCContract() DbCContract {
	return DbCContract{Inputs: []ContractItem{}, Outputs: []ContractItem{}, Preconditions: []ContractItem{}, Postconditions: []ContractItem{}, Invariants: []ContractItem{}, Errors: []ContractItem{}}
}

func (d *DbCContract) add(it ContractItem) {
	switch it.Kind {
	case KindInput:
		d.Inputs = append(d.Inputs, it)
	case KindOutput:
		d.Outputs = append(d.Outputs, it)
	case KindPre:
		d.Preconditions = append(d.Preconditions, it)
	case KindPost:
		d.Postconditions = append(d.Postconditions, it)
	case KindInvariant:
		d.Invariants = append(d.Invariants, it)
	case KindError:
		d.Errors = append(d.Errors, it)
	case KindExpects:
		d.Expects = append(d.Expects, it)
	}
}

// EffectView is one recorded effect.
type EffectView struct {
	EffectID int64          `json:"effect_id"`
	Seq      int64          `json:"seq"`
	TS       time.Time      `json:"ts"`
	Kind     string         `json:"kind"`
	Target   string         `json:"target"`
	Basename string         `json:"basename,omitempty"`
	Detail   map[string]any `json:"detail,omitempty"`
	StepID   string         `json:"step_id"`
}

// StepView is one step of a turn with its effects and contract.
type StepView struct {
	StepID     string       `json:"step_id"`
	Seq        int64        `json:"seq"`
	TS         time.Time    `json:"ts"`
	Tool       string       `json:"tool"`
	Target     string       `json:"target,omitempty"`
	Input      string       `json:"input,omitempty"`
	OK         *bool        `json:"ok"`
	ExitCode   *int         `json:"exit_code,omitempty"`
	DurationMs *int64       `json:"duration_ms,omitempty"`
	Error      string       `json:"error,omitempty"`
	Effects    []EffectView `json:"effects"`
	Contract   DbCContract  `json:"contract"`
}

// TurnDetail is get_turn / GET /api/v1/turns/{id}.
type TurnDetail struct {
	Turn           TurnSummary    `json:"turn"`
	PermissionMode string         `json:"permission_mode,omitempty"`
	Summary        string         `json:"summary,omitempty"` // the agent's own final message
	PrevTurnID     string         `json:"prev_turn_id,omitempty"`
	NextTurnID     string         `json:"next_turn_id,omitempty"`
	Contract       DbCContract    `json:"contract"`
	Steps          []StepView     `json:"steps"`
	Standing       []ContractItem `json:"standing"` // agent/site/global contracts checked on this turn
	Checks         CheckCounts    `json:"checks"`
	Descriptive    int            `json:"descriptive"` // items without a clause (n/a)
}

// GetTurn loads one turn with everything the Thread view shows.
func (l *EventLog) GetTurn(ctx context.Context, turnID string) (TurnDetail, error) {
	var d TurnDetail
	t, err := scanTurnSummary(l.r.QueryRowContext(ctx, `SELECT `+turnSummaryCols+` FROM turns t JOIN runs r USING (run_id) WHERE t.turn_id = ?`, turnID), 0)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	d.Turn, d.Contract, d.Steps, d.Standing = t, newDbCContract(), []StepView{}, []ContractItem{}
	_ = l.r.QueryRowContext(ctx, `SELECT permission_mode, summary FROM turns WHERE turn_id = ?`, turnID).Scan(&d.PermissionMode, &d.Summary)
	_ = l.r.QueryRowContext(ctx, `SELECT turn_id FROM turns WHERE run_id = ? AND coalesce(seq_start, 0) < ? ORDER BY seq_start DESC LIMIT 1`, t.RunID, t.SeqStart).Scan(&d.PrevTurnID)
	_ = l.r.QueryRowContext(ctx, `SELECT turn_id FROM turns WHERE run_id = ? AND coalesce(seq_start, 0) > ? ORDER BY seq_start LIMIT 1`, t.RunID, t.SeqStart).Scan(&d.NextTurnID)

	srows, err := l.r.QueryContext(ctx, `SELECT step_id, seq, ts, tool, target, input_clip, ok, exit_code, duration_ms, error_clip FROM steps WHERE turn_id = ? ORDER BY seq`, turnID)
	if err != nil {
		return d, err
	}
	stepIdx := map[string]int{}
	for srows.Next() {
		var s StepView
		var ts string
		var ok sql.NullBool
		var exit, dur sql.NullInt64
		if err := srows.Scan(&s.StepID, &s.Seq, &ts, &s.Tool, &s.Target, &s.Input, &ok, &exit, &dur, &s.Error); err != nil {
			srows.Close()
			return d, err
		}
		s.TS, _ = time.Parse(tsLayout, ts)
		if ok.Valid {
			s.OK = &ok.Bool
		}
		if exit.Valid {
			v := int(exit.Int64)
			s.ExitCode = &v
		}
		if dur.Valid {
			s.DurationMs = &dur.Int64
		}
		s.Effects, s.Contract = []EffectView{}, newDbCContract()
		stepIdx[s.StepID] = len(d.Steps)
		d.Steps = append(d.Steps, s)
	}
	srows.Close()
	effects, err := l.queryEffects(ctx, `WHERE s.turn_id = ? ORDER BY e.seq`, turnID)
	if err != nil {
		return d, err
	}
	for _, e := range effects {
		if i, ok := stepIdx[e.StepID]; ok {
			d.Steps[i].Effects = append(d.Steps[i].Effects, e.EffectView)
		}
	}

	// Contracts of this turn and its steps, plus standing ones checked here.
	cs, err := l.ListContracts(ctx, ContractQuery{TurnID: turnID, Limit: 1000})
	if err != nil {
		return d, err
	}
	checks, err := l.ListChecks(ctx, CheckQuery{TurnID: turnID, Limit: 1000})
	if err != nil {
		return d, err
	}
	byContract := map[string]CheckView{}
	for _, ch := range checks {
		byContract[ch.ContractID] = ch
	}
	have := map[string]bool{}
	for _, c := range cs {
		have[c.ID] = true
	}
	for _, ch := range checks {
		if !have[ch.ContractID] {
			if c, err := l.GetContract(ctx, ch.ContractID); err == nil {
				cs = append(cs, c)
				have[c.ID] = true
			}
		}
	}
	var items []ContractItem
	for i := len(cs) - 1; i >= 0; i-- { // oldest first
		c := cs[i]
		it := ContractItem{ContractID: c.ID, Scope: c.Scope, ScopeRef: c.ScopeRef, Kind: c.Kind, Text: c.Text, Clause: c.Clause, Note: c.Note, Status: c.Status, Author: c.Author}
		ch, checked := byContract[c.ID]
		switch {
		case checked:
			it.Result, it.Reason, it.EvidenceSeq, it.Detail = ch.Result, ch.Reason, ch.EvidenceSeq, ch.Detail
			at := ch.CheckedAt
			it.CheckedAt = &at
		case c.Clause == nil || c.Status == StatusRejected:
			it.Result = "n/a"
			d.Descriptive += map[bool]int{true: 1}[c.Clause == nil]
		case c.Kind == KindInvariant && c.Status == StatusInferred:
			it.Result = "pending_review"
		default:
			it.Result = ResultUnknown
		}
		switch it.Result {
		case ResultPass:
			d.Checks.Pass++
		case ResultFail:
			d.Checks.Fail++
		case ResultUnknown:
			d.Checks.Unknown++
		}
		items = append(items, it)
	}
	if err := l.attachEvidence(ctx, items); err != nil {
		return d, err
	}
	for _, it := range items {
		switch it.Scope {
		case ScopeTurn:
			d.Contract.add(it)
		case ScopeStep:
			if i, ok := stepIdx[it.ScopeRef]; ok {
				d.Steps[i].Contract.add(it)
			}
		default:
			d.Standing = append(d.Standing, it)
		}
	}
	return d, nil
}

// attachEvidence fills each item's evidence event.
func (l *EventLog) attachEvidence(ctx context.Context, items []ContractItem) error {
	var seqs []any
	for _, it := range items {
		if it.EvidenceSeq > 0 {
			seqs = append(seqs, it.EvidenceSeq)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	rows, err := l.r.QueryContext(ctx, `SELECT seq, ts, kind, text FROM events WHERE seq IN (?`+strings.Repeat(",?", len(seqs)-1)+`)`, seqs...)
	if err != nil {
		return err
	}
	defer rows.Close()
	ev := map[int64]*Evidence{}
	for rows.Next() {
		var e Evidence
		var ts string
		if err := rows.Scan(&e.Seq, &ts, &e.Kind, &e.Text); err != nil {
			return err
		}
		e.TS, _ = time.Parse(tsLayout, ts)
		e.Text = redact.ClipHeadTail(e.Text, 300)
		ev[e.Seq] = &e
	}
	for i := range items {
		items[i].Evidence = ev[items[i].EvidenceSeq]
	}
	return rows.Err()
}

// Artifact is an effect with who produced it.
type Artifact struct {
	EffectView
	Tool      string `json:"tool"`
	TurnID    string `json:"turn_id"`
	TurnTitle string `json:"turn_title"`
	RunID     string `json:"run_id"`
	AgentID   string `json:"agent_id"`
	SiteID    string `json:"site_id"`
	AgentKind string `json:"agent_kind"`
	CWD       string `json:"cwd,omitempty"`
}

// ArtifactQuery filters ListArtifacts. Path is a path or glob with the
// clause semantics (no slash: file name; relative and $cwd: the turn's cwd;
// ** crosses directories); it only matches file effects unless Kinds says
// otherwise.
type ArtifactQuery struct {
	Kinds                   []string
	Path                    string
	AgentID, SiteID, TurnID string
	Since, Until            time.Time
	Limit                   int // default 50, max 1000
}

const artifactScanCap = 20000

func (l *EventLog) queryEffects(ctx context.Context, tail string, args ...any) ([]Artifact, error) {
	rows, err := l.r.QueryContext(ctx, `SELECT e.effect_id, e.seq, e.ts, e.kind, e.target, e.basename, coalesce(e.detail, ''), e.step_id, s.tool, s.turn_id, t.prompt, r.title, t.run_id, r.agent_id, r.site_id, r.agent_kind, t.cwd
		FROM effects e JOIN steps s USING (step_id) JOIN turns t ON t.turn_id = s.turn_id JOIN runs r ON r.run_id = t.run_id `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Artifact{}
	for rows.Next() {
		var a Artifact
		var ts, detail, prompt, title string
		if err := rows.Scan(&a.EffectID, &a.Seq, &ts, &a.Kind, &a.Target, &a.Basename, &detail, &a.StepID, &a.Tool, &a.TurnID, &prompt, &title, &a.RunID, &a.AgentID, &a.SiteID, &a.AgentKind, &a.CWD); err != nil {
			return nil, err
		}
		a.TS, _ = time.Parse(tsLayout, ts)
		if detail != "" {
			_ = json.Unmarshal([]byte(detail), &a.Detail)
		}
		a.TurnTitle = turnTitle(prompt, title)
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListArtifacts returns effects newest first (by seq).
func (l *EventLog) ListArtifacts(ctx context.Context, q ArtifactQuery) ([]Artifact, error) {
	var where []string
	var args []any
	kinds := q.Kinds
	if q.Path != "" && len(kinds) == 0 {
		kinds = []string{EffectFileWrite, EffectFileEdit}
	}
	if len(kinds) > 0 {
		for _, k := range kinds {
			if !effectKinds[k] {
				return nil, fmt.Errorf("unknown effect kind %q (file_write, file_edit, exec, git_commit, git_push, fetch)", k)
			}
			args = append(args, k)
		}
		where = append(where, "e.kind IN (?"+strings.Repeat(",?", len(kinds)-1)+")")
	}
	for _, f := range []struct{ col, v string }{{"r.agent_id", q.AgentID}, {"r.site_id", q.SiteID}, {"s.turn_id", q.TurnID}} {
		if f.v != "" {
			where, args = append(where, f.col+" = ?"), append(args, f.v)
		}
	}
	if !q.Since.IsZero() {
		where, args = append(where, "e.ts >= ?"), append(args, formatTS(q.Since))
	}
	if !q.Until.IsZero() {
		where, args = append(where, "e.ts < ?"), append(args, formatTS(q.Until))
	}
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	scan := limit
	if q.Path != "" {
		if _, err := globRegexp(strings.TrimPrefix(strings.TrimPrefix(q.Path, "$cwd"), "/")); err != nil {
			return nil, fmt.Errorf("path: %v", err)
		}
		// A loose SQL prefilter on the file name (GLOB), then the exact
		// clause matcher, which resolves relative targets against each
		// turn's cwd.
		base := path.Base(strings.TrimSuffix(q.Path, "/"))
		if !strings.HasSuffix(q.Path, "/") && !strings.Contains(base, "**") && base != "$cwd" {
			where, args = append(where, "e.basename GLOB ?"), append(args, base)
		}
		scan = artifactScanCap
	}
	tail := ""
	if len(where) > 0 {
		tail = "WHERE " + strings.Join(where, " AND ")
	}
	tail += fmt.Sprintf(" ORDER BY e.seq DESC LIMIT %d", scan)
	all, err := l.queryEffects(ctx, tail, args...)
	if err != nil {
		return nil, err
	}
	if q.Path == "" {
		return all, nil
	}
	out := []Artifact{}
	for _, a := range all {
		if matchPath(q.Path, a.Target, a.CWD) {
			out = append(out, a)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}
