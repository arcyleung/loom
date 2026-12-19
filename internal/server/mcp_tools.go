package server

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/notes"
	"loom/internal/redact"
	"loom/internal/trajectory"
	"sort"
	"strings"
	"time"
	"unicode"
)

func (s *Server) mcpTools() []mcpTool {
	agentRef := map[string]any{
		"agent_id": strProp("agent_id from list_agents (agent-<hex>), the same id as the agent's Notes graph node"),
		"pane_id":  strProp("tmux pane id such as %2; only needed when the session has several agent panes"),
	}
	withAgent := func(extra map[string]any) map[string]any {
		props := map[string]any{}
		for k, v := range agentRef {
			props[k] = v
		}
		for k, v := range extra {
			props[k] = v
		}
		return props
	}
	tools := []mcpTool{
		{
			name: "list_agents", title: "List agents",
			description: "List every live agent pane Loom sees: agent_id, site, host, tmux session/pane, agent kind (claude, codex, ...), working directory, the agent's own title (Claude Code sets it to its current task), the user's tag, activity (working/idle and for how long), notes the user attached in the Notes graph, and the last message exchanged through Loom. Also lists sites that are unreachable.",
			schema:      objSchema(nil, map[string]any{"site_id": strProp("only list agents on this site")}),
			handler:     s.toolListAgents,
		},
		{
			name: "find_agents", title: "Find agents by topic",
			description: "Find which agent is working on something. Returns ALL live agents ranked by lexical matches of the query against their working directory, title, tag, Notes, event log and recent screen output, with the evidence for each. The rank is only a hint: judge semantically from the evidence (e.g. 'stable diffusion' matches an agent in a 'sdxl' directory), and look at lower-ranked agents too.",
			schema: objSchema([]string{"query"}, map[string]any{
				"query":        strProp("what to look for, in natural language"),
				"screen_lines": intProp("recent screen lines to scan and return per agent (default 40, 0 to skip screen capture)", 0, 200),
			}),
			handler: s.toolFindAgents,
		},
		{
			name: "read_agent_screen", title: "Read agent screen",
			description: "Return the most recent terminal output of an agent pane (visible screen plus scrollback), to see what it is doing right now.",
			schema:      objSchema([]string{"agent_id"}, withAgent(map[string]any{"lines": intProp("number of lines to capture (default 60)", 1, 500), "raw": map[string]any{"type": "boolean", "description": "keep blank lines, borders and padding (default false)"}})),
			handler:     s.toolReadScreen,
		},
		{
			name: "get_notes_graph", title: "Get Notes graph",
			description: "Return the Notes mind map hosted on the Loom head: sites, their agent sessions (topic shows session, agent and cwd) and the user's notes. 'outline' gives one '[node id] topic' line per node; 'json' gives the full Mind Elixir data.",
			schema:      objSchema(nil, map[string]any{"format": map[string]any{"type": "string", "enum": []string{"outline", "json"}, "description": "default outline"}}),
			handler:     s.toolGetGraph,
		},
		{
			name: "search_notes", title: "Search Notes and log",
			description: "Search the Notes graph (topics, notes, tags, cwd, titles) and the agent event log (full text). Returns matching node ids with topics and the newest matching events.",
			schema:      objSchema([]string{"query"}, map[string]any{"query": strProp("text to search for")}),
			handler:     s.toolSearchNotes,
		},
		{
			name: "query_events", title: "Query event log",
			description: "Query the agent event log in head order (seq is the authoritative order across all agents and sites). Kinds: send, ask, reply, timeout (messages via MCP), activity (working/idle transitions), cwd, title, tag, session_start, session_end, site_status, health and agent_health (periodic resource samples; raw values are in the SQL table samples), plus ingested kinds such as git_push or ci. Use after_seq/before_seq to see what happened around an event.",
			schema: objSchema(nil, map[string]any{
				"agent_ids":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "only these agents"},
				"site_id":    strProp("only this site"),
				"kinds":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "only these kinds"},
				"repo":       strProp("only events for this repo (ingested events)"),
				"text":       strProp("full-text filter; words are prefix matches"),
				"after_seq":  map[string]any{"type": "integer", "description": "events with seq greater than this"},
				"before_seq": map[string]any{"type": "integer", "description": "events with seq less than this"},
				"since":      strProp("RFC 3339 time; events at or after it"),
				"until":      strProp("RFC 3339 time; events before it"),
				"limit":      intProp("max events (default 100)", 1, 1000),
				"order":      map[string]any{"type": "string", "enum": []string{"asc", "desc"}, "description": "by seq; default asc (oldest first)"},
			}),
			handler: s.toolQueryEvents,
		},
		{
			name: "query_events_sql", title: "SQL over event log",
			description: "Run one read-only SQLite SELECT over the event log for ad-hoc analysis. Table events(seq INTEGER PRIMARY KEY, ts TEXT, observed_ts TEXT, site_id, agent_id, pane_id, kind, source, actor, repo, ref, commit_sha, text TEXT, truncated INTEGER, attrs TEXT JSON). Timestamps are fixed-width UTC 'YYYY-MM-DDTHH:MM:SS.nnnnnnnnnZ' strings, so they compare as text. Full text: events_fts(text) with rowid = seq, e.g. seq IN (SELECT rowid FROM events_fts WHERE events_fts MATCH 'sdxl*'). Order by seq for causal order. Trajectory tables in the same database (join turns to runs for agent_id/site_id): runs(run_id, agent_id, pane_key, site_id, agent_kind, session_id, transcript_path, title, spool_parsed_to, spool_transcribed_to, started, ended, ...), turns(turn_id, run_id, seq_start, seq_end, started, ended, prompt, prompt_source, outcome done|aborted|interrupted|running, summary, cwd, git_branch, permission_mode, transcribed_at, steno_job_id, spool_start), steps(step_id, turn_id, seq, ts, tool, target, input_clip, ok, exit_code, duration_ms, error_clip), effects(effect_id, step_id, seq, ts, kind file_write|file_edit|exec|git_commit|git_push|fetch, target, basename, detail JSON) (seq = the event's seq), contracts(contract_id, scope step|turn|agent|site|global, scope_ref, turn_id, kind input|output|pre|post|invariant|error|expects, text, clause JSON or '' when descriptive, note, author, status inferred|accepted|edited|rejected, backend, model, prompt_version, transcribed_at, steno_job_id, created, created_seq), checks(check_id, contract_id, agent_id, site_id, turn_id, step_id, result pass|fail|unknown, evidence_seq, reason, detail JSON, attempts, checked_at) and steno_jobs(job_id, agent_id, site_id, turn_from, turn_to, turns, steps, cause, backend, model, prompt_version, status running|done|error, est_tokens, tokens_in, tokens_out, tokens_total, latency_ms, inserted, skipped, rejected_clauses, error, created, finished).",
			schema: objSchema([]string{"sql"}, map[string]any{
				"sql":      strProp("a single SELECT or WITH ... SELECT statement"),
				"max_rows": intProp("row cap (default 200)", 1, 1000),
			}),
			handler: s.toolQuerySQL,
		},
	}
	tools = append(tools, s.mcpContractTools()...)
	tools = append(tools, s.mcpProbeTools()...)
	tools = append(tools, s.mcpTrajectoryTools()...)
	tools = append(tools, s.mcpStenoTools()...)
	return append(tools, s.mcpWriteTools(withAgent)...)
}

// userNotes returns the text of user notes under a graph node (not live
// nodes), depth first, capped.
func userNotes(data map[string]any, nodeID string) []string {
	root, _ := data["nodeData"].(map[string]any)
	if root == nil {
		return nil
	}
	node := notes.IndexNotes(root).Nodes[nodeID]
	var out []string
	var walk func(n map[string]any, depth int)
	walk = func(n map[string]any, depth int) {
		for _, c := range notes.Children(n) {
			child, _ := c.(map[string]any)
			if child == nil || len(out) >= 20 {
				continue
			}
			if meta, _ := child["metadata"].(map[string]any); meta != nil && meta["loom"] != nil {
				continue
			}
			if topic, _ := child["topic"].(string); topic != "" {
				out = append(out, strings.Repeat("  ", depth)+truncateRunes(topic, 300))
			}
			if depth < 4 {
				walk(child, depth+1)
			}
		}
	}
	if node != nil {
		walk(node, 0)
	}
	return out
}

type agentSummary struct {
	fleet.AgentPane
	Notes       []string     `json:"notes,omitempty"`
	LastMessage *event.Event `json:"last_message,omitempty"`
}

func (s *Server) summarizeAgents(ctx context.Context, agents []fleet.AgentPane) []agentSummary {
	data := s.Notes.Get().Data
	out := make([]agentSummary, 0, len(agents))
	for _, a := range agents {
		sum := agentSummary{AgentPane: a, Notes: userNotes(data, a.AgentID)}
		if s.Events != nil {
			if evs, err := s.Events.Query(ctx, trajectory.EventQuery{AgentIDs: []string{a.AgentID}, Kinds: []string{event.EventSend, event.EventAsk, event.EventReply, event.EventTimeout}, Desc: true, Limit: 1}); err == nil && len(evs) == 1 {
				e := evs[0]
				e.Text = truncateRunes(e.Text, 500)
				sum.LastMessage = &e
			}
		}
		out = append(out, sum)
	}
	return out
}

func (s *Server) toolListAgents(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
	var a struct {
		SiteID string `json:"site_id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	type siteIssue struct {
		SiteID string `json:"site_id"`
		Status string `json:"status"`
		Error  string `json:"error,omitempty"`
	}
	issues := []siteIssue{}
	for _, st := range s.Manager.Snapshot() {
		if (a.SiteID == "" || st.Site.ID == a.SiteID) && st.Status != "healthy" {
			issues = append(issues, siteIssue{st.Site.ID, st.Status, st.Error})
		}
	}
	return map[string]any{"agents": s.summarizeAgents(ctx, s.Manager.Agents(a.SiteID)), "unavailable_sites": issues}, nil
}

var findStopwords = map[string]bool{}

func init() {
	for _, w := range strings.Fields("a an the my our your their is are was were be been being am of on in into onto at to for from with by about which what who whom whose where when how why that this these those it its agent agents session sessions looking look working work doing do does did currently current now setup set up running run thing stuff project please find show tell me i we you any some all and or") {
		findStopwords[w] = true
	}
}

func queryTerms(q string) []string {
	var terms []string
	seen := map[string]bool{}
	for _, f := range strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '.'
	}) {
		f = strings.Trim(f, "-.")
		if len(f) < 2 || findStopwords[f] || seen[f] {
			continue
		}
		seen[f] = true
		terms = append(terms, f)
	}
	return terms
}

func squash(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

type findEvidence struct {
	Field   string `json:"field"`
	Term    string `json:"term"`
	Snippet string `json:"snippet"`
}

// matchField reports whether term occurs in text, directly or ignoring spaces
// and punctuation ("stablediffusion" matches "Stable Diffusion"), with a
// snippet around the first direct match.
func matchField(text, term string) (string, bool) {
	lower := strings.ToLower(text)
	if i := strings.Index(lower, term); i >= 0 {
		start, end := max(0, i-60), min(len(text), i+len(term)+60)
		for start > 0 && !redact.IsRuneStart(text[start]) {
			start--
		}
		for end < len(text) && !redact.IsRuneStart(text[end]) {
			end++
		}
		return strings.Join(strings.Fields(text[start:end]), " "), true
	}
	if t := squash(term); len(t) >= 4 && strings.Contains(squash(text), t) {
		return "(matched ignoring spaces/punctuation)", true
	}
	return "", false
}

func (s *Server) toolFindAgents(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
	a := struct {
		Query       string `json:"query"`
		ScreenLines *int   `json:"screen_lines"`
	}{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Query) == "" {
		return nil, fmt.Errorf("query is required")
	}
	lines := 40
	if a.ScreenLines != nil {
		lines = min(max(*a.ScreenLines, 0), 200)
	}
	agents := s.Manager.Agents("")
	var screens map[string]string
	if lines > 0 {
		screens = s.Manager.CapturePanes(ctx, agents, lines)
	}
	terms := queryTerms(a.Query)
	type ranked struct {
		agentSummary
		Score      int            `json:"score"`
		Evidence   []findEvidence `json:"evidence"`
		ScreenTail string         `json:"screen_tail,omitempty"`
	}
	weights := []struct {
		field  string
		weight int
	}{{"title", 3}, {"cwd", 3}, {"tag", 3}, {"notes", 2}, {"events", 2}, {"screen", 1}}
	var out []ranked
	for _, sum := range s.summarizeAgents(ctx, agents) {
		fields := map[string]string{"title": sum.Title, "cwd": sum.CWD, "tag": sum.Tag, "notes": strings.Join(sum.Notes, "\n")}
		if s.Events != nil {
			if evs, err := s.Events.Query(ctx, trajectory.EventQuery{AgentIDs: []string{sum.AgentID}, Desc: true, Limit: 30}); err == nil {
				var texts []string
				for _, e := range evs {
					texts = append(texts, e.Text)
				}
				fields["events"] = strings.Join(texts, "\n")
			}
		}
		screen := screens[fleet.CaptureKey(sum.AgentPane)]
		fields["screen"] = screen
		r := ranked{agentSummary: sum, Evidence: []findEvidence{}}
		for _, term := range terms {
			for _, w := range weights {
				if snippet, ok := matchField(fields[w.field], term); ok {
					r.Score += w.weight
					r.Evidence = append(r.Evidence, findEvidence{Field: w.field, Term: term, Snippet: snippet})
				}
			}
		}
		if screen != "" {
			r.ScreenTail = fleet.TailLines(fleet.CompactScreen(screen), 20)
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return map[string]any{
		"query":   a.Query,
		"terms":   terms,
		"note":    "All live agents are listed; the score counts literal term matches only. Decide from the evidence, titles, cwd and screen tails which agent fits the query semantically.",
		"agents":  out,
		"checked": time.Now().UTC(),
	}, nil
}

func (s *Server) toolReadScreen(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
	var a struct {
		AgentID string `json:"agent_id"`
		PaneID  string `json:"pane_id"`
		Lines   int    `json:"lines"`
		Raw     bool   `json:"raw"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	agent, err := s.Manager.ResolveAgent(a.AgentID, a.PaneID)
	if err != nil {
		return nil, err
	}
	lines := a.Lines
	if lines <= 0 {
		lines = 60
	}
	screen, ok := s.Manager.CapturePanes(ctx, []fleet.AgentPane{agent}, min(lines, 500))[fleet.CaptureKey(agent)]
	if !ok {
		return nil, fmt.Errorf("could not capture %s pane %s on %s", agent.AgentID, agent.PaneID, agent.SiteID)
	}
	if !a.Raw {
		screen = fleet.CompactScreen(screen)
	}
	return map[string]any{"agent": agent, "lines": lines, "screen": screen}, nil
}

func (s *Server) toolGetGraph(_ context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
	var a struct {
		Format string `json:"format"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	snap := s.Notes.Get()
	if a.Format == "json" {
		return map[string]any{"version": snap.Version, "data": snap.Data}, nil
	}
	return map[string]any{"version": snap.Version, "outline": notes.NotesOutline(snap.Data)}, nil
}

func (s *Server) toolSearchNotes(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
	var a struct {
		Query string `json:"query"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	res, err := s.searchNotes(ctx, a.Query, 20)
	if err != nil {
		return nil, err
	}
	root, _ := s.Notes.Get().Data["nodeData"].(map[string]any)
	idx := notes.IndexNotes(root)
	type nodeHit struct {
		ID    string `json:"id"`
		Topic string `json:"topic"`
	}
	nodes := []nodeHit{}
	for _, id := range res.Nodes {
		topic, _ := idx.Nodes[id]["topic"].(string)
		nodes = append(nodes, nodeHit{id, topic})
	}
	return map[string]any{"nodes": nodes, "log_hits": res.LogHits}, nil
}

func (s *Server) toolQueryEvents(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
	if s.Events == nil {
		return nil, fmt.Errorf("the event log is disabled on this head")
	}
	var a struct {
		AgentIDs  []string `json:"agent_ids"`
		SiteID    string   `json:"site_id"`
		Kinds     []string `json:"kinds"`
		Repo      string   `json:"repo"`
		Text      string   `json:"text"`
		AfterSeq  int64    `json:"after_seq"`
		BeforeSeq int64    `json:"before_seq"`
		Since     string   `json:"since"`
		Until     string   `json:"until"`
		Limit     int      `json:"limit"`
		Order     string   `json:"order"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	q := trajectory.EventQuery{AgentIDs: a.AgentIDs, SiteID: a.SiteID, Kinds: a.Kinds, Repo: a.Repo, Text: a.Text, AfterSeq: a.AfterSeq, BeforeSeq: a.BeforeSeq, Limit: a.Limit, Desc: a.Order == "desc"}
	for _, t := range []struct {
		raw string
		dst *time.Time
	}{{a.Since, &q.Since}, {a.Until, &q.Until}} {
		if t.raw != "" {
			v, err := time.Parse(time.RFC3339Nano, t.raw)
			if err != nil {
				return nil, fmt.Errorf("invalid time %q: use RFC 3339, e.g. 2026-12-17T03:00:00Z", t.raw)
			}
			*t.dst = v
		}
	}
	evs, err := s.Events.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	if evs == nil {
		evs = []event.Event{}
	}
	return map[string]any{"events": evs}, nil
}

func (s *Server) toolQuerySQL(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
	if s.Events == nil {
		return nil, fmt.Errorf("the event log is disabled on this head")
	}
	var a struct {
		SQL     string `json:"sql"`
		MaxRows int    `json:"max_rows"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	return s.Events.QuerySQL(ctx, a.SQL, a.MaxRows)
}
