package trajectory

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"loom/internal/event"
	"loom/internal/redact"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Contracts are small JSON predicates (clauses) about a step, a turn, or an
// agent/site/everything, written by humans or (later) inferred by the
// stenographer. The checker (checker.go) evaluates them deterministically
// into checks. See docs/stenographer-spec.md, "Clause vocabulary".

const contractsSchema = `
CREATE TABLE IF NOT EXISTS contracts (
  contract_id    TEXT PRIMARY KEY,
  scope          TEXT NOT NULL,
  scope_ref      TEXT NOT NULL DEFAULT '',
  turn_id        TEXT NOT NULL DEFAULT '',
  kind           TEXT NOT NULL,
  clause         TEXT NOT NULL,
  text           TEXT NOT NULL DEFAULT '',
  note           TEXT NOT NULL DEFAULT '',
  author         TEXT NOT NULL,
  backend        TEXT,
  model          TEXT,
  prompt_version TEXT,
  status         TEXT NOT NULL,
  reviewed_by    TEXT NOT NULL DEFAULT '',
  created        TEXT NOT NULL,
  created_seq    INTEGER NOT NULL DEFAULT 0,
  updated        TEXT NOT NULL,
  transcribed_at TEXT,
  steno_job_id   TEXT
);
CREATE INDEX IF NOT EXISTS contracts_scope ON contracts(scope, scope_ref, status);
CREATE INDEX IF NOT EXISTS contracts_turn ON contracts(turn_id);
CREATE TABLE IF NOT EXISTS checks (
  check_id     INTEGER PRIMARY KEY AUTOINCREMENT,
  contract_id  TEXT NOT NULL,
  agent_id     TEXT NOT NULL DEFAULT '',
  site_id      TEXT NOT NULL DEFAULT '',
  turn_id      TEXT NOT NULL DEFAULT '',
  step_id      TEXT NOT NULL DEFAULT '',
  result       TEXT NOT NULL,
  evidence_seq INTEGER,
  reason       TEXT NOT NULL DEFAULT '',
  detail       TEXT,
  attempts     INTEGER NOT NULL DEFAULT 0,
  checked_at   TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS checks_subject ON checks(contract_id, agent_id, turn_id);
CREATE INDEX IF NOT EXISTS checks_result ON checks(result, checked_at);
CREATE INDEX IF NOT EXISTS checks_turn ON checks(turn_id);
CREATE INDEX IF NOT EXISTS checks_agent ON checks(agent_id, checked_at);
`

// Contract scopes, kinds, statuses and check results.
const (
	ScopeStep   = "step"
	ScopeTurn   = "turn"
	ScopeAgent  = "agent"
	ScopeSite   = "site"
	ScopeGlobal = "global"

	KindPre       = "pre"
	KindPost      = "post"
	KindExpects   = "expects" // legacy step expectation; behaves like post
	KindInvariant = "invariant"
	KindInput     = "input"
	KindOutput    = "output"
	KindError     = "error"

	StatusInferred = "inferred"
	StatusAccepted = "accepted"
	StatusRejected = "rejected"
	StatusEdited   = "edited"

	ResultPass    = "pass"
	ResultFail    = "fail"
	ResultUnknown = "unknown"

	EventViolation = "violation"
	EventContract  = "contract"
)

// Clause kinds.
const (
	ClauseFileWritten     = "file_written"
	ClauseFileUnchanged   = "file_unchanged"
	ClauseWritesWithin    = "writes_within"
	ClauseCommandRan      = "command_ran"
	ClauseCommandSucceeds = "command_succeeds"
	ClauseNoCommand       = "no_command"
	ClauseMinEffects      = "min_effects"
	ClauseMaxEffects      = "max_effects"
	ClauseBranchIs        = "branch_is"
	ClauseProbe           = "probe"
)

var clauseKinds = []string{ClauseFileWritten, ClauseFileUnchanged, ClauseWritesWithin, ClauseCommandRan, ClauseCommandSucceeds, ClauseNoCommand, ClauseMinEffects, ClauseMaxEffects, ClauseBranchIs, ClauseProbe}

var effectKinds = map[string]bool{EffectFileWrite: true, EffectFileEdit: true, EffectExec: true, EffectGitCommit: true, EffectGitPush: true, EffectFetch: true}

const (
	MaxClauseString = 1024
	maxClauseBytes  = 4096
	maxContractNote = 500
	maxContractText = 500
)

// Clause is one validated predicate.
type Clause struct {
	Kind   string
	Str    string         // path/glob, dir, substring, branch
	Re     *regexp.Regexp // no_command given as /regex/
	Counts map[string]int // min_effects / max_effects
	Probe  *ProbeSpec
}

// ParseClause validates a clause such as {"file_written": "serve.sh"}.
// Unknown kinds and malformed arguments are errors.
func ParseClause(raw json.RawMessage) (Clause, error) {
	if len(raw) > maxClauseBytes {
		return Clause{}, fmt.Errorf("clause is larger than %d bytes", maxClauseBytes)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) != 1 {
		return Clause{}, fmt.Errorf("a clause is a JSON object with exactly one key, one of %s", strings.Join(clauseKinds, ", "))
	}
	var c Clause
	var arg json.RawMessage
	for k, v := range obj {
		c.Kind, arg = k, v
	}
	str := func() error {
		if err := json.Unmarshal(arg, &c.Str); err != nil {
			return fmt.Errorf("%s expects a string", c.Kind)
		}
		switch {
		case strings.TrimSpace(c.Str) == "":
			return fmt.Errorf("%s: value is required", c.Kind)
		case len(c.Str) > MaxClauseString:
			return fmt.Errorf("%s: value is longer than %d bytes", c.Kind, MaxClauseString)
		case !utf8.ValidString(c.Str) || HasControl(c.Str):
			return fmt.Errorf("%s: value must not contain control characters", c.Kind)
		}
		return nil
	}
	switch c.Kind {
	case ClauseFileWritten, ClauseFileUnchanged, ClauseWritesWithin:
		if err := str(); err != nil {
			return c, err
		}
		if strings.HasPrefix(c.Str, "$") && c.Str != "$cwd" && !strings.HasPrefix(c.Str, "$cwd/") {
			return c, fmt.Errorf("%s: only $cwd may be used as a variable", c.Kind)
		}
		if c.Kind != ClauseWritesWithin {
			if _, err := globRegexp(c.Str); err != nil {
				return c, fmt.Errorf("%s: %v", c.Kind, err)
			}
		}
	case ClauseCommandRan, ClauseCommandSucceeds, ClauseBranchIs:
		if err := str(); err != nil {
			return c, err
		}
	case ClauseNoCommand:
		if err := str(); err != nil {
			return c, err
		}
		if len(c.Str) >= 2 && strings.HasPrefix(c.Str, "/") && strings.HasSuffix(c.Str, "/") {
			re, err := regexp.Compile(c.Str[1 : len(c.Str)-1])
			if err != nil {
				return c, fmt.Errorf("no_command: invalid regex: %v", err)
			}
			c.Re = re
		}
	case ClauseMinEffects, ClauseMaxEffects:
		if err := json.Unmarshal(arg, &c.Counts); err != nil || len(c.Counts) == 0 {
			return c, fmt.Errorf(`%s expects an object of effect kind to count, e.g. {"git_commit": 1}`, c.Kind)
		}
		for k, n := range c.Counts {
			if !effectKinds[k] {
				return c, fmt.Errorf("%s: unknown effect kind %q (file_write, file_edit, exec, git_commit, git_push, fetch)", c.Kind, k)
			}
			if n < 0 || n > 10000 {
				return c, fmt.Errorf("%s: count for %s must be 0-10000", c.Kind, k)
			}
		}
	case ClauseProbe:
		p, err := ParseProbe(arg)
		if err != nil {
			return c, fmt.Errorf("probe: %w", err)
		}
		c.Probe = &p
	default:
		return c, fmt.Errorf("unknown clause %q; allowed: %s", c.Kind, strings.Join(clauseKinds, ", "))
	}
	return c, nil
}

// canonicalClause is the stored form of a validated clause ("" for none).
func canonicalClause(c Clause) json.RawMessage {
	if c.Kind == "" {
		return nil
	}
	b, _ := json.Marshal(c)
	return b
}

// MarshalJSON writes the canonical clause.
func (c Clause) MarshalJSON() ([]byte, error) {
	var arg any
	switch c.Kind {
	case ClauseMinEffects, ClauseMaxEffects:
		arg = c.Counts
	case ClauseProbe:
		arg = c.Probe
	default:
		arg = c.Str
	}
	return json.Marshal(map[string]any{c.Kind: arg})
}

// clauseAllowed says which clause kinds make sense for which contract kinds.
// Preconditions and inputs can only be checked against state recorded at
// turn start, so only branch_is (no live probes). Invariants must hold
// throughout, so "must happen" clauses are refused there. Outputs behave like
// postconditions. Errors are mostly descriptive; a clause there is judged
// like a postcondition (e.g. no_command "git push" when tests fail), without
// probes.
func clauseAllowed(contractKind, clauseKind string) error {
	switch contractKind {
	case KindPre, KindInput:
		if clauseKind != ClauseBranchIs {
			return fmt.Errorf("%s clauses can only use branch_is (state recorded at turn start)", contractKind)
		}
	case KindError:
		if clauseKind == ClauseBranchIs || clauseKind == ClauseProbe {
			return fmt.Errorf("error clauses cannot use branch_is or probe")
		}
	case KindInvariant:
		switch clauseKind {
		case ClauseFileUnchanged, ClauseWritesWithin, ClauseNoCommand, ClauseMaxEffects, ClauseProbe:
		default:
			return fmt.Errorf("invariants can use file_unchanged, writes_within, no_command, max_effects or probe, not %s", clauseKind)
		}
	case KindPost, KindExpects, KindOutput:
		if clauseKind == ClauseBranchIs {
			return fmt.Errorf("branch_is is only checked as a precondition")
		}
	}
	return nil
}

// scopeKinds lists the contract kinds each scope accepts. Agent, site and
// global post contracts are standing postconditions: they apply to every turn
// of the matching agents that ends after the contract was created.
// Turns and steps take the six design-by-contract kinds (input, output,
// pre, post, invariant, error); steps also keep the legacy expects.
var scopeKinds = map[string][]string{
	ScopeStep:   {KindInput, KindOutput, KindPre, KindPost, KindInvariant, KindError, KindExpects},
	ScopeTurn:   {KindInput, KindOutput, KindPre, KindPost, KindInvariant, KindError},
	ScopeAgent:  {KindInvariant, KindPost},
	ScopeSite:   {KindInvariant, KindPost},
	ScopeGlobal: {KindInvariant, KindPost},
}

// Contract is one stored contract record.
type Contract struct {
	ID            string          `json:"contract_id"`
	Scope         string          `json:"scope"`
	ScopeRef      string          `json:"scope_ref,omitempty"`
	TurnID        string          `json:"turn_id,omitempty"`
	Kind          string          `json:"kind"`
	Text          string          `json:"text,omitempty"`
	Clause        json.RawMessage `json:"clause"` // null for a descriptive item
	Note          string          `json:"note,omitempty"`
	Author        string          `json:"author"`
	Status        string          `json:"status"`
	ReviewedBy    string          `json:"reviewed_by,omitempty"`
	Backend       string          `json:"backend,omitempty"`
	Model         string          `json:"model,omitempty"`
	PromptVersion string          `json:"prompt_version,omitempty"`
	TranscribedAt *time.Time      `json:"transcribed_at,omitempty"`
	StenoJobID    string          `json:"steno_job_id,omitempty"`
	Created       time.Time       `json:"created"`
	CreatedSeq    int64           `json:"created_seq"`
	Updated       time.Time       `json:"updated"`
	clause        Clause
}

// ContractInput is a new contract before it is stored.
// Text is the one-line human-readable statement; Clause is optional (a
// contract with only text is descriptive and never checked), but at least one
// of them is required.
type ContractInput struct {
	Scope    string          `json:"scope"`
	ScopeRef string          `json:"scope_ref"`
	Kind     string          `json:"kind"`
	Text     string          `json:"text,omitempty"`
	Clause   json.RawMessage `json:"clause"`
	Note     string          `json:"note,omitempty"`
}

// hasClause reports a non-empty, non-null clause.
func hasClause(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return t != "" && t != "null"
}

// StenoMeta identifies the stenographer job that inferred contracts.
type StenoMeta struct {
	JobID         string
	Backend       string
	Model         string
	PromptVersion string
	TranscribedAt time.Time
}

// ErrNotFound is returned for unknown contract ids.
var ErrNotFound = errors.New("not found")

func newContractID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "c-" + hex.EncodeToString(b)
}

var humanNameRe = regexp.MustCompile(`^[A-Za-z0-9_.@:-]{1,64}$`)

// HumanAuthor formats the author of a human contract or review.
func HumanAuthor(who string) string {
	who = strings.TrimSpace(who)
	if !humanNameRe.MatchString(who) {
		who = "web"
	}
	return "human:" + who
}

// validateContract checks scope, kind and clause, resolves turn_id for turn
// and step scopes, and returns the canonical clause.
func validateContract(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, in ContractInput) (Clause, string, error) {
	kinds, ok := scopeKinds[in.Scope]
	if !ok {
		return Clause{}, "", fmt.Errorf("scope must be one of step, turn, agent, site, global")
	}
	if !containsString(kinds, in.Kind) {
		return Clause{}, "", fmt.Errorf("a %s contract must have kind %s", in.Scope, strings.Join(kinds, " or "))
	}
	if len(in.Note) > maxContractNote || HasControl(strings.ReplaceAll(in.Note, "\n", " ")) {
		return Clause{}, "", fmt.Errorf("note must be at most %d bytes of text", maxContractNote)
	}
	text := strings.TrimSpace(in.Text)
	if len(text) > maxContractText || HasControl(text) {
		return Clause{}, "", fmt.Errorf("text must be one line of at most %d bytes", maxContractText)
	}
	var c Clause
	if hasClause(in.Clause) {
		var err error
		if c, err = ParseClause(in.Clause); err != nil {
			return c, "", err
		}
		if err := clauseAllowed(in.Kind, c.Kind); err != nil {
			return c, "", err
		}
		if c.Kind == ClauseProbe && in.Kind == KindInvariant && (in.Scope == ScopeTurn || in.Scope == ScopeStep) {
			return c, "", fmt.Errorf("probe invariants run per agent: use an agent, site or global scope")
		}
	} else if text == "" {
		return c, "", fmt.Errorf("a contract needs text, a clause, or both")
	}
	turnID := ""
	switch in.Scope {
	case ScopeGlobal:
		if in.ScopeRef != "" {
			return c, "", fmt.Errorf("global contracts have no scope_ref")
		}
	case ScopeTurn:
		if q.QueryRowContext(ctx, `SELECT turn_id FROM turns WHERE turn_id = ?`, in.ScopeRef).Scan(&turnID) != nil {
			return c, "", fmt.Errorf("no turn %q", in.ScopeRef)
		}
	case ScopeStep:
		if q.QueryRowContext(ctx, `SELECT turn_id FROM steps WHERE step_id = ?`, in.ScopeRef).Scan(&turnID) != nil {
			return c, "", fmt.Errorf("no step %q", in.ScopeRef)
		}
	case ScopeAgent:
		if !strings.HasPrefix(in.ScopeRef, "agent-") {
			return c, "", fmt.Errorf("scope_ref must be an agent_id (agent-<hex>)")
		}
	case ScopeSite:
		if in.ScopeRef == "" {
			return c, "", fmt.Errorf("scope_ref must be a site id")
		}
	}
	return c, turnID, nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

const contractColumns = `contract_id, scope, scope_ref, turn_id, kind, clause, text, note, author, status, reviewed_by, coalesce(backend,''), coalesce(model,''), coalesce(prompt_version,''), coalesce(transcribed_at,''), coalesce(steno_job_id,''), created, created_seq, updated`

type rowScanner interface{ Scan(...any) error }

func scanContract(r rowScanner) (Contract, error) {
	var c Contract
	var clause, transcribed, created, updated string
	if err := r.Scan(&c.ID, &c.Scope, &c.ScopeRef, &c.TurnID, &c.Kind, &clause, &c.Text, &c.Note, &c.Author, &c.Status, &c.ReviewedBy, &c.Backend, &c.Model, &c.PromptVersion, &transcribed, &c.StenoJobID, &created, &c.CreatedSeq, &updated); err != nil {
		return c, err
	}
	if clause != "" {
		c.Clause = json.RawMessage(clause)
		c.clause, _ = ParseClause(c.Clause)
	}
	if transcribed != "" {
		t, _ := time.Parse(tsLayout, transcribed)
		c.TranscribedAt = &t
	}
	c.Created, _ = time.Parse(tsLayout, created)
	c.Updated, _ = time.Parse(tsLayout, updated)
	return c, nil
}

func insertContractTx(ctx context.Context, tx *sql.Tx, c Contract, meta *StenoMeta) error {
	var backend, model, pv, transcribed, job any
	if meta != nil {
		backend, model, pv, job = nullString(meta.Backend), nullString(meta.Model), nullString(meta.PromptVersion), nullString(meta.JobID)
		transcribed = formatTS(tsOrNow(meta.TranscribedAt))
	}
	// created_seq is the head order at creation: standing contracts only
	// judge turns that end after it.
	_, err := tx.ExecContext(ctx, `INSERT INTO contracts (contract_id, scope, scope_ref, turn_id, kind, clause, text, note, author, backend, model, prompt_version, status, created, created_seq, updated, transcribed_at, steno_job_id)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,(SELECT coalesce(max(seq), 0) FROM events),?,?,?)`,
		c.ID, c.Scope, c.ScopeRef, c.TurnID, c.Kind, string(c.Clause), c.Text, c.Note, c.Author, backend, model, pv, c.Status, formatTS(c.Created), formatTS(c.Updated), transcribed, job)
	return err
}

func getContractTx(ctx context.Context, tx *sql.Tx, id string) (Contract, error) {
	c, err := scanContract(tx.QueryRowContext(ctx, `SELECT `+contractColumns+` FROM contracts WHERE contract_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// contractEvent logs a contract change in the event log, so it has a seq.
func contractEvent(ctx context.Context, ins *eventInserter, c Contract, action, actor string) error {
	desc := string(c.Clause)
	if desc == "" {
		desc = c.Text
	}
	_, err := ins.insert(ctx, event.Event{Kind: EventContract, Source: "checker", Actor: actor, Text: action + " " + c.Kind + " " + desc,
		Attrs: map[string]any{"contract_id": c.ID, "action": action, "scope": c.Scope, "scope_ref": c.ScopeRef, "status": c.Status}})
	return err
}

// CreateContract stores a human contract (status accepted, no stenographer
// metadata) and checks it right away against the turns it applies to.
func (l *EventLog) CreateContract(ctx context.Context, in ContractInput, author string) (Contract, error) {
	var out Contract
	err := l.ingestTx(ctx, func(tx *sql.Tx, ins *eventInserter) error {
		clause, turnID, err := validateContract(ctx, tx, in)
		if err != nil {
			return err
		}
		canon := canonicalClause(clause)
		now := time.Now().UTC()
		out = Contract{ID: newContractID(), Scope: in.Scope, ScopeRef: in.ScopeRef, TurnID: turnID, Kind: in.Kind, Text: strings.TrimSpace(in.Text), Clause: canon, Note: strings.TrimSpace(in.Note), Author: author, Status: StatusAccepted, Created: now, Updated: now, clause: clause}
		if err := contractEvent(ctx, ins, out, "created", author); err != nil {
			return err
		}
		if err := insertContractTx(ctx, tx, out, nil); err != nil {
			return err
		}
		if out, err = getContractTx(ctx, tx, out.ID); err != nil {
			return err
		}
		return checkContractTx(ctx, tx, ins, out)
	})
	return out, err
}

// Review actions.
const (
	ReviewAccept = "accept"
	ReviewReject = "reject"
	ReviewEdit   = "edit"
)

// ReviewContract accepts, rejects or edits a contract. A reviewed contract is
// never replaced by a later stenographer pass. Rejecting removes its checks;
// editing replaces the clause and re-checks it.
func (l *EventLog) ReviewContract(ctx context.Context, id, action string, clause json.RawMessage, note *string, who string) (Contract, error) {
	return l.ReviewContractEdit(ctx, id, action, ContractEdit{Clause: clause, Note: note}, who)
}

// ContractEdit is the new content of an edit review. A clause of JSON null
// turns the contract into a descriptive item.
type ContractEdit struct {
	Clause json.RawMessage
	Text   *string
	Note   *string
}

// ReviewContractEdit is ReviewContract with the text editable too.
func (l *EventLog) ReviewContractEdit(ctx context.Context, id, action string, edit ContractEdit, who string) (Contract, error) {
	clause, note := edit.Clause, edit.Note
	var out Contract
	err := l.ingestTx(ctx, func(tx *sql.Tx, ins *eventInserter) error {
		c, err := getContractTx(ctx, tx, id)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		switch action {
		case ReviewAccept:
			c.Status = StatusAccepted
		case ReviewReject:
			c.Status = StatusRejected
		case ReviewEdit:
			if len(clause) == 0 && note == nil && edit.Text == nil {
				return fmt.Errorf("edit needs a clause, text or note")
			}
			in := ContractInput{Scope: c.Scope, ScopeRef: c.ScopeRef, Kind: c.Kind, Text: c.Text, Clause: c.Clause, Note: c.Note}
			if len(clause) > 0 {
				in.Clause = clause
			}
			if note != nil {
				in.Note = strings.TrimSpace(*note)
			}
			if edit.Text != nil {
				in.Text = strings.TrimSpace(*edit.Text)
			}
			parsed, _, err := validateContract(ctx, tx, in)
			if err != nil {
				return err
			}
			c.Clause = canonicalClause(parsed)
			c.clause, c.Note, c.Text = parsed, in.Note, in.Text
			c.Status = StatusEdited
		default:
			return fmt.Errorf("action must be accept, reject or edit")
		}
		c.ReviewedBy, c.Updated = who, now
		if _, err := tx.ExecContext(ctx, `UPDATE contracts SET clause=?, text=?, note=?, status=?, reviewed_by=?, updated=? WHERE contract_id=?`, string(c.Clause), c.Text, c.Note, c.Status, c.ReviewedBy, formatTS(now), c.ID); err != nil {
			return err
		}
		if action != ReviewAccept {
			// The old clause's results no longer describe this contract.
			if _, err := tx.ExecContext(ctx, `DELETE FROM checks WHERE contract_id = ?`, c.ID); err != nil {
				return err
			}
		}
		if err := contractEvent(ctx, ins, c, map[string]string{ReviewAccept: "accepted", ReviewReject: "rejected", ReviewEdit: "edited"}[action], who); err != nil {
			return err
		}
		out = c
		if c.Status == StatusRejected {
			return nil
		}
		return checkContractTx(ctx, tx, ins, c)
	})
	return out, err
}

// ReplaceInferred is the stenographer's write path for one turn. It deletes
// the turn's contracts that are still inferred (turn and step scope, plus
// invariants suggested from this turn) and their checks, then inserts the new
// inferred clauses. Accepted, edited, rejected and human contracts are never
// touched, and a new clause equal to one of them is skipped, so a rejected
// clause does not come back. Malformed clauses are counted, not stored.
// The turn is re-checked afterwards.
func (l *EventLog) ReplaceInferred(ctx context.Context, turnID string, meta StenoMeta, author string, in []ContractInput) (inserted, skipped, rejected int, err error) {
	err = l.ingestTx(ctx, func(tx *sql.Tx, ins *eventInserter) error {
		var err error
		inserted, skipped, rejected, err = replaceInferredTx(ctx, tx, ins, turnID, meta, author, in)
		return err
	})
	return
}

// replaceInferredTx is ReplaceInferred inside the caller's transaction.
func replaceInferredTx(ctx context.Context, tx *sql.Tx, ins *eventInserter, turnID string, meta StenoMeta, author string, in []ContractInput) (inserted, skipped, rejected int, err error) {
	err = func() error {
		var exists string
		if tx.QueryRowContext(ctx, `SELECT turn_id FROM turns WHERE turn_id = ?`, turnID).Scan(&exists) != nil {
			return fmt.Errorf("no turn %q", turnID)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM checks WHERE contract_id IN (SELECT contract_id FROM contracts WHERE turn_id = ? AND status = ?)`, turnID, StatusInferred); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM contracts WHERE turn_id = ? AND status = ?`, turnID, StatusInferred); err != nil {
			return err
		}
		kept := map[string]bool{}
		rows, err := tx.QueryContext(ctx, `SELECT scope, scope_ref, kind, CASE WHEN clause = '' THEN 'text:' || text ELSE clause END FROM contracts WHERE turn_id = ? OR scope IN (?, ?, ?)`, turnID, ScopeAgent, ScopeSite, ScopeGlobal)
		if err != nil {
			return err
		}
		for rows.Next() {
			var s, r, k, c string
			if err := rows.Scan(&s, &r, &k, &c); err != nil {
				rows.Close()
				return err
			}
			kept[s+"\x00"+r+"\x00"+k+"\x00"+c] = true
		}
		rows.Close()
		now := time.Now().UTC()
		for _, ci := range in {
			ci.Text = redact.ClipHeadTail(strings.Join(strings.Fields(ci.Text), " "), maxContractText)
			clause, ctTurn, err := validateContract(ctx, tx, ci)
			if err != nil && hasClause(ci.Clause) && strings.TrimSpace(ci.Text) != "" {
				// A bad clause is dropped (and counted); its statement is
				// kept as a descriptive item.
				rejected++
				ci.Clause = nil
				clause, ctTurn, err = validateContract(ctx, tx, ci)
				if err != nil {
					continue
				}
			} else if err != nil {
				rejected++
				continue
			}
			if (ci.Scope == ScopeTurn || ci.Scope == ScopeStep) && ctTurn != turnID {
				rejected++
				continue
			}
			canon := canonicalClause(clause)
			keyVal := string(canon)
			if keyVal == "" {
				keyVal = "text:" + strings.TrimSpace(ci.Text)
			}
			key := ci.Scope + "\x00" + ci.ScopeRef + "\x00" + ci.Kind + "\x00" + keyVal
			if kept[key] {
				skipped++
				continue
			}
			kept[key] = true
			c := Contract{ID: newContractID(), Scope: ci.Scope, ScopeRef: ci.ScopeRef, TurnID: turnID, Kind: ci.Kind, Text: strings.TrimSpace(ci.Text), Clause: canon, Note: ci.Note, Author: author, Status: StatusInferred, Created: now, Updated: now, clause: clause}
			if err := insertContractTx(ctx, tx, c, &meta); err != nil {
				return err
			}
			inserted++
		}
		return checkTurnsTx(ctx, tx, ins, []string{turnID})
	}()
	return
}

// ContractQuery filters ListContracts.
type ContractQuery struct {
	Scope, ScopeRef, TurnID, Kind, Status string
	Limit                                 int
}

func (l *EventLog) ListContracts(ctx context.Context, q ContractQuery) ([]Contract, error) {
	var where []string
	var args []any
	for _, f := range []struct{ col, v string }{{"scope", q.Scope}, {"scope_ref", q.ScopeRef}, {"turn_id", q.TurnID}, {"kind", q.Kind}, {"status", q.Status}} {
		if f.v != "" {
			where = append(where, f.col+" = ?")
			args = append(args, f.v)
		}
	}
	query := `SELECT ` + contractColumns + ` FROM contracts`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	query += fmt.Sprintf(" ORDER BY created DESC, contract_id LIMIT %d", limit)
	rows, err := l.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Contract{}
	for rows.Next() {
		c, err := scanContract(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (l *EventLog) GetContract(ctx context.Context, id string) (Contract, error) {
	c, err := scanContract(l.r.QueryRowContext(ctx, `SELECT `+contractColumns+` FROM contracts WHERE contract_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// globRegexp turns a path glob into a regexp: ** matches across directories,
// * and ? within one path element, [...] is a character class. A trailing /
// matches everything under the directory.
func globRegexp(glob string) (*regexp.Regexp, error) {
	if strings.HasSuffix(glob, "/") {
		glob += "**"
	}
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(glob); i++ {
		switch ch := glob[i]; ch {
		case '*':
			if i+1 < len(glob) && glob[i+1] == '*' {
				i++
				if i+1 < len(glob) && glob[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := strings.IndexByte(glob[i:], ']')
			if j < 2 {
				return nil, fmt.Errorf("unterminated [ in glob")
			}
			class := glob[i+1 : i+j]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += j
		default:
			b.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

const ClauseHelp = `Clause vocabulary (JSON object with one key): {"file_written": "<path or glob>"}, {"file_unchanged": "<path or glob>"}, ` +
	`{"writes_within": "<dir, $cwd allowed>"}, {"command_ran": "<substring>"}, {"command_succeeds": "<substring>"}, ` +
	`{"no_command": "<substring or /regex/>"}, {"min_effects": {"git_commit": 1}}, {"max_effects": {"git_push": 0}}, {"branch_is": "main"}, ` +
	`{"probe": {...}} with one of file_exists "<path>", file_sha256 ["<path>", "<sha256>"], port_listening {"port": 8010, "addr": "127.0.0.1"}, ` +
	`process_running "<pgrep -f regex>", git_head ["<repo>", "<sha>"], git_clean "<repo>", http_ok "http://127.0.0.1:<port>/..." (loopback only). ` +
	`Relative paths and $cwd resolve against the agent's cwd. Effect kinds: file_write, file_edit, exec, git_commit, git_push, fetch.`
