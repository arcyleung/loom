package loom

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The stenographer infers contracts (goal, pre/postconditions, step
// expectations, suggested invariants) for finished turns with an LLM. It is
// blind to outcomes: requests carry the prompt, observed preconditions,
// native hints and each step's tool and clipped input, never tool results,
// exit codes, outputs or the agent's final message. It never decides
// pass/fail; the deterministic checker does. See docs/stenographer-spec.md.

const stenoSchema = `
CREATE TABLE IF NOT EXISTS steno_jobs (
  job_id           TEXT PRIMARY KEY,
  agent_id         TEXT NOT NULL DEFAULT '',
  site_id          TEXT NOT NULL DEFAULT '',
  turn_from        TEXT NOT NULL DEFAULT '',
  turn_to          TEXT NOT NULL DEFAULT '',
  turns            INTEGER NOT NULL DEFAULT 0,
  steps            INTEGER NOT NULL DEFAULT 0,
  cause            TEXT NOT NULL DEFAULT '',
  backend          TEXT NOT NULL,
  model            TEXT NOT NULL,
  prompt_version   TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL,
  est_tokens       INTEGER NOT NULL DEFAULT 0,
  tokens_in        INTEGER NOT NULL DEFAULT 0,
  tokens_out       INTEGER NOT NULL DEFAULT 0,
  tokens_total     INTEGER NOT NULL DEFAULT 0,
  latency_ms       INTEGER NOT NULL DEFAULT 0,
  inserted         INTEGER NOT NULL DEFAULT 0,
  skipped          INTEGER NOT NULL DEFAULT 0,
  rejected_clauses INTEGER NOT NULL DEFAULT 0,
  error            TEXT NOT NULL DEFAULT '',
  created          TEXT NOT NULL,
  finished         TEXT
);
CREATE INDEX IF NOT EXISTS steno_jobs_agent ON steno_jobs(agent_id, created);
CREATE INDEX IF NOT EXISTS steno_jobs_created ON steno_jobs(created);
`

// Stenographer event kinds and job statuses.
const (
	EventTranscribed  = "transcribed"
	EventRawDiscarded = "raw_discarded"
	EventRawDropped   = "raw_dropped"

	JobRunning = "running"
	JobDone    = "done"
	JobError   = "error"

	StenoPromptVersion = "steno-v1"

	stenoBytesPerToken  = 3.5
	codexOverheadTokens = 10000
	// stenoMaxWindowsPerPass bounds the requests one agent gets per pass; a
	// larger backlog is worked off over later passes.
	stenoMaxWindowsPerPass = 6
	stenoMaxErrors         = 20
)

// StenoOptions configures the stenographer (see the LOOM_STENOGRAPHER_*
// variables in the spec).
type StenoOptions struct {
	Host           string
	Key            string
	Backend        string // codex (default) | chat
	Model          string
	Websocket      bool
	Every          time.Duration
	EverySteps     int
	MaxInputTokens int
	Concurrency    int
	DailyTokens    int64
	// Spool is the ingest spool; transcribed ranges are discarded from it.
	Spool  *Spool
	Logger *slog.Logger
	Notify func()
	// CodexPath overrides the codex executable (default: codex on PATH).
	CodexPath string
	// HTTPClient is used by the chat backend.
	HTTPClient *http.Client
	// Tick is how often the scheduler looks for due agents (default 1m).
	Tick time.Duration
	// Timeout bounds one backend request (default 5m).
	Timeout time.Duration
}

// StenoOptionsFromEnv reads LOOM_STENOGRAPHER_*. ok is false when
// LOOM_STENOGRAPHER_HOST is unset (the stenographer is disabled).
func StenoOptionsFromEnv(getenv func(string) string) (opts StenoOptions, ok bool, err error) {
	opts.Host = strings.TrimSpace(getenv("LOOM_STENOGRAPHER_HOST"))
	if opts.Host == "" {
		return opts, false, nil
	}
	opts.Key = strings.TrimSpace(getenv("LOOM_STENOGRAPHER_KEY"))
	opts.Backend = strings.ToLower(strings.TrimSpace(getenv("LOOM_STENOGRAPHER_BACKEND")))
	if opts.Backend == "" {
		opts.Backend = "codex"
	}
	if opts.Backend != "codex" && opts.Backend != "chat" {
		return opts, false, fmt.Errorf("LOOM_STENOGRAPHER_BACKEND must be codex or chat")
	}
	opts.Model = strings.TrimSpace(getenv("LOOM_STENOGRAPHER_MODEL"))
	opts.Websocket = true
	if v := strings.TrimSpace(getenv("LOOM_STENOGRAPHER_WEBSOCKET")); v != "" {
		b, perr := strconv.ParseBool(v)
		if perr != nil {
			return opts, false, fmt.Errorf("LOOM_STENOGRAPHER_WEBSOCKET must be true or false")
		}
		opts.Websocket = b
	}
	dur := func(name string, dst *time.Duration) error {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			d, perr := time.ParseDuration(v)
			if perr != nil || d <= 0 {
				return fmt.Errorf("%s must be a positive duration such as 1h", name)
			}
			*dst = d
		}
		return nil
	}
	num := func(name string, dst *int64) error {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			n, perr := strconv.ParseInt(strings.ReplaceAll(v, "_", ""), 10, 64)
			if perr != nil || n < 0 {
				return fmt.Errorf("%s must be a non-negative integer", name)
			}
			*dst = n
		}
		return nil
	}
	var steps, maxIn, conc int64
	if err := errors.Join(dur("LOOM_STENOGRAPHER_EVERY", &opts.Every), num("LOOM_STENOGRAPHER_EVERY_STEPS", &steps),
		num("LOOM_STENOGRAPHER_MAX_INPUT_TOKENS", &maxIn), num("LOOM_STENOGRAPHER_CONCURRENCY", &conc),
		num("LOOM_STENOGRAPHER_DAILY_TOKENS", &opts.DailyTokens)); err != nil {
		return opts, false, err
	}
	opts.EverySteps, opts.MaxInputTokens, opts.Concurrency = int(steps), int(maxIn), int(conc)
	return opts, true, nil
}

func (o *StenoOptions) defaults() {
	if o.Backend == "" {
		o.Backend = "codex"
	}
	if o.Model == "" {
		o.Model = "gpt-6-sol"
	}
	if o.Every <= 0 {
		o.Every = time.Hour
	}
	if o.MaxInputTokens <= 0 {
		o.MaxInputTokens = 24000
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 2
	}
	if o.DailyTokens <= 0 {
		o.DailyTokens = 2_000_000
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Tick <= 0 {
		o.Tick = min(time.Minute, o.Every)
	}
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Minute
	}
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{}
	}
}

// StenoJob is one steno_jobs row: one request covering a window of turns.
type StenoJob struct {
	JobID           string     `json:"job_id"`
	AgentID         string     `json:"agent_id"`
	SiteID          string     `json:"site_id,omitempty"`
	TurnFrom        string     `json:"turn_from"`
	TurnTo          string     `json:"turn_to"`
	Turns           int        `json:"turns"`
	Steps           int        `json:"steps"`
	Cause           string     `json:"cause"`
	Backend         string     `json:"backend"`
	Model           string     `json:"model"`
	PromptVersion   string     `json:"prompt_version"`
	Status          string     `json:"status"`
	EstTokens       int64      `json:"est_tokens"`
	TokensIn        int64      `json:"tokens_in"`
	TokensOut       int64      `json:"tokens_out"`
	TokensTotal     int64      `json:"tokens_total"`
	LatencyMs       int64      `json:"latency_ms"`
	Inserted        int        `json:"inserted"`
	Skipped         int        `json:"skipped"`
	RejectedClauses int        `json:"rejected_clauses"`
	Error           string     `json:"error,omitempty"`
	Created         time.Time  `json:"created"`
	Finished        *time.Time `json:"finished,omitempty"`
}

// StenoBacklog is one agent's untranscribed, finished turns.
type StenoBacklog struct {
	AgentID  string     `json:"agent_id"`
	SiteID   string     `json:"site_id"`
	Turns    int        `json:"turns"`
	Steps    int        `json:"steps"`
	Oldest   time.Time  `json:"oldest"`
	LastJob  *time.Time `json:"last_job,omitempty"`
	NextDue  *time.Time `json:"next_due,omitempty"`
	InFlight bool       `json:"in_flight,omitempty"`
}

// StenoBatch summarizes one scheduler pass (or transcribe_now call).
type StenoBatch struct {
	Cause    string    `json:"cause"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Agents   []string  `json:"agents"`
	Jobs     int       `json:"jobs"`
	Turns    int       `json:"turns"`
	Tokens   int64     `json:"tokens"`
	Errors   int       `json:"errors"`
	Budget   bool      `json:"budget_exhausted,omitempty"`
}

// StenoError is a recent stenographer failure.
type StenoError struct {
	At      time.Time `json:"at"`
	AgentID string    `json:"agent_id,omitempty"`
	JobID   string    `json:"job_id,omitempty"`
	Error   string    `json:"error"`
}

// StenoStatus is GET /api/v1/steno/status and the steno_status tool.
type StenoStatus struct {
	Enabled        bool           `json:"enabled"`
	State          string         `json:"state"` // disabled | idle | running | budget_exhausted
	Backend        string         `json:"backend,omitempty"`
	Model          string         `json:"model,omitempty"`
	Every          string         `json:"every,omitempty"`
	EverySteps     int            `json:"every_steps,omitempty"`
	MaxInputTokens int            `json:"max_input_tokens,omitempty"`
	Concurrency    int            `json:"concurrency,omitempty"`
	DailyTokens    int64          `json:"daily_tokens,omitempty"`
	TokensToday    int64          `json:"tokens_today"`
	BudgetResets   time.Time      `json:"budget_resets"`
	Running        []string       `json:"running"`
	LastBatch      *StenoBatch    `json:"last_batch,omitempty"`
	Backlog        []StenoBacklog `json:"backlog"`
	RecentJobs     []StenoJob     `json:"recent_jobs"`
	Errors         []StenoError   `json:"errors"`
}

// stenoBackend sends one request and returns the model's JSON text and the
// reported token usage (also on error, when known).
type stenoBackend interface {
	name() string
	complete(ctx context.Context, req stenoRequest) (stenoReply, error)
}

type stenoRequest struct {
	System string
	User   string
}

type stenoReply struct {
	Content                         []byte
	TokensIn, TokensOut, TokensUsed int64
}

// Stenographer schedules and runs transcription jobs.
type Stenographer struct {
	log     *EventLog
	opts    StenoOptions
	backend stenoBackend
	sem     chan struct{}
	started time.Time

	mu        sync.Mutex
	busy      map[string]bool
	lastRun   map[string]time.Time
	lastBatch *StenoBatch
	errs      []StenoError
	budgetHit time.Time // UTC day the budget was found exhausted
	wg        sync.WaitGroup
}

// NewStenographer builds a stenographer; the backend must be usable (the
// codex backend needs a codex executable).
func NewStenographer(l *EventLog, opts StenoOptions) (*Stenographer, error) {
	opts.defaults()
	if opts.Host == "" {
		return nil, fmt.Errorf("LOOM_STENOGRAPHER_HOST is not set")
	}
	s := &Stenographer{log: l, opts: opts, sem: make(chan struct{}, opts.Concurrency), started: time.Now().UTC(), busy: map[string]bool{}, lastRun: map[string]time.Time{}}
	switch opts.Backend {
	case "codex":
		path := opts.CodexPath
		if path == "" {
			p, err := lookPath("codex")
			if err != nil {
				return nil, fmt.Errorf("codex backend: codex executable not found on PATH")
			}
			path = p
		}
		s.backend = &codexBackend{path: path, host: opts.Host, key: opts.Key, model: opts.Model, websocket: opts.Websocket}
	case "chat":
		s.backend = &chatBackend{host: opts.Host, key: opts.Key, model: opts.Model, client: opts.HTTPClient}
	default:
		return nil, fmt.Errorf("unknown stenographer backend %q", opts.Backend)
	}
	return s, nil
}

// Start runs scheduler passes every tick until ctx is done.
func (s *Stenographer) Start(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(s.opts.Tick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if _, err := s.Pass(ctx); err != nil && ctx.Err() == nil {
				s.opts.Logger.Warn("stenographer: pass failed", "error", err)
			}
		}
	}()
}

func (s *Stenographer) Close() { s.wg.Wait() }

func newJobID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "job-" + hex.EncodeToString(b)
}

func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// TokensToday is the backend-reported usage since UTC midnight.
func (l *EventLog) StenoTokensToday(ctx context.Context, now time.Time) (int64, error) {
	var n int64
	err := l.r.QueryRowContext(ctx, `SELECT coalesce(sum(tokens_total), 0) FROM steno_jobs WHERE created >= ?`, formatTS(utcDay(now))).Scan(&n)
	return n, err
}

// untranscribedTurnCond selects finished turns without a transcription (a
// turn left running in an ended run counts as finished).
const untranscribedTurnCond = `t.transcribed_at IS NULL AND (t.outcome <> 'running' OR r.ended IS NOT NULL) AND r.agent_id <> ''`

// StenoBacklog lists agents with untranscribed finished turns.
func (l *EventLog) StenoBacklog(ctx context.Context) ([]StenoBacklog, error) {
	rows, err := l.r.QueryContext(ctx, `SELECT r.agent_id, max(r.site_id), count(*), coalesce(sum((SELECT count(*) FROM steps s WHERE s.turn_id = t.turn_id)), 0), min(t.started),
		(SELECT max(created) FROM steno_jobs j WHERE j.agent_id = r.agent_id)
		FROM turns t JOIN runs r USING (run_id) WHERE `+untranscribedTurnCond+` GROUP BY r.agent_id ORDER BY min(t.started)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StenoBacklog{}
	for rows.Next() {
		var b StenoBacklog
		var oldest string
		var last sql.NullString
		if err := rows.Scan(&b.AgentID, &b.SiteID, &b.Turns, &b.Steps, &oldest, &last); err != nil {
			return nil, err
		}
		b.Oldest, _ = time.Parse(tsLayout, oldest)
		if last.Valid {
			t, _ := time.Parse(tsLayout, last.String)
			b.LastJob = &t
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

const stenoJobColumns = `job_id, agent_id, site_id, turn_from, turn_to, turns, steps, cause, backend, model, prompt_version, status, est_tokens, tokens_in, tokens_out, tokens_total, latency_ms, inserted, skipped, rejected_clauses, error, created, coalesce(finished, '')`

// StenoJobs returns recent jobs, newest first (agentID optional).
func (l *EventLog) StenoJobs(ctx context.Context, agentID string, limit int) ([]StenoJob, error) {
	if limit <= 0 || limit > 500 {
		limit = 20
	}
	q := `SELECT ` + stenoJobColumns + ` FROM steno_jobs`
	var args []any
	if agentID != "" {
		q += ` WHERE agent_id = ?`
		args = append(args, agentID)
	}
	q += fmt.Sprintf(` ORDER BY created DESC LIMIT %d`, limit)
	rows, err := l.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StenoJob{}
	for rows.Next() {
		var j StenoJob
		var created, finished string
		if err := rows.Scan(&j.JobID, &j.AgentID, &j.SiteID, &j.TurnFrom, &j.TurnTo, &j.Turns, &j.Steps, &j.Cause, &j.Backend, &j.Model, &j.PromptVersion, &j.Status,
			&j.EstTokens, &j.TokensIn, &j.TokensOut, &j.TokensTotal, &j.LatencyMs, &j.Inserted, &j.Skipped, &j.RejectedClauses, &j.Error, &created, &finished); err != nil {
			return nil, err
		}
		j.Created, _ = time.Parse(tsLayout, created)
		if finished != "" {
			t, _ := time.Parse(tsLayout, finished)
			j.Finished = &t
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Stenographer) recordError(agentID, jobID string, err error) {
	msg := s.redact(err.Error())
	s.opts.Logger.Warn("stenographer: job failed", "agent", agentID, "job", jobID, "error", msg)
	s.mu.Lock()
	s.errs = append(s.errs, StenoError{At: time.Now().UTC(), AgentID: agentID, JobID: jobID, Error: msg})
	if len(s.errs) > stenoMaxErrors {
		s.errs = s.errs[len(s.errs)-stenoMaxErrors:]
	}
	s.mu.Unlock()
}

// redact removes the API key and endpoint from text that may be shown or
// logged (error messages, backend output).
func (s *Stenographer) redact(text string) string {
	return redactCredentials(text, s.opts.Key, s.opts.Host)
}

func redactCredentials(text, key, host string) string {
	if key != "" {
		text = strings.ReplaceAll(text, key, redacted)
	}
	if h := strings.TrimRight(host, "/"); h != "" {
		text = strings.ReplaceAll(text, h, "<stenographer host>")
	}
	return redactSecrets(text)
}

// lastRunOf is when the agent was last transcribed by the scheduler: the
// in-memory mark, else its newest job, else the stenographer's start (so a
// restart or first deployment does not fire every agent at once).
func (s *Stenographer) lastRunOf(b StenoBacklog) time.Time {
	s.mu.Lock()
	t, ok := s.lastRun[b.AgentID]
	s.mu.Unlock()
	if ok {
		return t
	}
	if b.LastJob != nil {
		return *b.LastJob
	}
	return s.started
}

func (s *Stenographer) due(b StenoBacklog, now time.Time) bool {
	if b.Turns == 0 {
		return false
	}
	if s.opts.EverySteps > 0 && b.Steps >= s.opts.EverySteps {
		return true
	}
	return !now.Before(s.lastRunOf(b).Add(s.opts.Every))
}

// budgetLeft reports whether a request of est tokens fits in today's budget.
func (s *Stenographer) budgetLeft(ctx context.Context, est int64) (bool, error) {
	now := time.Now().UTC()
	used, err := s.log.StenoTokensToday(ctx, now)
	if err != nil {
		return false, err
	}
	if s.backend.name() == "codex" {
		est += codexOverheadTokens
	}
	if used >= s.opts.DailyTokens || used+est > s.opts.DailyTokens {
		s.mu.Lock()
		first := !s.budgetHit.Equal(utcDay(now))
		s.budgetHit = utcDay(now)
		s.mu.Unlock()
		if first {
			s.opts.Logger.Warn("stenographer: daily token budget exhausted; waiting for the next UTC day", "used", used, "budget", s.opts.DailyTokens)
		}
		return false, nil
	}
	return true, nil
}

// Pass transcribes every due agent (hourly, or N untranscribed steps). It
// sends nothing when no agent has untranscribed finished turns.
func (s *Stenographer) Pass(ctx context.Context) (*StenoBatch, error) {
	backlog, err := s.log.StenoBacklog(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	var due []StenoBacklog
	for _, b := range backlog {
		s.mu.Lock()
		busy := s.busy[b.AgentID]
		s.mu.Unlock()
		if !busy && s.due(b, now) {
			due = append(due, b)
		}
	}
	if len(due) == 0 {
		return nil, nil
	}
	return s.runBatch(ctx, "schedule", due, 0), nil
}

// TranscribeNow runs a pass for one agent right away (still budget bound).
// maxTurns > 0 limits how many of its oldest untranscribed turns are sent.
func (s *Stenographer) TranscribeNow(ctx context.Context, agentID string, maxTurns int) (*StenoBatch, []StenoJob, error) {
	backlog, err := s.log.StenoBacklog(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, b := range backlog {
		if b.AgentID != agentID {
			continue
		}
		s.mu.Lock()
		busy := s.busy[agentID]
		s.mu.Unlock()
		if busy {
			return nil, nil, fmt.Errorf("agent %s is already being transcribed", agentID)
		}
		batch := s.runBatch(ctx, "transcribe_now", []StenoBacklog{b}, maxTurns)
		jobs, _ := s.log.StenoJobs(ctx, agentID, max(batch.Jobs, 1))
		if batch.Jobs == 0 {
			jobs = []StenoJob{}
		}
		return batch, jobs, nil
	}
	return &StenoBatch{Cause: "transcribe_now", Started: time.Now().UTC(), Finished: time.Now().UTC(), Agents: []string{}}, []StenoJob{}, nil
}

func (s *Stenographer) runBatch(ctx context.Context, cause string, agents []StenoBacklog, maxTurns int) *StenoBatch {
	batch := &StenoBatch{Cause: cause, Started: time.Now().UTC(), Agents: []string{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, b := range agents {
		s.mu.Lock()
		if s.busy[b.AgentID] {
			s.mu.Unlock()
			continue
		}
		s.busy[b.AgentID] = true
		s.mu.Unlock()
		batch.Agents = append(batch.Agents, b.AgentID)
		wg.Add(1)
		go func(b StenoBacklog) {
			defer wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.busy, b.AgentID)
				s.mu.Unlock()
			}()
			res := s.transcribeAgent(ctx, b, cause, maxTurns)
			mu.Lock()
			batch.Jobs += res.jobs
			batch.Turns += res.turns
			batch.Tokens += res.tokens
			batch.Errors += res.errors
			batch.Budget = batch.Budget || res.budget
			mu.Unlock()
			if res.jobs > 0 || res.errors > 0 {
				s.mu.Lock()
				s.lastRun[b.AgentID] = time.Now().UTC()
				s.mu.Unlock()
			}
		}(b)
	}
	wg.Wait()
	batch.Finished = time.Now().UTC()
	s.mu.Lock()
	s.lastBatch = batch
	s.mu.Unlock()
	if batch.Jobs > 0 && s.opts.Notify != nil {
		s.opts.Notify()
	}
	return batch
}

type agentResult struct {
	jobs, turns, errors int
	tokens              int64
	budget              bool
}

// transcribeAgent sends the agent's backlog in windows, oldest first, one at
// a time (each window sees the previous one's contracts for continuity).
func (s *Stenographer) transcribeAgent(ctx context.Context, b StenoBacklog, cause string, maxTurns int) agentResult {
	var res agentResult
	turns, err := s.log.stenoTurns(ctx, b.AgentID, maxTurns)
	if err != nil {
		s.recordError(b.AgentID, "", err)
		res.errors++
		return res
	}
	sent := map[string]bool{}
	for w := 0; w < stenoMaxWindowsPerPass && len(turns) > 0; w++ {
		ctxReq, err := s.log.stenoContext(ctx, b.AgentID, b.SiteID, turns[0])
		if err != nil {
			s.recordError(b.AgentID, "", err)
			res.errors++
			return res
		}
		win, rest := s.window(ctxReq, turns)
		turns = rest
		if len(win.turns) == 0 {
			break
		}
		ok, err := s.budgetLeft(ctx, win.estTokens)
		if err != nil {
			s.recordError(b.AgentID, "", err)
			res.errors++
			return res
		}
		if !ok {
			res.budget = true
			return res
		}
		job, err := s.runJob(ctx, b, cause, win)
		res.jobs++
		res.tokens += job.TokensTotal
		if err != nil {
			res.errors++
			return res
		}
		res.turns += job.Turns
		for _, t := range win.turns {
			sent[t.RunID] = true
		}
	}
	for runID := range sent {
		if err := s.discardTranscribed(ctx, runID); err != nil {
			s.recordError(b.AgentID, "", fmt.Errorf("discard spool of %s: %w", runID, err))
		}
	}
	return res
}

// runJob sends one window and commits the result.
func (s *Stenographer) runJob(ctx context.Context, b StenoBacklog, cause string, win stenoWindow) (StenoJob, error) {
	start := time.Now().UTC()
	job := StenoJob{JobID: newJobID(), AgentID: b.AgentID, SiteID: b.SiteID, TurnFrom: win.turns[0].TurnID, TurnTo: win.turns[len(win.turns)-1].TurnID, Turns: len(win.turns), Steps: win.steps,
		Cause: cause, Backend: s.backend.name(), Model: s.opts.Model, PromptVersion: StenoPromptVersion, Status: JobRunning, EstTokens: win.estTokens, Created: start}
	if _, err := s.log.w.ExecContext(ctx, `INSERT INTO steno_jobs (job_id, agent_id, site_id, turn_from, turn_to, turns, steps, cause, backend, model, prompt_version, status, est_tokens, created) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		job.JobID, job.AgentID, job.SiteID, job.TurnFrom, job.TurnTo, job.Turns, job.Steps, job.Cause, job.Backend, job.Model, job.PromptVersion, job.Status, job.EstTokens, formatTS(start)); err != nil {
		s.recordError(b.AgentID, job.JobID, err)
		return job, err
	}
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		s.finishJob(job, JobError, ctx.Err())
		return job, ctx.Err()
	}
	rctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	reply, err := s.backend.complete(rctx, win.req)
	cancel()
	<-s.sem
	job.LatencyMs = time.Since(start).Milliseconds()
	job.TokensIn, job.TokensOut, job.TokensTotal = reply.TokensIn, reply.TokensOut, reply.TokensUsed
	if job.TokensTotal == 0 {
		job.TokensTotal = job.TokensIn + job.TokensOut
	}
	if err == nil {
		var out *stenoOutput
		out, err = parseStenoOutput(reply.Content)
		if err == nil {
			err = s.commit(ctx, &job, b, win, out)
		}
	}
	if err != nil {
		job.Status = JobError
		s.finishJob(job, JobError, err)
		return job, err
	}
	s.finishJob(job, JobDone, nil)
	job.Status = JobDone
	return job, nil
}

func (s *Stenographer) finishJob(job StenoJob, status string, jobErr error) {
	msg := job.Error
	if jobErr != nil {
		msg = clipHeadTail(s.redact(jobErr.Error()), 1000)
		s.recordError(job.AgentID, job.JobID, jobErr)
	}
	// Use a fresh context: the job's tokens must be recorded for the budget
	// even when the request was cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.log.w.ExecContext(ctx, `UPDATE steno_jobs SET status=?, tokens_in=?, tokens_out=?, tokens_total=?, latency_ms=?, inserted=?, skipped=?, rejected_clauses=?, turns=?, error=?, finished=? WHERE job_id=?`,
		status, job.TokensIn, job.TokensOut, job.TokensTotal, job.LatencyMs, job.Inserted, job.Skipped, job.RejectedClauses, job.Turns, msg, formatTS(time.Now()), job.JobID); err != nil {
		s.opts.Logger.Warn("stenographer: could not record job", "job", job.JobID, "error", err)
	}
}

// commit writes the window's DbC records (turn and step contracts of all
// six kinds, descriptive items included) and marks its turns transcribed, in
// one transaction. Turns the model left out are marked transcribed too (with
// no contracts), so they are not re-sent every pass; the job's error notes
// how many.
func (s *Stenographer) commit(ctx context.Context, job *StenoJob, b StenoBacklog, win stenoWindow, out *stenoOutput) error {
	byID := map[string]*stenoOutTurn{}
	for i := range out.Turns {
		t := &out.Turns[i]
		if _, ok := win.stepsOf[t.TurnID]; ok && byID[t.TurnID] == nil {
			byID[t.TurnID] = t
		}
	}
	author := "stenographer:" + s.opts.Model + ":" + StenoPromptVersion
	meta := StenoMeta{JobID: job.JobID, Backend: s.backend.name(), Model: s.opts.Model, PromptVersion: StenoPromptVersion, TranscribedAt: time.Now().UTC()}
	missing := 0
	err := s.log.ingestTx(ctx, func(tx *sql.Tx, ins *eventInserter) error {
		job.Inserted, job.Skipped, job.RejectedClauses = 0, 0, 0
		for _, wt := range win.turns {
			ot := byID[wt.TurnID]
			var inputs []ContractInput
			bad := 0
			if ot != nil {
				inputs, bad = contractInputs(ScopeTurn, wt.TurnID, ot.Contract)
				for _, st := range ot.Steps {
					si, sb := contractInputs(ScopeStep, st.StepID, st.Contract)
					if !win.stepsOf[wt.TurnID][st.StepID] {
						// Not a step of this turn (or not sent): rejected.
						bad += sb + len(si)
						continue
					}
					inputs, bad = append(inputs, si...), bad+sb
				}
			} else {
				missing++
			}
			n, sk, rej, err := replaceInferredTx(ctx, tx, ins, wt.TurnID, meta, author, inputs)
			if err != nil {
				return err
			}
			job.Inserted += n
			job.Skipped += sk
			job.RejectedClauses += rej + bad
			if _, err := tx.ExecContext(ctx, `UPDATE turns SET transcribed_at=?, steno_job_id=? WHERE turn_id=?`, formatTS(meta.TranscribedAt), job.JobID, wt.TurnID); err != nil {
				return err
			}
			if _, err := ins.insert(ctx, Event{SiteID: wt.SiteID, AgentID: b.AgentID, Kind: EventTranscribed, Source: "stenographer", Actor: author, Text: turnTitle(wt.Prompt, wt.RunTitle),
				Attrs: map[string]any{"turn_id": wt.TurnID, "run_id": wt.RunID, "job_id": job.JobID, "contracts": n}}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if missing > 0 {
		job.Error = fmt.Sprintf("model omitted %d of %d turns", missing, len(win.turns))
		s.recordError(b.AgentID, job.JobID, errors.New(job.Error))
	}
	return nil
}

// clauseFromString accepts a clause given as a JSON object text (the output
// schema carries clauses as strings, since strict structured output cannot
// express one-key objects of varying shape).
func clauseFromString(c string) (json.RawMessage, bool) {
	c = strings.TrimSpace(c)
	if !strings.HasPrefix(c, "{") || !json.Valid([]byte(c)) {
		return nil, false
	}
	return json.RawMessage(c), true
}

// discardTranscribed advances the run's transcription watermark to the start
// of its first untranscribed turn (or everything parsed) and discards the
// raw spool before it, logging raw_discarded.
func (s *Stenographer) discardTranscribed(ctx context.Context, runID string) error {
	var siteID, agentID string
	var parsedTo, transcribedTo int64
	if err := s.log.r.QueryRowContext(ctx, `SELECT site_id, agent_id, spool_parsed_to, spool_transcribed_to FROM runs WHERE run_id = ?`, runID).Scan(&siteID, &agentID, &parsedTo, &transcribedTo); err != nil {
		return err
	}
	var first sql.NullInt64
	if err := s.log.r.QueryRowContext(ctx, `SELECT min(coalesce(spool_start, 0)) FROM turns WHERE run_id = ? AND transcribed_at IS NULL`, runID).Scan(&first); err != nil {
		return err
	}
	upto := parsedTo
	if first.Valid {
		upto = min(upto, first.Int64)
	}
	if upto <= transcribedTo {
		return nil
	}
	if _, err := s.log.w.ExecContext(ctx, `UPDATE runs SET spool_transcribed_to = ? WHERE run_id = ? AND spool_transcribed_to < ?`, upto, runID, upto); err != nil {
		return err
	}
	if s.opts.Spool == nil {
		return nil
	}
	from, to, err := s.opts.Spool.Discard(siteID, runID, upto)
	if err != nil || to <= from {
		return err
	}
	_, err = s.log.Append(ctx, Event{SiteID: siteID, AgentID: agentID, Kind: EventRawDiscarded, Source: "stenographer", Text: fmt.Sprintf("discarded %d transcribed bytes", to-from),
		Attrs: map[string]any{"run_id": runID, "from": from, "to": to}})
	return err
}

// Status reports the stenographer's state, budget, backlog and recent jobs.
func (s *Stenographer) Status(ctx context.Context) (StenoStatus, error) {
	st, err := stenoStatusBase(ctx, s.log)
	if err != nil {
		return st, err
	}
	now := time.Now().UTC()
	st.Enabled, st.State = true, "idle"
	st.Backend, st.Model, st.Every, st.EverySteps = s.backend.name(), s.opts.Model, s.opts.Every.String(), s.opts.EverySteps
	st.MaxInputTokens, st.Concurrency, st.DailyTokens = s.opts.MaxInputTokens, s.opts.Concurrency, s.opts.DailyTokens
	s.mu.Lock()
	for a := range s.busy {
		st.Running = append(st.Running, a)
	}
	sort.Strings(st.Running)
	if s.lastBatch != nil {
		b := *s.lastBatch
		st.LastBatch = &b
	}
	st.Errors = append(st.Errors, s.errs...)
	s.mu.Unlock()
	for i := range st.Backlog {
		b := &st.Backlog[i]
		next := s.lastRunOf(*b).Add(s.opts.Every)
		if s.opts.EverySteps > 0 && b.Steps >= s.opts.EverySteps {
			next = now
		}
		b.NextDue = &next
		for _, a := range st.Running {
			b.InFlight = b.InFlight || a == b.AgentID
		}
	}
	switch {
	case len(st.Running) > 0:
		st.State = "running"
	case st.TokensToday >= s.opts.DailyTokens || s.budgetHitToday(now):
		st.State = "budget_exhausted"
	}
	return st, nil
}

func (s *Stenographer) budgetHitToday(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.budgetHit.Equal(utcDay(now))
}

// stenoStatusBase fills the parts of the status that come from the database
// (also shown when the stenographer is disabled).
func stenoStatusBase(ctx context.Context, l *EventLog) (StenoStatus, error) {
	now := time.Now().UTC()
	st := StenoStatus{State: "disabled", BudgetResets: utcDay(now).Add(24 * time.Hour), Running: []string{}, Errors: []StenoError{}}
	var err error
	if st.TokensToday, err = l.StenoTokensToday(ctx, now); err != nil {
		return st, err
	}
	if st.Backlog, err = l.StenoBacklog(ctx); err != nil {
		return st, err
	}
	if st.RecentJobs, err = l.StenoJobs(ctx, "", 10); err != nil {
		return st, err
	}
	return st, nil
}

// lookPath is exec.LookPath, replaceable in tests.
var lookPath = exec.LookPath
