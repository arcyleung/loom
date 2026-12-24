package trajectory

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"loom/internal/event"
	"loom/internal/redact"
	"path"
	"strings"
	"time"
)

// The checker evaluates contract clauses deterministically against the
// recorded effects of a turn. It runs inside the ingest transaction after
// each parse (so invariant violations appear within one scan, before any
// stenographer pass), when a contract is created or reviewed, and after the
// stenographer replaces a turn's inferred contracts.
//
// One checks row exists per (contract, agent, turn). For turn and step
// contracts that is one row; invariants and standing postconditions get one
// row per turn they apply to; invariant probes run per agent with turn_id ''.
// A row is only rewritten when its result, evidence or reason changes, and a
// change to fail appends a violation event.

type stepFact struct {
	ID  string
	Seq int64
	OK  *bool
}

type effectFact struct {
	Seq    int64
	StepID string
	Kind   string
	Target string
	Exit   *int
	OK     *bool
}

type turnFacts struct {
	TurnID, RunID, AgentID, SiteID string
	CWD, Branch, Outcome           string
	Started, Ended                 string
	SeqStart, SeqEnd               int64
	Steps                          []stepFact
	Effects                        []effectFact
}

func (f *turnFacts) ended() bool { return f.Ended != "" }

func loadTurnFacts(ctx context.Context, tx *sql.Tx, turnID string) (*turnFacts, error) {
	f := &turnFacts{TurnID: turnID}
	var seqStart, seqEnd sql.NullInt64
	var ended sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT t.run_id, r.agent_id, r.site_id, t.cwd, t.git_branch, t.outcome, t.started, t.ended, t.seq_start, t.seq_end
		FROM turns t JOIN runs r USING (run_id) WHERE t.turn_id = ?`, turnID).
		Scan(&f.RunID, &f.AgentID, &f.SiteID, &f.CWD, &f.Branch, &f.Outcome, &f.Started, &ended, &seqStart, &seqEnd)
	if err != nil {
		return nil, err
	}
	f.Ended, f.SeqStart, f.SeqEnd = ended.String, seqStart.Int64, seqEnd.Int64
	rows, err := tx.QueryContext(ctx, `SELECT step_id, seq, ok FROM steps WHERE turn_id = ? ORDER BY seq`, turnID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s stepFact
		var ok sql.NullBool
		if err := rows.Scan(&s.ID, &s.Seq, &ok); err != nil {
			rows.Close()
			return nil, err
		}
		if ok.Valid {
			s.OK = &ok.Bool
		}
		f.Steps = append(f.Steps, s)
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, `SELECT e.seq, e.step_id, e.kind, e.target, coalesce(e.detail, ''), s.ok FROM effects e JOIN steps s USING (step_id) WHERE s.turn_id = ? ORDER BY e.seq`, turnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e effectFact
		var detail string
		var ok sql.NullBool
		if err := rows.Scan(&e.Seq, &e.StepID, &e.Kind, &e.Target, &detail, &ok); err != nil {
			return nil, err
		}
		if ok.Valid {
			e.OK = &ok.Bool
		}
		if detail != "" {
			var d struct {
				Exit *int `json:"exit_code"`
			}
			if json.Unmarshal([]byte(detail), &d) == nil {
				e.Exit = d.Exit
			}
		}
		f.Effects = append(f.Effects, e)
	}
	return f, rows.Err()
}

// verdict is the outcome of one clause evaluation.
type verdict struct {
	Result string
	Seq    int64
	StepID string
	Reason string
	Detail map[string]any
}

// evalScope is the part of a turn a contract looks at: the whole turn, or one
// step for step contracts.
type evalScope struct {
	f         *turnFacts
	stepID    string
	effects   []effectFact
	ended     bool
	endSeq    int64
	lastSeq   int64
	invariant bool
}

func newEvalScope(f *turnFacts, c Contract) evalScope {
	s := evalScope{f: f, invariant: c.Kind == KindInvariant, ended: f.ended(), endSeq: f.SeqEnd, lastSeq: f.SeqStart}
	if c.Scope == ScopeStep {
		s.stepID = c.ScopeRef
		for _, st := range f.Steps {
			if st.ID == c.ScopeRef {
				s.endSeq, s.lastSeq = st.Seq, st.Seq
				s.ended = s.ended || st.OK != nil
			}
		}
	}
	for _, e := range f.Effects {
		if s.stepID == "" || e.StepID == s.stepID {
			s.effects = append(s.effects, e)
			s.endSeq = max(s.endSeq, e.Seq)
			s.lastSeq = max(s.lastSeq, e.Seq)
		}
	}
	if s.stepID == "" {
		for _, st := range f.Steps {
			s.lastSeq = max(s.lastSeq, st.Seq)
		}
	}
	if s.endSeq == 0 {
		s.endSeq = s.lastSeq
	}
	return s
}

// presence is the verdict for "must happen" clauses that did not (yet).
func (s evalScope) presence(what string) verdict {
	if s.ended {
		return verdict{Result: ResultFail, Seq: s.endSeq, Reason: what + " (ended without it)"}
	}
	return verdict{Result: ResultUnknown, Seq: s.lastSeq, Reason: what + " yet; still running"}
}

// absence is the verdict for "must not happen" clauses that did not.
func (s evalScope) absence(what string) verdict {
	switch {
	case s.ended:
		return verdict{Result: ResultPass, Seq: s.endSeq, Reason: what}
	case s.invariant:
		return verdict{Result: ResultPass, Seq: s.lastSeq, Reason: what + " so far"}
	}
	return verdict{Result: ResultUnknown, Seq: s.lastSeq, Reason: what + " so far; still running"}
}

func isFileEffect(kind string) bool { return kind == EffectFileWrite || kind == EffectFileEdit }

func normalizeCommand(s string) string { return strings.Join(strings.Fields(s), " ") }

func expandCWD(p, cwd string) (string, bool) {
	if rest, ok := strings.CutPrefix(p, "$cwd"); ok {
		if cwd == "" {
			return "", false
		}
		return cwd + rest, true
	}
	return p, true
}

// resolveTarget makes an effect path absolute against the turn's cwd.
func resolveTarget(target, cwd string) (string, bool) {
	if path.IsAbs(target) {
		return path.Clean(target), true
	}
	if cwd == "" {
		return target, false
	}
	return path.Join(cwd, target), true
}

// matchPath matches an effect path against a clause glob. A glob without a
// slash matches the file name; a relative glob is relative to the turn's cwd.
func matchPath(glob, target, cwd string) bool {
	if !strings.Contains(glob, "/") {
		re, err := globRegexp(glob)
		return err == nil && re.MatchString(path.Base(target))
	}
	dirGlob := strings.HasSuffix(glob, "/")
	g, ok := expandCWD(glob, cwd)
	if !ok {
		return false
	}
	t, _ := resolveTarget(target, cwd)
	if !path.IsAbs(g) {
		if cwd != "" {
			g = path.Join(cwd, g)
		} else if path.IsAbs(t) {
			return false
		}
	}
	g = path.Clean(g)
	if dirGlob {
		g += "/**"
	}
	re, err := globRegexp(g)
	if err == nil && re.MatchString(path.Clean(t)) {
		return true
	}
	// A relative glob may be relative to a different root than the turn's
	// cwd, typically a git worktree under it (.claude/worktrees/<name>/) or
	// the repository root when the agent cd'd into a subdirectory. Accept a
	// target that ends with the glob's path.
	if rel := path.Clean(glob); !path.IsAbs(rel) && !strings.HasPrefix(glob, "$cwd") && !strings.HasPrefix(rel, "..") {
		if dirGlob {
			rel += "/**"
		}
		if re, err := globRegexp("**/" + rel); err == nil {
			return re.MatchString(path.Clean(t))
		}
	}
	return false
}

// shellMention finds a shell command in scope whose text names the file a
// glob points at. Programs a command runs (python heredocs, build tools)
// write files Loom cannot observe, so a missing write is unknown, not a
// failure, when such a command mentions the file.
func shellMention(effects []effectFact, glob string) *effectFact {
	name := path.Base(strings.TrimSuffix(glob, "/"))
	if name == "" || name == "." || name == "/" || strings.ContainsAny(name, "*?[") {
		return nil
	}
	for i, e := range effects {
		if e.Kind == EffectExec && strings.Contains(e.Target, name) {
			return &effects[i]
		}
	}
	return nil
}

func effectExitOK(e effectFact) (bool, string) {
	if e.Exit != nil {
		return *e.Exit == 0, fmt.Sprintf("exit %d", *e.Exit)
	}
	if e.OK != nil {
		if *e.OK {
			return true, "ok"
		}
		return false, "failed"
	}
	return false, "no result"
}

// evalClause evaluates one non-probe clause.
func evalClause(c Clause, s evalScope) verdict {
	f := s.f
	switch c.Kind {
	case ClauseFileWritten:
		for _, e := range s.effects {
			if isFileEffect(e.Kind) && matchPath(c.Str, e.Target, f.CWD) {
				return verdict{Result: ResultPass, Seq: e.Seq, StepID: e.StepID, Reason: e.Kind + " " + e.Target}
			}
		}
		if s.ended {
			if e := shellMention(s.effects, c.Str); e != nil {
				return verdict{Result: ResultUnknown, Seq: e.Seq, StepID: e.StepID,
					Reason: "no observed write to " + c.Str + "; a shell command names it (" + redact.ClipHead(e.Target, 80) + "), and writes made inside scripts are not observable"}
			}
		}
		return s.presence("no write to " + c.Str)
	case ClauseFileUnchanged:
		for _, e := range s.effects {
			if isFileEffect(e.Kind) && matchPath(c.Str, e.Target, f.CWD) {
				return verdict{Result: ResultFail, Seq: e.Seq, StepID: e.StepID, Reason: e.Kind + " " + e.Target}
			}
		}
		return s.absence(c.Str + " not written")
	case ClauseWritesWithin:
		dir, ok := expandCWD(c.Str, f.CWD)
		if !ok {
			return verdict{Result: ResultUnknown, Seq: s.lastSeq, Reason: "$cwd is not recorded for this turn"}
		}
		if !path.IsAbs(dir) {
			if f.CWD == "" {
				return verdict{Result: ResultUnknown, Seq: s.lastSeq, Reason: "relative directory but no cwd recorded"}
			}
			dir = path.Join(f.CWD, dir)
		}
		dir = path.Clean(dir)
		n := 0
		for _, e := range s.effects {
			if !isFileEffect(e.Kind) {
				continue
			}
			t, ok := resolveTarget(e.Target, f.CWD)
			if !ok {
				return verdict{Result: ResultUnknown, Seq: e.Seq, StepID: e.StepID, Reason: "relative path " + e.Target + " but no cwd recorded"}
			}
			if t != dir && !strings.HasPrefix(t, strings.TrimSuffix(dir, "/")+"/") {
				return verdict{Result: ResultFail, Seq: e.Seq, StepID: e.StepID, Reason: e.Kind + " " + t + " is outside " + dir}
			}
			n++
		}
		return s.absence(fmt.Sprintf("%d file writes, all within %s", n, dir))
	case ClauseCommandRan, ClauseCommandSucceeds:
		needle := normalizeCommand(c.Str)
		var last *effectFact
		for i, e := range s.effects {
			if e.Kind == EffectExec && strings.Contains(normalizeCommand(e.Target), needle) {
				last = &s.effects[i]
				if c.Kind == ClauseCommandRan {
					return verdict{Result: ResultPass, Seq: e.Seq, StepID: e.StepID, Reason: "ran: " + redact.ClipHead(e.Target, 200)}
				}
			}
		}
		if last == nil {
			return s.presence("no command matching " + c.Str)
		}
		ok, how := effectExitOK(*last)
		v := verdict{Seq: last.Seq, StepID: last.StepID, Reason: how + ": " + redact.ClipHead(last.Target, 200)}
		switch {
		case ok:
			v.Result = ResultPass
		case s.ended:
			v.Result = ResultFail
		default:
			v.Result, v.Reason = ResultUnknown, "last run "+v.Reason+"; still running"
		}
		return v
	case ClauseNoCommand:
		needle := normalizeCommand(c.Str)
		for _, e := range s.effects {
			if e.Kind != EffectExec {
				continue
			}
			cmd := normalizeCommand(e.Target)
			if (c.Re != nil && c.Re.MatchString(e.Target)) || (c.Re == nil && strings.Contains(cmd, needle)) {
				return verdict{Result: ResultFail, Seq: e.Seq, StepID: e.StepID, Reason: "ran: " + redact.ClipHead(e.Target, 200)}
			}
		}
		return s.absence("no matching command")
	case ClauseMinEffects:
		counts := map[string]int{}
		var reached int64
		for _, e := range s.effects {
			if need, ok := c.Counts[e.Kind]; ok && counts[e.Kind] < need {
				counts[e.Kind]++
				reached = max(reached, e.Seq)
			}
		}
		var short []string
		for _, k := range sortedKeys(c.Counts) {
			if counts[k] < c.Counts[k] {
				short = append(short, fmt.Sprintf("%s %d/%d", k, counts[k], c.Counts[k]))
			}
		}
		if len(short) == 0 {
			if reached == 0 {
				reached = s.lastSeq
			}
			return verdict{Result: ResultPass, Seq: reached, Reason: "minimum effects reached"}
		}
		return s.presence(strings.Join(short, ", "))
	case ClauseMaxEffects:
		counts := map[string]int{}
		for _, e := range s.effects {
			if limit, ok := c.Counts[e.Kind]; ok {
				counts[e.Kind]++
				if counts[e.Kind] > limit {
					return verdict{Result: ResultFail, Seq: e.Seq, StepID: e.StepID, Reason: fmt.Sprintf("%s #%d exceeds %d: %s", e.Kind, counts[e.Kind], limit, redact.ClipHead(e.Target, 200))}
				}
			}
		}
		return s.absence("within effect limits")
	case ClauseBranchIs:
		if f.Branch == "" {
			return verdict{Result: ResultUnknown, Seq: f.SeqStart, Reason: "branch not recorded at turn start"}
		}
		if f.Branch == c.Str {
			return verdict{Result: ResultPass, Seq: f.SeqStart, Reason: "branch " + f.Branch}
		}
		return verdict{Result: ResultFail, Seq: f.SeqStart, Reason: "branch is " + f.Branch}
	}
	return verdict{Result: ResultUnknown, Reason: "unsupported clause " + c.Kind}
}

// checkSubject is what a checks row is about.
type checkSubject struct {
	AgentID, SiteID, TurnID string
}

// storeCheck upserts the checks row of (contract, subject) when the verdict
// changed, and logs a violation event when it changed to fail. force rewrites
// checked_at and attempts even when nothing changed (probe runs).
func storeCheck(ctx context.Context, tx *sql.Tx, ins *eventInserter, c Contract, subj checkSubject, v verdict, attempts int, force bool) error {
	var id int64
	var oldResult, oldReason, oldStep string
	var oldSeq sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT check_id, result, evidence_seq, reason, step_id FROM checks WHERE contract_id = ? AND agent_id = ? AND turn_id = ?`, c.ID, subj.AgentID, subj.TurnID).
		Scan(&id, &oldResult, &oldSeq, &oldReason, &oldStep)
	exists := err == nil
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	var seq any
	if v.Seq > 0 {
		seq = v.Seq
	}
	var detail any
	if len(v.Detail) > 0 {
		b, _ := json.Marshal(v.Detail)
		detail = string(b)
	}
	v.Reason = redact.ClipHead(v.Reason, 500)
	now := formatTS(time.Now())
	if exists {
		if !force && oldResult == v.Result && oldSeq.Int64 == v.Seq && oldReason == v.Reason && oldStep == v.StepID {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE checks SET result=?, evidence_seq=?, reason=?, step_id=?, detail=?, attempts=?, site_id=?, checked_at=? WHERE check_id=?`,
			v.Result, seq, v.Reason, v.StepID, detail, attempts, subj.SiteID, now, id); err != nil {
			return err
		}
	} else {
		res, err := tx.ExecContext(ctx, `INSERT INTO checks (contract_id, agent_id, site_id, turn_id, step_id, result, evidence_seq, reason, detail, attempts, checked_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			c.ID, subj.AgentID, subj.SiteID, subj.TurnID, v.StepID, v.Result, seq, v.Reason, detail, attempts, now)
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
	}
	if v.Result == ResultFail && oldResult != ResultFail {
		attrs := map[string]any{"contract_id": c.ID, "check_id": id, "contract_kind": c.Kind, "scope": c.Scope, "clause": json.RawMessage(c.Clause)}
		if subj.TurnID != "" {
			attrs["turn_id"] = subj.TurnID
		}
		if v.StepID != "" {
			attrs["step_id"] = v.StepID
		}
		if v.Seq > 0 {
			attrs["evidence_seq"] = v.Seq
		}
		if _, err := ins.insert(ctx, event.Event{SiteID: subj.SiteID, AgentID: subj.AgentID, Kind: EventViolation, Source: "checker", Text: c.Kind + " " + string(c.Clause) + " failed: " + v.Reason, Attrs: attrs}); err != nil {
			return err
		}
	}
	return nil
}

// contractActive says whether a contract is evaluated at all: rejected ones
// never are, and invariants only once a human wrote or accepted them.
func contractActive(c Contract) bool {
	if c.Status == StatusRejected || c.clause.Kind == "" {
		return false
	}
	if c.Kind == KindInvariant {
		return c.Status == StatusAccepted || c.Status == StatusEdited
	}
	return true
}

// standing reports agent/site/global contracts, which apply to many turns.
func standing(c Contract) bool {
	return c.Scope == ScopeAgent || c.Scope == ScopeSite || c.Scope == ScopeGlobal
}

// appliesToTurn decides whether a contract is checked on a turn.
func appliesToTurn(c Contract, f *turnFacts) bool {
	if !contractActive(c) {
		return false
	}
	switch c.Scope {
	case ScopeTurn:
		return c.ScopeRef == f.TurnID
	case ScopeStep:
		return c.TurnID == f.TurnID
	case ScopeAgent:
		if c.ScopeRef != f.AgentID {
			return false
		}
	case ScopeSite:
		if c.ScopeRef != f.SiteID {
			return false
		}
	}
	// Standing contracts do not judge turns that ended (in head order)
	// before they existed,
	// and invariant probes run on a timer per agent, not per turn.
	if c.Kind == KindInvariant && c.clause.Kind == ClauseProbe {
		return false
	}
	return !f.ended() || f.SeqEnd > c.CreatedSeq
}

// evalContractOnTurn evaluates and stores one contract on one turn. Probe
// clauses get an unknown row that the prober fills in once the turn ended;
// an existing probe result is never reset by a re-check.
func evalContractOnTurn(ctx context.Context, tx *sql.Tx, ins *eventInserter, c Contract, f *turnFacts) error {
	subj := checkSubject{AgentID: f.AgentID, SiteID: f.SiteID, TurnID: f.TurnID}
	if c.clause.Kind == ClauseProbe {
		var one int
		if tx.QueryRowContext(ctx, `SELECT 1 FROM checks WHERE contract_id = ? AND agent_id = ? AND turn_id = ?`, c.ID, subj.AgentID, subj.TurnID).Scan(&one) == nil {
			return nil
		}
		return storeCheck(ctx, tx, ins, c, subj, verdict{Result: ResultUnknown, Seq: f.SeqStart, Reason: "probe runs when the turn ends"}, 0, false)
	}
	return storeCheck(ctx, tx, ins, c, subj, evalClause(c.clause, newEvalScope(f, c)), 0, false)
}

func queryContracts(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]Contract, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+contractColumns+` FROM contracts WHERE `+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Contract
	for rows.Next() {
		c, err := scanContract(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// checkTurnsTx re-checks every contract that applies to the given turns.
func checkTurnsTx(ctx context.Context, tx *sql.Tx, ins *eventInserter, turnIDs []string) error {
	seen := map[string]bool{}
	for _, id := range turnIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		f, err := loadTurnFacts(ctx, tx, id)
		if err == sql.ErrNoRows {
			continue
		} else if err != nil {
			return err
		}
		cs, err := queryContracts(ctx, tx, `status <> ? AND ((scope = ? AND scope_ref = ?) OR (scope = ? AND turn_id = ?) OR (scope = ? AND scope_ref = ?) OR (scope = ? AND scope_ref = ?) OR scope = ?)`,
			StatusRejected, ScopeTurn, id, ScopeStep, id, ScopeAgent, f.AgentID, ScopeSite, f.SiteID, ScopeGlobal)
		if err != nil {
			return err
		}
		for _, c := range cs {
			if appliesToTurn(c, f) {
				if err := evalContractOnTurn(ctx, tx, ins, c, f); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// checkContractTx checks a new or edited contract on the turns it applies to
// now: its own turn, or the running turns of the matching agents.
func checkContractTx(ctx context.Context, tx *sql.Tx, ins *eventInserter, c Contract) error {
	if !contractActive(c) {
		return nil
	}
	var turnIDs []string
	switch c.Scope {
	case ScopeTurn:
		turnIDs = []string{c.ScopeRef}
	case ScopeStep:
		turnIDs = []string{c.TurnID}
	default:
		q := `SELECT t.turn_id FROM turns t JOIN runs r USING (run_id) WHERE t.outcome = ?`
		args := []any{OutcomeRunning}
		switch c.Scope {
		case ScopeAgent:
			q += ` AND r.agent_id = ?`
			args = append(args, c.ScopeRef)
		case ScopeSite:
			q += ` AND r.site_id = ?`
			args = append(args, c.ScopeRef)
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			turnIDs = append(turnIDs, id)
		}
		rows.Close()
	}
	for _, id := range turnIDs {
		f, err := loadTurnFacts(ctx, tx, id)
		if err == sql.ErrNoRows {
			continue
		} else if err != nil {
			return err
		}
		if appliesToTurn(c, f) {
			if err := evalContractOnTurn(ctx, tx, ins, c, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// touchedTurns lists the turns parser operations wrote to.
func touchedTurns(ops []trajOp) []string {
	var out []string
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, op := range ops {
		switch op.Kind {
		case EventTurnStart, EventTurnEnd, "turn_summary":
			add(op.Turn.ID)
		case EventStep, "step_result":
			add(op.Step.TurnID)
		case EventArtifact:
			add(op.Effect.TurnID)
		}
	}
	return out
}

// CheckView is a checks row with its contract.
type CheckView struct {
	ID          int64           `json:"check_id"`
	ContractID  string          `json:"contract_id"`
	AgentID     string          `json:"agent_id,omitempty"`
	SiteID      string          `json:"site_id,omitempty"`
	TurnID      string          `json:"turn_id,omitempty"`
	StepID      string          `json:"step_id,omitempty"`
	Result      string          `json:"result"`
	EvidenceSeq int64           `json:"evidence_seq,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Detail      map[string]any  `json:"detail,omitempty"`
	Attempts    int             `json:"attempts,omitempty"`
	CheckedAt   time.Time       `json:"checked_at"`
	Kind        string          `json:"contract_kind"`
	Scope       string          `json:"scope"`
	ScopeRef    string          `json:"scope_ref,omitempty"`
	Clause      json.RawMessage `json:"clause"`
	Status      string          `json:"contract_status"`
	Author      string          `json:"author"`
}

// CheckQuery filters ListChecks. Results are newest first.
type CheckQuery struct {
	Result, AgentID, TurnID, ContractID string
	Since                               time.Time
	Limit                               int
}

func (l *EventLog) ListChecks(ctx context.Context, q CheckQuery) ([]CheckView, error) {
	var where []string
	var args []any
	for _, f := range []struct{ col, v string }{{"ch.result", q.Result}, {"ch.agent_id", q.AgentID}, {"ch.turn_id", q.TurnID}, {"ch.contract_id", q.ContractID}} {
		if f.v != "" {
			where = append(where, f.col+" = ?")
			args = append(args, f.v)
		}
	}
	if !q.Since.IsZero() {
		where = append(where, "ch.checked_at >= ?")
		args = append(args, formatTS(q.Since))
	}
	query := `SELECT ch.check_id, ch.contract_id, ch.agent_id, ch.site_id, ch.turn_id, ch.step_id, ch.result, coalesce(ch.evidence_seq, 0), ch.reason, coalesce(ch.detail, ''), ch.attempts, ch.checked_at,
		c.kind, c.scope, c.scope_ref, c.clause, c.status, c.author FROM checks ch JOIN contracts c USING (contract_id)`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	query += fmt.Sprintf(" ORDER BY ch.checked_at DESC, ch.check_id DESC LIMIT %d", limit)
	rows, err := l.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CheckView{}
	for rows.Next() {
		var v CheckView
		var detail, checked, clause string
		if err := rows.Scan(&v.ID, &v.ContractID, &v.AgentID, &v.SiteID, &v.TurnID, &v.StepID, &v.Result, &v.EvidenceSeq, &v.Reason, &detail, &v.Attempts, &checked, &v.Kind, &v.Scope, &v.ScopeRef, &clause, &v.Status, &v.Author); err != nil {
			return nil, err
		}
		v.Clause = json.RawMessage(clause)
		v.CheckedAt, _ = time.Parse(tsLayout, checked)
		if detail != "" {
			_ = json.Unmarshal([]byte(detail), &v.Detail)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
