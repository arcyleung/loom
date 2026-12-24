package trajectory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"loom/internal/redact"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Episodes group an agent's consecutive turns into units of work, so the
// Story view can show "what happened" instead of every turn. Segmentation is
// deterministic (no LLM): a new episode starts after an idle gap, when the
// working directory or git branch changes, after a push (a push closes a
// chapter), or when the prompt source changes (terminal vs Loom/MCP). The
// card text is templated from effects and checks; numbers never come from a
// model. See docs/research/timeline-narrative-survey.md §5.

// EpisodeGap is the idle time between turns that starts a new episode.
const EpisodeGap = 30 * time.Minute

const (
	episodeMaxTurns   = 4000
	episodeMaxFiles   = 12
	episodeMaxMoments = 6
	episodeMaxWhy     = 3
)

// Episode statuses, in attention order.
const (
	EpisodeNeedsYou    = "needs_you" // finished by asking the user something
	EpisodeFailing     = "failing"
	EpisodeAborted     = "aborted"
	EpisodeInterrupted = "interrupted"
	EpisodeRunning     = "running"
	EpisodeDone        = "done"
)

// Episode is one unit of work by one agent.
type Episode struct {
	ID           string        `json:"id"`
	AgentID      string        `json:"agent_id"`
	SiteID       string        `json:"site_id"`
	AgentKind    string        `json:"agent_kind"`
	Status       string        `json:"status"`
	Started      time.Time     `json:"started"`
	Ended        *time.Time    `json:"ended,omitempty"`
	LastActivity time.Time     `json:"last_activity"`
	Break        string        `json:"break"` // why this episode started
	TurnIDs      []string      `json:"turn_ids"`
	Turns        int           `json:"turns"`
	Steps        int           `json:"steps"`
	Files        []string      `json:"files"`
	FileCount    int           `json:"file_count"`
	Commits      int           `json:"commits"`
	Pushes       int           `json:"pushes"`
	Checks       CheckCounts   `json:"checks"`
	CWD          string        `json:"cwd,omitempty"`
	Branch       string        `json:"branch,omitempty"`
	Goal         string        `json:"goal"`
	GoalSource   string        `json:"goal_source"`
	Headline     string        `json:"headline"`
	Why          []string      `json:"why"`
	LeftOff      string        `json:"left_off,omitempty"`
	LeftOffTurn  string        `json:"left_off_turn,omitempty"`
	Uncommitted  int           `json:"uncommitted"`        // files written after the last commit
	Question     string        `json:"question,omitempty"` // the question the last turn ended with
	Importance   int           `json:"importance"`         // sum of key-moment and warning weights
	Moments      []Moment      `json:"moments"`
	FirstFail    *FailNote     `json:"first_fail,omitempty"`
	Overlaps     []FileOverlap `json:"overlaps,omitempty"`
	NewTurns     int           `json:"new_turns"`           // turns that ended after last_seen
	Narration    *Narration    `json:"narration,omitempty"` // cached narrator prose, if any
}

// Moment is a key event inside an episode, linked to its turn.
type Moment struct {
	Kind   string    `json:"kind"` // push, commit, check_failed, tests_failed, tests_recovered, aborted, interrupted, user_veto, destructive, long_turn
	Text   string    `json:"text"`
	TurnID string    `json:"turn_id"`
	TS     time.Time `json:"ts"`
	Seq    int64     `json:"seq,omitempty"`
	weight int
}

// FailNote is the first failed check of an episode; the others are folded
// under it (first-out, as in alarm management).
type FailNote struct {
	Text   string `json:"text"`
	Reason string `json:"reason"`
	Kind   string `json:"kind"`
	TurnID string `json:"turn_id"`
	More   int    `json:"more"`
}

// FileOverlap is a file this episode wrote that another agent also wrote in
// the same window.
type FileOverlap struct {
	File    string `json:"file"`
	AgentID string `json:"agent_id"`
}

// EpisodeQuery selects the turns episodes are built from.
type EpisodeQuery struct {
	Since, Until time.Time
	AgentID      string
	Gap          time.Duration
}

// EpisodePage is the result of ListEpisodes.
type EpisodePage struct {
	Episodes []Episode `json:"episodes"`
	LastSeen time.Time `json:"last_seen"`
	Capped   bool      `json:"capped"`
}

type episodeTurn struct {
	TurnSummary
	Summary string
	effects []episodeEffect
	fails   []episodeFail
}

type episodeEffect struct {
	Kind, Target, Step string
	Seq                int64
	TS                 time.Time
	Failed             bool // exec only: non-zero exit or a failed step
}

type episodeFail struct {
	Reason, Kind, Text string
	Seq                int64
}

var (
	destructiveCmd = regexp.MustCompile(`(?i)\bgit\s+push\b[^;&|\n]*\s(?:-f|--force)\b|\bgit\s+reset\s+--hard\b|\bgit\s+clean\s+-[a-z]*f|\bdrop\s+(?:table|database)\b|\bmkfs\b|\bdd\s+if=`)
	rmRecursive    = regexp.MustCompile(`(?:^|[;&|(\n]|\bsudo|\bthen|\bdo|\bxargs)\s*(rm\s+((?:-[a-zA-Z]+\s+|--[a-z-]+\s+)+)([^;&|\n]*))`)
	testRunner     = regexp.MustCompile(`(?i)(?:^|[\s;&|(/])(?:pytest|py\.test|go\s+test|npm\s+(?:run\s+)?test|yarn\s+test|pnpm\s+(?:run\s+)?test|npx\s+(?:jest|vitest)|jest|vitest|cargo\s+test|mvn\s+test|gradle\s+test|make\s+(?:test|check)|ctest|rspec|phpunit|tox|nox|python3?\s+-m\s+(?:pytest|unittest))\b`)
	commitMsgArg   = regexp.MustCompile(`(?s)\bgit\b[^;&|\n]*?\scommit\b.*?\s-(?:[a-zA-Z]*m|-message(?:=|\s))\s*("(?:[^"\\]|\\.)*"|'[^']*'|\S+)`)
	vetoPrompt     = regexp.MustCompile(`(?i)^\s*(no\b|nope\b|stop\b|wait\b|revert\b|undo\b|don'?t\b|wrong\b|that'?s (not|wrong)\b)`)
)

// isDestructive flags commands worth a human's attention: force pushes, hard
// resets, dropped tables, and recursive deletes of anything but temporary or
// relative build paths.
func isDestructive(cmd string) bool {
	_, ok := destructiveFragment(cmd)
	return ok
}

// destructiveFragment returns the part of cmd that makes it destructive.
func destructiveFragment(cmd string) (string, bool) {
	if m := destructiveCmd.FindString(cmd); m != "" {
		i := strings.Index(cmd, m)
		end := i + len(m)
		if j := strings.IndexAny(cmd[end:], ";&|\n"); j >= 0 {
			end += j
		} else {
			end = len(cmd)
		}
		return strings.TrimSpace(cmd[i:end]), true
	}
	for _, m := range rmRecursive.FindAllStringSubmatch(cmd, -1) {
		if !strings.ContainsAny(m[2], "rR") {
			continue
		}
		for _, a := range strings.Fields(m[3]) {
			a = strings.Trim(a, `"'`)
			switch {
			case a == "/" || a == "~" || a == "*" || a == "." || a == ".." || strings.HasPrefix(a, "~/") || a == "/*",
				strings.HasPrefix(a, "/") && !strings.HasPrefix(a, "/tmp/") && !strings.HasPrefix(a, "/var/tmp/") && !strings.HasPrefix(a, "/dev/"):
				return strings.TrimSpace(m[1]), true
			}
		}
	}
	return "", false
}

const episodeWindow = `(t.ended IS NULL OR t.ended >= ?) AND t.started < ? AND r.agent_id <> ''`

// ListEpisodes builds the episodes of turns active in [Since, Until).
func (l *EventLog) ListEpisodes(ctx context.Context, q EpisodeQuery) (EpisodePage, error) {
	page := EpisodePage{Episodes: []Episode{}}
	if q.Until.IsZero() {
		q.Until = time.Now().Add(time.Minute)
	}
	if q.Gap <= 0 {
		q.Gap = EpisodeGap
	}
	seen, err := l.StoryLastSeen(ctx)
	if err != nil {
		return page, err
	}
	page.LastSeen = seen
	where, args := episodeWindow, []any{formatTS(q.Since), formatTS(q.Until)}
	if q.AgentID != "" {
		where, args = where+` AND r.agent_id = ?`, append(args, q.AgentID)
	}
	rows, err := l.r.QueryContext(ctx, `SELECT `+turnSummaryCols+`, t.summary FROM turns t JOIN runs r USING (run_id) WHERE `+where+
		fmt.Sprintf(` ORDER BY t.started DESC LIMIT %d`, episodeMaxTurns+1), args...)
	if err != nil {
		return page, err
	}
	var turns []*episodeTurn
	byID := map[string]*episodeTurn{}
	for rows.Next() {
		et := &episodeTurn{}
		ts, err := scanTurnSummary(extraScanner{rows, []any{&et.Summary}}, 0)
		if err != nil {
			rows.Close()
			return page, err
		}
		et.TurnSummary = ts
		turns = append(turns, et)
		byID[et.TurnID] = et
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(turns) > episodeMaxTurns {
		turns, page.Capped = turns[:episodeMaxTurns], true
	}
	if len(turns) == 0 {
		return page, nil
	}
	sub := `SELECT t.turn_id FROM turns t JOIN runs r USING (run_id) WHERE ` + where
	if err := l.loadEpisodeEffects(ctx, sub, args, byID); err != nil {
		return page, err
	}
	if err := l.loadEpisodeFails(ctx, sub, args, byID); err != nil {
		return page, err
	}
	// Oldest first per agent for segmentation.
	sort.Slice(turns, func(i, j int) bool {
		if turns[i].AgentID != turns[j].AgentID {
			return turns[i].AgentID < turns[j].AgentID
		}
		return turns[i].Started.Before(turns[j].Started)
	})
	var cur []*episodeTurn
	flush := func(brk string) {
		if len(cur) > 0 {
			page.Episodes = append(page.Episodes, buildEpisode(cur, brk, seen))
		}
		cur = nil
	}
	brk := "start"
	for _, t := range turns {
		if len(cur) > 0 {
			prev := cur[len(cur)-1]
			if b := episodeBreak(prev, t, q.Gap); b != "" || prev.AgentID != t.AgentID {
				if prev.AgentID != t.AgentID {
					b = "start"
				}
				flush(brk)
				brk = b
			}
		}
		cur = append(cur, t)
	}
	flush(brk)
	markOverlaps(page.Episodes, byID)
	// The agent's latest episode ended with a question to the user: it is
	// waiting for an answer.
	latest := map[string]int{}
	for i, e := range page.Episodes {
		if j, ok := latest[e.AgentID]; !ok || e.LastActivity.After(page.Episodes[j].LastActivity) {
			latest[e.AgentID] = i
		}
	}
	for i := range page.Episodes {
		page.Episodes[i].Importance += 3 * len(page.Episodes[i].Overlaps)
	}
	for i := range page.Episodes {
		if j, ok := latest[page.Episodes[i].AgentID]; ok && j != i {
			page.Episodes[i].Question = "" // a later episode followed it
		}
	}
	for _, i := range latest {
		if e := &page.Episodes[i]; e.Question != "" && e.Status != EpisodeRunning {
			e.Status = EpisodeNeedsYou
			e.Importance += 8
		}
	}
	sort.SliceStable(page.Episodes, func(i, j int) bool {
		return page.Episodes[i].LastActivity.After(page.Episodes[j].LastActivity)
	})
	return page, nil
}

func (l *EventLog) loadEpisodeEffects(ctx context.Context, sub string, args []any, byID map[string]*episodeTurn) error {
	rows, err := l.r.QueryContext(ctx, `SELECT s.turn_id, s.step_id, e.kind, e.target, e.seq, e.ts,
		(coalesce(json_extract(e.detail, '$.exit_code'), s.exit_code, 0) <> 0 OR s.ok = 0)
		FROM effects e JOIN steps s USING (step_id)
		WHERE s.turn_id IN (`+sub+`) AND e.kind IN ('file_write', 'file_edit', 'git_commit', 'git_push', 'exec')
		ORDER BY e.seq`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, ts string
		var e episodeEffect
		var failed sql.NullBool
		if err := rows.Scan(&id, &e.Step, &e.Kind, &e.Target, &e.Seq, &ts, &failed); err != nil {
			return err
		}
		e.TS, _ = time.Parse(tsLayout, ts)
		e.Failed = e.Kind == EffectExec && failed.Valid && failed.Bool
		if t := byID[id]; t != nil {
			t.effects = append(t.effects, e)
		}
	}
	return rows.Err()
}

func (l *EventLog) loadEpisodeFails(ctx context.Context, sub string, args []any, byID map[string]*episodeTurn) error {
	rows, err := l.r.QueryContext(ctx, `SELECT ch.turn_id, ch.reason, coalesce(ch.evidence_seq, 0), c.kind, c.text, c.clause FROM checks ch JOIN contracts c USING (contract_id)
		WHERE ch.result = 'fail' AND ch.turn_id IN (`+sub+`) ORDER BY coalesce(ch.evidence_seq, 0), ch.check_id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, clause string
		var f episodeFail
		if err := rows.Scan(&id, &f.Reason, &f.Seq, &f.Kind, &f.Text, &clause); err != nil {
			return err
		}
		if f.Text == "" {
			f.Text = clause
		}
		if t := byID[id]; t != nil {
			t.fails = append(t.fails, f)
		}
	}
	return rows.Err()
}

// episodeBreak says why t starts a new episode after prev ("" if it does not).
func episodeBreak(prev, t *episodeTurn, gap time.Duration) string {
	prevEnd := prev.Started
	if prev.Ended != nil {
		prevEnd = *prev.Ended
	}
	switch {
	case t.Started.Sub(prevEnd) > gap:
		return "idle " + shortDur(t.Started.Sub(prevEnd))
	case prev.CWD != "" && t.CWD != "" && prev.CWD != t.CWD:
		return "moved to " + t.CWD
	case prev.GitBranch != "" && t.GitBranch != "" && prev.GitBranch != t.GitBranch:
		return "switched to branch " + t.GitBranch
	case t.PromptSource != prev.PromptSource:
		return "prompt from " + t.PromptSource
	}
	for _, e := range prev.effects {
		if e.Kind == EffectGitPush {
			return "after a push"
		}
	}
	return ""
}

func shortDur(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return redact.ClipHead(strings.TrimSpace(s), n)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func buildEpisode(ts []*episodeTurn, brk string, seen time.Time) Episode {
	first, last := ts[0], ts[len(ts)-1]
	ep := Episode{ID: "ep:" + first.TurnID, AgentID: first.AgentID, SiteID: first.SiteID, AgentKind: first.AgentKind, Started: first.Started, Break: brk,
		CWD: last.CWD, Branch: last.GitBranch, GoalSource: first.PromptSource, Files: []string{}, Moments: []Moment{}, Why: []string{}}
	// The goal is the first prompt a person wrote; turns started by a
	// finished background task only fall back to their title.
	for _, t := range ts {
		if _, bg := taskNotificationTitle(t.Prompt); !bg && strings.TrimSpace(t.Prompt) != "" {
			ep.Goal, ep.GoalSource = firstLine(t.Prompt, 200), t.PromptSource
			break
		}
	}
	if ep.Goal == "" {
		ep.Goal = firstLine(first.Title, 200)
	}
	files := map[string]bool{}
	var lastCommit int64
	writeSeq := map[string]int64{}
	var destructive []string
	var moments []Moment
	stepCmd := map[string]string{}
	failsByCmd := map[string]int{}
	var flailCmd string
	testFailing := map[string]bool{}
	lastTest, lastTestFailed := "", false
	totalFails := 0
	for i, t := range ts {
		ep.TurnIDs = append(ep.TurnIDs, t.TurnID)
		ep.Turns++
		ep.Steps += t.Steps
		ep.Checks.Pass += t.Checks.Pass
		ep.Checks.Fail += t.Checks.Fail
		ep.Checks.Unknown += t.Checks.Unknown
		end := t.Started
		if t.Ended != nil {
			end = *t.Ended
			if seen.Before(end) {
				ep.NewTurns++
			}
		}
		if end.After(ep.LastActivity) {
			ep.LastActivity = end
		}
		if t.Ended != nil && t.Ended.Sub(t.Started) >= 45*time.Minute {
			moments = append(moments, Moment{Kind: "long_turn", Text: "long turn: " + shortDur(t.Ended.Sub(t.Started)), TurnID: t.TurnID, TS: *t.Ended, Seq: t.SeqEnd, weight: 2})
		}
		for _, e := range t.effects {
			if e.Kind == EffectExec {
				stepCmd[e.Step] = e.Target
			}
		}
		for _, e := range t.effects {
			switch e.Kind {
			case EffectFileWrite, EffectFileEdit:
				p := displayPath(e.Target, t.CWD)
				if !files[p] {
					files[p] = true
					ep.FileCount++
					if len(ep.Files) < episodeMaxFiles {
						ep.Files = append(ep.Files, p)
					}
				}
				writeSeq[p] = e.Seq
			case EffectGitCommit:
				ep.Commits++
				lastCommit = e.Seq
				txt := "committed"
				if e.Target != "" {
					txt += " " + redact.ClipHead(e.Target, 12)
				}
				if subj := commitSubject(stepCmd[e.Step]); subj != "" {
					txt += ": " + redact.ClipHead(subj, 60)
				}
				moments = append(moments, Moment{Kind: "commit", Text: txt, TurnID: t.TurnID, TS: e.TS, Seq: e.Seq, weight: 3})
			case EffectGitPush:
				ep.Pushes++
				txt := "pushed"
				if e.Target != "" {
					txt += " " + redact.ClipHead(e.Target, 60)
				}
				moments = append(moments, Moment{Kind: "push", Text: txt, TurnID: t.TurnID, TS: e.TS, Seq: e.Seq, weight: 6})
			case EffectExec:
				key := redact.ClipHead(normalizeCommand(firstLine(e.Target, 400)), 120)
				if e.Failed {
					failsByCmd[key]++
					if failsByCmd[key] >= 3 && (flailCmd == "" || failsByCmd[key] > failsByCmd[flailCmd]) {
						flailCmd = key
					}
				}
				if testRunner.MatchString(e.Target) {
					lastTest, lastTestFailed = key, e.Failed
					switch {
					case e.Failed && !testFailing[key]:
						testFailing[key] = true
						moments = append(moments, Moment{Kind: "tests_failed", Text: "tests failed: " + redact.ClipHead(key, 60), TurnID: t.TurnID, TS: e.TS, Seq: e.Seq, weight: 6})
					case !e.Failed && testFailing[key]:
						testFailing[key] = false
						moments = append(moments, Moment{Kind: "tests_recovered", Text: "tests pass again: " + redact.ClipHead(key, 50), TurnID: t.TurnID, TS: e.TS, Seq: e.Seq, weight: 4})
					}
				}
				if frag, ok := destructiveFragment(e.Target); ok {
					c := firstLine(frag, 100)
					destructive = append(destructive, c)
					moments = append(moments, Moment{Kind: "destructive", Text: "ran " + c, TurnID: t.TurnID, TS: e.TS, Seq: e.Seq, weight: 10})
				}
			}
		}
		if len(t.fails) > 0 {
			totalFails += len(t.fails)
			if ep.FirstFail == nil {
				f := t.fails[0]
				ep.FirstFail = &FailNote{Text: redact.ClipHead(f.Text, 200), Reason: redact.ClipHead(f.Reason, 200), Kind: f.Kind, TurnID: t.TurnID}
				when := t.Started
				if t.Ended != nil {
					when = *t.Ended
				}
				moments = append(moments, Moment{Kind: "check_failed", Text: "check failed: " + redact.ClipHead(f.Text, 80), TurnID: t.TurnID, TS: when, Seq: f.Seq, weight: 7})
			}
		}
		if (t.Outcome == "aborted" || t.Outcome == "interrupted") && t.Ended != nil {
			moments = append(moments, Moment{Kind: t.Outcome, Text: t.Outcome + ": " + firstLine(t.Title, 70), TurnID: t.TurnID, TS: *t.Ended, Seq: t.SeqEnd, weight: 5})
		}
		if i > 0 && vetoPrompt.MatchString(t.Prompt) {
			moments = append(moments, Moment{Kind: "user_veto", Text: "you said: " + firstLine(t.Prompt, 70), TurnID: t.TurnID, TS: t.Started, Seq: t.SeqStart, weight: 8})
		}
	}
	if ep.FirstFail != nil {
		ep.FirstFail.More = totalFails - 1
	}
	for _, s := range writeSeq {
		if s > lastCommit {
			ep.Uncommitted++
		}
	}
	if last.Ended != nil && last.Outcome != "running" {
		e := *last.Ended
		ep.Ended = &e
	}
	switch {
	case last.Outcome == "running":
		ep.Status = EpisodeRunning
	case ep.Checks.Fail > 0:
		ep.Status = EpisodeFailing
	case last.Outcome == "aborted":
		ep.Status = EpisodeAborted
	case last.Outcome == "interrupted":
		ep.Status = EpisodeInterrupted
	default:
		ep.Status = EpisodeDone
	}
	if last.Outcome == "running" {
		ep.LeftOff, ep.LeftOffTurn = "working on: "+firstLine(last.Prompt, 200), last.TurnID
	} else if s := strings.TrimSpace(last.Summary); s != "" {
		ep.LeftOff, ep.LeftOffTurn = lastParagraph(s, 240), last.TurnID
		if last.Outcome == "done" {
			ep.Question = endingQuestion(s)
		}
	}
	// Key moments: the heaviest few, shown in time order.
	sort.SliceStable(moments, func(i, j int) bool { return moments[i].weight > moments[j].weight })
	if len(moments) > episodeMaxMoments {
		moments = moments[:episodeMaxMoments]
	}
	sort.SliceStable(moments, func(i, j int) bool { return moments[i].TS.Before(moments[j].TS) })
	ep.Moments = append(ep.Moments, moments...)
	ep.Headline = episodeHeadline(ep, ts)
	ep.Why = episodeWhy(ep, destructive)
	if flailCmd != "" && len(ep.Why) < episodeMaxWhy {
		ep.Why = append(ep.Why, fmt.Sprintf("the same command failed %d times: %s", failsByCmd[flailCmd], redact.ClipHead(flailCmd, 80)))
	}
	if lastTest != "" && lastTestFailed && ep.Status != EpisodeRunning && len(ep.Why) < episodeMaxWhy {
		ep.Why = append(ep.Why, "tests were still failing at the end: "+redact.ClipHead(lastTest, 80))
	}
	for _, m := range moments {
		ep.Importance += m.weight
	}
	ep.Importance += 5 * len(ep.Why)
	if ep.Checks.Fail > 0 {
		ep.Importance += 5
	}
	return ep
}

// commitSubject is the first line of a git commit message given with -m in
// the command (a heredoc message: its first line).
func commitSubject(cmd string) string {
	m := commitMsgArg.FindStringSubmatch(cmd)
	if m == nil {
		return ""
	}
	msg := m[1]
	if strings.HasPrefix(msg, `"$(cat`) || strings.HasPrefix(msg, `"$(`) {
		// -m "$(cat <<'EOF'\nsubject\n...EOF\n)": the line after the heredoc opener.
		i := strings.Index(cmd, m[1])
		rest := cmd[i:]
		if j := strings.IndexByte(rest, '\n'); j >= 0 {
			return firstLine(rest[j+1:], 120)
		}
		return ""
	}
	if len(msg) >= 2 && (msg[0] == '"' || msg[0] == '\'') {
		msg = msg[1 : len(msg)-1]
	}
	msg = strings.ReplaceAll(msg, `\"`, `"`)
	return firstLine(strings.ReplaceAll(msg, `\n`, "\n"), 120)
}

var questionSentence = regexp.MustCompile(`[^.!?\n]*\?`)

// endingQuestion is the question a final message ends with ("" if its last
// paragraph asks nothing).
func endingQuestion(s string) string {
	paras := strings.Split(strings.TrimSpace(s), "\n\n")
	p := strings.TrimSpace(paras[len(paras)-1])
	if !strings.Contains(p, "?") {
		return ""
	}
	qs := questionSentence.FindAllString(p, -1)
	if len(qs) == 0 {
		return ""
	}
	q := strings.TrimSpace(qs[len(qs)-1])
	q = strings.TrimLeft(q, "-•> ")
	return redact.ClipHead(strings.Join(strings.Fields(q), " "), 200)
}

// lastParagraph is the end of the agent's final message, where the outcome
// and any question usually are.
func lastParagraph(s string, n int) string {
	paras := strings.Split(strings.TrimSpace(s), "\n\n")
	p := strings.TrimSpace(paras[len(paras)-1])
	if len(p) < 40 && len(paras) > 1 {
		p = strings.TrimSpace(paras[len(paras)-2]) + " " + p
	}
	return redact.ClipHead(strings.Join(strings.Fields(p), " "), n)
}

// displayPath shows a written path relative to the turn's cwd when it is
// under it.
func displayPath(target, cwd string) string {
	if cwd != "" && strings.HasPrefix(target, strings.TrimSuffix(cwd, "/")+"/") {
		return strings.TrimPrefix(target, strings.TrimSuffix(cwd, "/")+"/")
	}
	return target
}

// commonDir is the deepest directory shared by the files ("" if none).
func commonDir(files []string) string {
	if len(files) == 0 {
		return ""
	}
	dir := path.Dir(files[0])
	for _, f := range files[1:] {
		for dir != "." && dir != "/" && !strings.HasPrefix(f, dir+"/") {
			dir = path.Dir(dir)
		}
	}
	if dir == "." || dir == "/" {
		return ""
	}
	return dir
}

func episodeHeadline(ep Episode, ts []*episodeTurn) string {
	var parts []string
	switch {
	case ep.FileCount == 1:
		parts = append(parts, "edited "+path.Base(ep.Files[0]))
	case ep.FileCount > 1:
		s := "edited " + plural(ep.FileCount, "file")
		if d := commonDir(ep.Files); d != "" && ep.FileCount <= len(ep.Files) {
			s += " in " + d
		}
		parts = append(parts, s)
	}
	if ep.Commits > 0 {
		parts = append(parts, "committed"+map[bool]string{true: "", false: fmt.Sprintf(" %d", ep.Commits)}[ep.Commits == 1])
	}
	if ep.Pushes > 0 {
		parts = append(parts, "pushed")
	}
	if len(parts) == 0 {
		if ep.Steps == 0 {
			parts = append(parts, "answered "+plural(ep.Turns, "prompt"))
		} else {
			parts = append(parts, "investigated ("+plural(ep.Steps, "step")+", no file changes)")
		}
	}
	h := strings.Join(parts, ", ")
	h = strings.ToUpper(h[:1]) + h[1:]
	switch ep.Status {
	case EpisodeRunning:
		h += "; still running"
	case EpisodeAborted, EpisodeInterrupted:
		h += "; " + ep.Status
	}
	if ep.Checks.Fail > 0 {
		h += fmt.Sprintf("; %d of %d checks fail", ep.Checks.Fail, ep.Checks.Fail+ep.Checks.Pass)
	}
	return h
}

func episodeWhy(ep Episode, destructive []string) []string {
	why := []string{}
	if len(destructive) > 0 {
		why = append(why, "ran a destructive command: "+destructive[0])
	}
	if ep.Pushes > 0 && ep.Checks.Fail > 0 {
		why = append(why, fmt.Sprintf("pushed while %s failed", plural(ep.Checks.Fail, "check")))
	}
	if ep.Uncommitted > 0 && ep.Status != EpisodeRunning && (ep.Commits > 0 || ep.Pushes > 0) {
		why = append(why, plural(ep.Uncommitted, "file")+" changed after the last commit")
	}
	if ep.Status == EpisodeAborted || ep.Status == EpisodeInterrupted {
		why = append(why, "the last turn was "+ep.Status+"; the work may be half done")
	}
	if len(why) > episodeMaxWhy {
		why = why[:episodeMaxWhy]
	}
	return why
}

// markOverlaps notes files written by more than one agent in the window.
func markOverlaps(eps []Episode, byID map[string]*episodeTurn) {
	type writer struct {
		agent string
		ep    int
	}
	byFile := map[string][]writer{}
	for i, ep := range eps {
		seen := map[string]bool{}
		for _, id := range ep.TurnIDs {
			t := byID[id]
			for _, e := range t.effects {
				if e.Kind != EffectFileWrite && e.Kind != EffectFileEdit {
					continue
				}
				abs, ok := resolveTarget(e.Target, t.CWD)
				if !ok || seen[abs] {
					continue
				}
				seen[abs] = true
				byFile[abs] = append(byFile[abs], writer{ep.AgentID, i})
			}
		}
	}
	for file, ws := range byFile {
		for _, w := range ws {
			for _, o := range ws {
				if o.agent == w.agent || len(eps[w.ep].Overlaps) >= 3 {
					continue
				}
				dup := false
				for _, x := range eps[w.ep].Overlaps {
					dup = dup || (x.File == file && x.AgentID == o.agent)
				}
				if !dup {
					eps[w.ep].Overlaps = append(eps[w.ep].Overlaps, FileOverlap{File: file, AgentID: o.agent})
				}
			}
		}
	}
	for i := range eps {
		sort.Slice(eps[i].Overlaps, func(a, b int) bool { return eps[i].Overlaps[a].File < eps[i].Overlaps[b].File })
	}
}

// StoryLastSeen is when the user last caught up in the Story view (24h ago
// on a new database).
func (l *EventLog) StoryLastSeen(ctx context.Context) (time.Time, error) {
	var v string
	err := l.r.QueryRowContext(ctx, `SELECT value FROM loom_meta WHERE key = 'story_last_seen'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Second), nil
	}
	if err != nil {
		return time.Time{}, err
	}
	t, _ := time.Parse(tsLayout, v)
	return t, nil
}

// SetStoryLastSeen records that the user caught up at t.
func (l *EventLog) SetStoryLastSeen(ctx context.Context, t time.Time) error {
	return l.setMeta(ctx, "story_last_seen", formatTS(t))
}
