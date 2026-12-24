package trajectory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"loom/internal/redact"
	"loom/internal/settings"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// The narrator writes a few sentences of prose for one episode, on demand.
// Unlike the stenographer it sees outcomes: the turns' prompts and the
// agents' final messages (secrets redacted) go to the configured endpoint,
// so it is off by default (settings "narrator"). Every sentence must cite
// the facts it rests on; sentences without a valid citation, or with a
// number that is not in the facts, are dropped before anything is shown.
// Narrations are cached per episode and marked stale when the episode gains
// turns. See docs/research/timeline-narrative-survey.md §5.7.

const narrationSchema = `
CREATE TABLE IF NOT EXISTS narrations (
  episode_id TEXT PRIMARY KEY,
  turns_key  TEXT NOT NULL,
  model      TEXT NOT NULL,
  created    TEXT NOT NULL,
  tokens     INTEGER NOT NULL DEFAULT 0,
  body       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS narrations_created ON narrations(created);
`

const (
	narratorMaxSentences = 6
	narratorMaxFacts     = 24000 // characters of facts sent
	narratorTimeout      = 5 * time.Minute
	narratorPromptClip   = 500
	narratorReplyClip    = 900
)

// NarrationEvidence is a fact a sentence cites.
type NarrationEvidence struct {
	ID     string     `json:"id"`
	Kind   string     `json:"kind"`
	TurnID string     `json:"turn_id,omitempty"`
	TS     *time.Time `json:"ts,omitempty"`
	Label  string     `json:"label"`
}

// NarrationSentence is one cited sentence.
type NarrationSentence struct {
	Text     string              `json:"text"`
	Evidence []NarrationEvidence `json:"evidence"`
}

// Narration is the narrator's prose for one episode.
type Narration struct {
	EpisodeID string              `json:"episode_id"`
	Sentences []NarrationSentence `json:"sentences"`
	Means     *NarrationSentence  `json:"means,omitempty"`
	Next      *NarrationSentence  `json:"next,omitempty"`
	Model     string              `json:"model"`
	Created   time.Time           `json:"created"`
	Tokens    int64               `json:"tokens"`
	Dropped   int                 `json:"dropped"` // sentences discarded as unsupported
	Stale     bool                `json:"stale"`   // the episode changed since
	turnsKey  string
}

// NarratorStatus says whether narration can run.
type NarratorStatus struct {
	Enabled     bool   `json:"enabled"`
	Reason      string `json:"reason,omitempty"`
	Model       string `json:"model,omitempty"`
	TokensToday int64  `json:"tokens_today"`
	DailyTokens int64  `json:"daily_tokens"`
}

// ErrNarratorDisabled, ErrNarratorBudget and ErrNarratorBusy are returned by
// Narrate.
var (
	ErrNarratorDisabled = errors.New("the narrator is disabled")
	ErrNarratorBudget   = errors.New("the narrator's daily token budget is used up")
	ErrNarratorBusy     = errors.New("this episode is already being narrated")
	ErrEpisodeNotFound  = errors.New("episode not found")
)

// NarratorOptions configures a Narrator.
type NarratorOptions struct {
	Config     func() settings.StenoConfig // current settings
	HTTPClient *http.Client
	Timeout    time.Duration
	// Backend replaces the chat endpoint (tests).
	Backend func(cfg settings.StenoConfig) stenoBackend
}

// Narrator writes narrations on demand.
type Narrator struct {
	log  *EventLog
	opts NarratorOptions
	mu   sync.Mutex
	busy map[string]bool
}

// NewNarrator returns a narrator over the event log.
func NewNarrator(l *EventLog, opts NarratorOptions) *Narrator {
	if opts.Timeout <= 0 {
		opts.Timeout = narratorTimeout
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: opts.Timeout + 30*time.Second}
	}
	return &Narrator{log: l, opts: opts, busy: map[string]bool{}}
}

func (n *Narrator) config() settings.StenoConfig {
	if n.opts.Config == nil {
		return settings.StenoConfig{}
	}
	c := n.opts.Config()
	c.ApplyDefaults()
	return c
}

// Status reports whether narration can run and today's usage.
func (n *Narrator) Status(ctx context.Context) NarratorStatus {
	c := n.config()
	st := NarratorStatus{Reason: c.NarratorBlocker(), Model: c.Model, DailyTokens: c.NarratorDailyTokens}
	st.Enabled = st.Reason == ""
	st.TokensToday, _ = n.log.narratorTokensToday(ctx, time.Now())
	return st
}

func (l *EventLog) narratorTokensToday(ctx context.Context, now time.Time) (int64, error) {
	var t int64
	err := l.r.QueryRowContext(ctx, `SELECT coalesce(sum(tokens), 0) FROM narrations WHERE created >= ?`, formatTS(utcDay(now))).Scan(&t)
	return t, err
}

// episodeTurnsKey identifies an episode's content: its turns and whether the
// last one has ended.
func episodeTurnsKey(ep Episode) string {
	end := "running"
	if ep.Ended != nil {
		end = formatTS(*ep.Ended)
	}
	return strings.Join(ep.TurnIDs, ",") + "|" + end
}

// AttachNarrations sets each episode's cached narration (marked stale when
// the episode has changed since it was written).
func (l *EventLog) AttachNarrations(ctx context.Context, eps []Episode) error {
	if len(eps) == 0 {
		return nil
	}
	ids := make([]any, len(eps))
	for i, e := range eps {
		ids[i] = e.ID
	}
	rows, err := l.r.QueryContext(ctx, `SELECT episode_id, turns_key, body FROM narrations WHERE episode_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	got := map[string]*Narration{}
	for rows.Next() {
		var id, key, body string
		if err := rows.Scan(&id, &key, &body); err != nil {
			return err
		}
		var nar Narration
		if json.Unmarshal([]byte(body), &nar) == nil {
			nar.turnsKey = key
			got[id] = &nar
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range eps {
		if nar := got[eps[i].ID]; nar != nil {
			c := *nar
			c.Stale = c.turnsKey != episodeTurnsKey(eps[i])
			eps[i].Narration = &c
		}
	}
	return nil
}

// FindEpisode rebuilds one episode by id ("ep:<first turn id>").
func (l *EventLog) FindEpisode(ctx context.Context, id string) (Episode, error) {
	first, ok := strings.CutPrefix(id, "ep:")
	if !ok || first == "" {
		return Episode{}, ErrEpisodeNotFound
	}
	var agent, started string
	err := l.r.QueryRowContext(ctx, `SELECT r.agent_id, t.started FROM turns t JOIN runs r USING (run_id) WHERE t.turn_id = ?`, first).Scan(&agent, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return Episode{}, ErrEpisodeNotFound
	} else if err != nil {
		return Episode{}, err
	}
	st, _ := time.Parse(tsLayout, started)
	// Starting the window just after the first turn's start leaves out the
	// turns before it (they ended before it started), so segmentation
	// starts at this episode.
	page, err := l.ListEpisodes(ctx, EpisodeQuery{AgentID: agent, Since: st.Add(time.Nanosecond)})
	if err != nil {
		return Episode{}, err
	}
	for _, e := range page.Episodes {
		if e.ID == id {
			return e, nil
		}
	}
	return Episode{}, ErrEpisodeNotFound
}

type narrFact struct {
	id, kind, turn string
	ts             *time.Time
	label, text    string
}

// narrationFacts lists the facts the narrator may cite.
func (l *EventLog) narrationFacts(ctx context.Context, ep Episode) ([]narrFact, error) {
	var facts []narrFact
	add := func(f narrFact) { facts = append(facts, f) }
	add(narrFact{id: "G", kind: "goal", turn: ep.TurnIDs[0], label: "goal", text: "goal (first prompt a person wrote): " + redact.RedactSecrets(ep.Goal)})
	add(narrFact{id: "H", kind: "summary", label: "headline", text: fmt.Sprintf("status %s; headline: %s; %d turns, %d steps, %d files written, %d commits, %d pushes; checks: %d pass, %d fail, %d unknown; %d files changed after the last commit",
		ep.Status, ep.Headline, ep.Turns, ep.Steps, ep.FileCount, ep.Commits, ep.Pushes, ep.Checks.Pass, ep.Checks.Fail, ep.Checks.Unknown, ep.Uncommitted)})
	if len(ep.Files) > 0 {
		add(narrFact{id: "FILES", kind: "files", label: "files", text: "files written: " + strings.Join(ep.Files, ", ")})
	}
	// Turns: all of them for short episodes, else the first 3 and last 9.
	ids := ep.TurnIDs
	if len(ids) > 12 {
		ids = append(append([]string{}, ids[:3]...), ids[len(ids)-9:]...)
	}
	for i, tid := range ids {
		var prompt, summary, outcome, started string
		var ended sql.NullString
		if err := l.r.QueryRowContext(ctx, `SELECT prompt, summary, outcome, started, ended FROM turns WHERE turn_id = ?`, tid).Scan(&prompt, &summary, &outcome, &started, &ended); err != nil {
			return nil, err
		}
		ts, _ := time.Parse(tsLayout, started)
		title := turnTitle(prompt, "")
		if t, bg := taskNotificationTitle(prompt); bg {
			prompt = t
		}
		txt := fmt.Sprintf("turn %d (%s): prompt: %s", i+1, outcome, redact.ClipHeadTail(redact.RedactSecrets(prompt), narratorPromptClip))
		if s := strings.TrimSpace(summary); s != "" {
			txt += " | agent's final message: " + redact.ClipHeadTail(redact.RedactSecrets(s), narratorReplyClip)
		}
		t := ts
		add(narrFact{id: fmt.Sprintf("T%d", i+1), kind: "turn", turn: tid, ts: &t, label: redact.ClipHead(title, 80), text: txt})
	}
	for i, m := range ep.Moments {
		t := m.TS
		add(narrFact{id: fmt.Sprintf("M%d", i+1), kind: m.Kind, turn: m.TurnID, ts: &t, label: m.Text, text: m.Kind + ": " + redact.RedactSecrets(m.Text)})
	}
	if f := ep.FirstFail; f != nil {
		add(narrFact{id: "F1", kind: "check_failed", turn: f.TurnID, label: "first failed check", text: fmt.Sprintf("first failed check: %s; reason: %s; %d more failed checks", f.Text, f.Reason, f.More)})
	}
	for i, w := range ep.Why {
		add(narrFact{id: fmt.Sprintf("W%d", i+1), kind: "warning", label: w, text: "warning: " + w})
	}
	for i, o := range ep.Overlaps {
		add(narrFact{id: fmt.Sprintf("O%d", i+1), kind: "overlap", label: o.File, text: "another agent (" + o.AgentID + ") also wrote " + o.File})
	}
	if ep.Question != "" {
		add(narrFact{id: "Q", kind: "question", turn: ep.LeftOffTurn, label: "question", text: "the agent ended by asking: " + redact.RedactSecrets(ep.Question)})
	}
	return facts, nil
}

const narratorSystemPrompt = `You narrate one episode of an AI coding agent's work for the person supervising several agents. Use ONLY the numbered facts given. Write 2 to 5 short, plain, past-tense sentences that tell what the agent set out to do, what it did, and how it ended, in order. Every sentence must list in "evidence" the ids of the facts it rests on (for example ["T2","M1"]); a sentence without evidence will be discarded. Do not state any number that does not appear in the facts. Do not guess intentions, causes or quality beyond the facts, and never call failed or unverified work successful. Mention failed checks, warnings and the agent's final question when present. Then write "means": one sentence on what this means for the supervisor, and "next": one sentence on what they likely need to do next (empty text if nothing). Both cite evidence the same way.`

func narratorSchema() map[string]any {
	sent := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"text", "evidence"},
		"properties": map[string]any{
			"text":     map[string]any{"type": "string"},
			"evidence": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"sentences", "means", "next"},
		"properties": map[string]any{
			"sentences": map[string]any{"type": "array", "items": sent},
			"means":     sent,
			"next":      sent,
		},
	}
}

type narratorReply struct {
	Sentences []struct {
		Text     string   `json:"text"`
		Evidence []string `json:"evidence"`
	} `json:"sentences"`
	Means struct {
		Text     string   `json:"text"`
		Evidence []string `json:"evidence"`
	} `json:"means"`
	Next struct {
		Text     string   `json:"text"`
		Evidence []string `json:"evidence"`
	} `json:"next"`
}

var numberRe = regexp.MustCompile(`\d+(?:[.,]\d+)*`)

// supported checks one sentence against the facts: at least one valid
// citation, and every number present in the cited or general facts.
func supported(text string, evidence []string, byID map[string]narrFact, allText string) (NarrationSentence, bool) {
	text = strings.TrimSpace(text)
	out := NarrationSentence{Text: redact.ClipHead(text, 400), Evidence: []NarrationEvidence{}}
	if text == "" {
		return out, false
	}
	seen := map[string]bool{}
	for _, id := range evidence {
		id = strings.Trim(strings.TrimSpace(id), "[]")
		f, ok := byID[id]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		out.Evidence = append(out.Evidence, NarrationEvidence{ID: id, Kind: f.kind, TurnID: f.turn, TS: f.ts, Label: f.label})
	}
	if len(out.Evidence) == 0 {
		return out, false
	}
	for _, num := range numberRe.FindAllString(text, -1) {
		if !strings.Contains(allText, num) {
			return out, false
		}
	}
	return out, true
}

// Narrate writes (or, unless force, returns the current cached) narration
// of an episode.
func (n *Narrator) Narrate(ctx context.Context, episodeID string, force bool) (Narration, error) {
	cfg := n.config()
	ep, err := n.log.FindEpisode(ctx, episodeID)
	if err != nil {
		return Narration{}, err
	}
	if !force {
		eps := []Episode{ep}
		if err := n.log.AttachNarrations(ctx, eps); err == nil && eps[0].Narration != nil && !eps[0].Narration.Stale {
			return *eps[0].Narration, nil
		}
	}
	if reason := cfg.NarratorBlocker(); reason != "" {
		return Narration{}, fmt.Errorf("%w: %s", ErrNarratorDisabled, reason)
	}
	n.mu.Lock()
	if n.busy[episodeID] {
		n.mu.Unlock()
		return Narration{}, ErrNarratorBusy
	}
	n.busy[episodeID] = true
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.busy, episodeID)
		n.mu.Unlock()
	}()
	facts, err := n.log.narrationFacts(ctx, ep)
	if err != nil {
		return Narration{}, err
	}
	var b strings.Builder
	byID := map[string]narrFact{}
	for _, f := range facts {
		byID[f.id] = f
		line := "[" + f.id + "] " + strings.Join(strings.Fields(f.text), " ") + "\n"
		if b.Len()+len(line) > narratorMaxFacts {
			break
		}
		b.WriteString(line)
	}
	allText := b.String()
	est := estimateTokens(len(narratorSystemPrompt)+len(allText)) + 800
	used, err := n.log.narratorTokensToday(ctx, time.Now())
	if err != nil {
		return Narration{}, err
	}
	if used+int64(est) > cfg.NarratorDailyTokens {
		return Narration{}, ErrNarratorBudget
	}
	var backend stenoBackend
	if n.opts.Backend != nil {
		backend = n.opts.Backend(cfg)
	} else {
		backend = &chatBackend{host: cfg.Host, key: cfg.Key, model: cfg.Model, client: n.opts.HTTPClient, schemaName: "loom_narrator", schema: narratorSchema()}
	}
	rctx, cancel := context.WithTimeout(ctx, n.opts.Timeout)
	defer cancel()
	reply, err := backend.complete(rctx, stenoRequest{System: narratorSystemPrompt, User: "Episode facts:\n" + allText})
	tokens := reply.TokensUsed
	if tokens == 0 {
		tokens = reply.TokensIn + reply.TokensOut
	}
	if err != nil {
		return Narration{}, err
	}
	var r narratorReply
	if err := json.Unmarshal(reply.Content, &r); err != nil {
		return Narration{}, fmt.Errorf("narrator reply is not the expected JSON: %v", err)
	}
	nar := Narration{EpisodeID: episodeID, Sentences: []NarrationSentence{}, Model: cfg.Model, Created: time.Now().UTC(), Tokens: tokens, turnsKey: episodeTurnsKey(ep)}
	for _, s := range r.Sentences {
		if len(nar.Sentences) >= narratorMaxSentences {
			nar.Dropped++
			continue
		}
		if ok := strings.TrimSpace(s.Text) != ""; !ok {
			continue
		}
		if sent, ok := supported(s.Text, s.Evidence, byID, allText); ok {
			nar.Sentences = append(nar.Sentences, sent)
		} else {
			nar.Dropped++
		}
	}
	for _, x := range []struct {
		text string
		ev   []string
		dst  **NarrationSentence
	}{{r.Means.Text, r.Means.Evidence, &nar.Means}, {r.Next.Text, r.Next.Evidence, &nar.Next}} {
		if strings.TrimSpace(x.text) == "" {
			continue
		}
		if sent, ok := supported(x.text, x.ev, byID, allText); ok {
			s := sent
			*x.dst = &s
		} else {
			nar.Dropped++
		}
	}
	body, _ := json.Marshal(nar)
	if _, err := n.log.w.ExecContext(ctx, `INSERT INTO narrations (episode_id, turns_key, model, created, tokens, body) VALUES (?,?,?,?,?,?)
		ON CONFLICT (episode_id) DO UPDATE SET turns_key = excluded.turns_key, model = excluded.model, created = excluded.created, tokens = narrations.tokens + excluded.tokens, body = excluded.body`,
		episodeID, nar.turnsKey, nar.Model, formatTS(nar.Created), tokens, string(body)); err != nil {
		return Narration{}, err
	}
	return nar, nil
}

// Digest renders the episodes that changed since a time as plain text, in
// attention order. It is deterministic (no LLM) and meant for agents (MCP)
// and scripts as much as people.
func (l *EventLog) Digest(ctx context.Context, since time.Time) (string, int, error) {
	page, err := l.ListEpisodes(ctx, EpisodeQuery{Since: since})
	if err != nil {
		return "", 0, err
	}
	var eps []Episode
	for _, e := range page.Episodes {
		if e.LastActivity.After(since) {
			eps = append(eps, e)
		}
	}
	order := map[string]int{EpisodeNeedsYou: 0, EpisodeFailing: 1, EpisodeAborted: 2, EpisodeInterrupted: 3, EpisodeRunning: 4, EpisodeDone: 5}
	sort.SliceStable(eps, func(i, j int) bool {
		if order[eps[i].Status] != order[eps[j].Status] {
			return order[eps[i].Status] < order[eps[j].Status]
		}
		if eps[i].Importance != eps[j].Importance {
			return eps[i].Importance > eps[j].Importance
		}
		return eps[i].LastActivity.After(eps[j].LastActivity)
	})
	var b strings.Builder
	agents := map[string]bool{}
	turns := 0
	for _, e := range eps {
		agents[e.AgentID] = true
		turns += e.Turns
	}
	fmt.Fprintf(&b, "Loom digest since %s: %d episodes by %d agents (%d turns).\n", since.UTC().Format(time.RFC3339), len(eps), len(agents), turns)
	titles := map[string]string{EpisodeNeedsYou: "Waiting for you", EpisodeFailing: "Failing checks", EpisodeAborted: "Aborted", EpisodeInterrupted: "Interrupted", EpisodeRunning: "Still running", EpisodeDone: "Done"}
	cur := ""
	for _, e := range eps {
		if e.Status != cur {
			cur = e.Status
			fmt.Fprintf(&b, "\n## %s\n", titles[cur])
		}
		fmt.Fprintf(&b, "- %s · %s (%s, %s): %s\n", e.SiteID, e.AgentID, e.AgentKind, e.LastActivity.UTC().Format("Jan 2 15:04Z"), e.Headline)
		fmt.Fprintf(&b, "  goal: %q\n", e.Goal)
		if e.Question != "" {
			fmt.Fprintf(&b, "  asks: %s\n", e.Question)
		}
		for _, w := range e.Why {
			fmt.Fprintf(&b, "  ! %s\n", w)
		}
		for _, o := range e.Overlaps {
			fmt.Fprintf(&b, "  also written by %s: %s\n", o.AgentID, o.File)
		}
		if e.FirstFail != nil {
			fmt.Fprintf(&b, "  first failed check: %s (%s)\n", e.FirstFail.Text, e.FirstFail.Reason)
		}
		if e.LeftOff != "" && e.Question == "" {
			fmt.Fprintf(&b, "  left off: %s\n", e.LeftOff)
		}
		fmt.Fprintf(&b, "  episode %s, turns %s\n", e.ID, strings.Join(e.TurnIDs, " "))
	}
	if len(eps) == 0 {
		b.WriteString("Nothing changed.\n")
	}
	return b.String(), len(eps), nil
}
