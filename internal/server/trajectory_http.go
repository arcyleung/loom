package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"loom/internal/trajectory"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// HTTP and MCP interfaces for trajectories: GET /api/v1/turns,
// /api/v1/turns/{id}, /api/v1/artifacts and the agent_timeline, get_turn and
// list_artifacts tools.

func parseTimeArg(name, v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return t, fmt.Errorf("invalid %s %q: use RFC 3339", name, v)
	}
	return t, nil
}

// turnsArgs is shared by GET /api/v1/turns and agent_timeline.
type turnsArgs struct {
	AgentID       string `json:"agent_id"`
	SiteID        string `json:"site_id"`
	RunID         string `json:"run_id"`
	Outcome       string `json:"outcome"`
	Since         string `json:"since"`
	Until         string `json:"until"`
	AfterSeq      int64  `json:"after_seq"`
	BeforeSeq     int64  `json:"before_seq"`
	Untranscribed bool   `json:"untranscribed"`
	Limit         int    `json:"limit"`
	Order         string `json:"order"`
}

func (a turnsArgs) query() (trajectory.TurnQuery, error) {
	q := trajectory.TurnQuery{AgentID: a.AgentID, SiteID: a.SiteID, RunID: a.RunID, Outcome: a.Outcome, AfterSeq: a.AfterSeq, BeforeSeq: a.BeforeSeq, Untranscribed: a.Untranscribed, Limit: a.Limit}
	switch a.Order {
	case "", "desc":
	case "asc":
		q.Asc = true
	default:
		return q, fmt.Errorf("order must be asc or desc")
	}
	var err error
	if q.Since, err = parseTimeArg("since", a.Since); err != nil {
		return q, err
	}
	q.Until, err = parseTimeArg("until", a.Until)
	return q, err
}

type artifactsArgs struct {
	Kind    string   `json:"kind"`
	Kinds   []string `json:"kinds"`
	Path    string   `json:"path"`
	AgentID string   `json:"agent_id"`
	SiteID  string   `json:"site_id"`
	TurnID  string   `json:"turn_id"`
	Since   string   `json:"since"`
	Until   string   `json:"until"`
	Limit   int      `json:"limit"`
}

func (a artifactsArgs) query() (trajectory.ArtifactQuery, error) {
	q := trajectory.ArtifactQuery{Path: strings.TrimSpace(a.Path), AgentID: a.AgentID, SiteID: a.SiteID, TurnID: a.TurnID, Limit: a.Limit}
	for _, k := range append([]string{a.Kind}, a.Kinds...) {
		for _, item := range strings.Split(k, ",") {
			if item = strings.TrimSpace(item); item != "" {
				q.Kinds = append(q.Kinds, item)
			}
		}
	}
	if len(q.Path) > trajectory.MaxClauseString || trajectory.HasControl(q.Path) {
		return q, fmt.Errorf("path must be at most %d bytes of text", trajectory.MaxClauseString)
	}
	var err error
	if q.Since, err = parseTimeArg("since", a.Since); err != nil {
		return q, err
	}
	q.Until, err = parseTimeArg("until", a.Until)
	return q, err
}

func queryGet(r *http.Request, k string) string { return strings.TrimSpace(r.URL.Query().Get(k)) }

func queryInt64(r *http.Request, k string) (int64, error) {
	v := queryGet(r, k)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", k)
	}
	return n, nil
}

// turns serves GET /api/v1/turns?agent_id=&site_id=&run_id=&outcome=&since=&until=&after_seq=&before_seq=&untranscribed=&limit=&order=.
func (s *Server) turns(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	a := turnsArgs{AgentID: queryGet(r, "agent_id"), SiteID: queryGet(r, "site_id"), RunID: queryGet(r, "run_id"), Outcome: queryGet(r, "outcome"),
		Since: queryGet(r, "since"), Until: queryGet(r, "until"), Order: queryGet(r, "order"), Untranscribed: queryGet(r, "untranscribed") == "true"}
	var errs []error
	var lim int64
	var err error
	a.AfterSeq, err = queryInt64(r, "after_seq")
	errs = append(errs, err)
	a.BeforeSeq, err = queryInt64(r, "before_seq")
	errs = append(errs, err)
	lim, err = queryInt64(r, "limit")
	errs = append(errs, err)
	a.Limit = int(lim)
	q, err := a.query()
	if err = errors.Join(append(errs, err)...); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": err.Error()})
		return
	}
	turns, err := s.Events.ListTurns(r.Context(), q)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.turns.v1", "turns": turns})
}

// turnByID serves GET /api/v1/turns/{id}.
func (s *Server) turnByID(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/turns/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	d, err := s.Events.GetTurn(r.Context(), id)
	if errors.Is(err, trajectory.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.turn.v1", "turn": d})
}

// artifacts serves GET /api/v1/artifacts?kind=&path=&agent_id=&site_id=&turn_id=&since=&until=&limit=.
func (s *Server) artifacts(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	lim, err := queryInt64(r, "limit")
	a := artifactsArgs{Kinds: r.URL.Query()["kind"], Path: queryGet(r, "path"), AgentID: queryGet(r, "agent_id"), SiteID: queryGet(r, "site_id"), TurnID: queryGet(r, "turn_id"),
		Since: queryGet(r, "since"), Until: queryGet(r, "until"), Limit: int(lim)}
	q, qerr := a.query()
	var out []trajectory.Artifact
	if err = errors.Join(err, qerr); err == nil {
		out, err = s.Events.ListArtifacts(r.Context(), q)
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.artifacts.v1", "artifacts": out})
}

func (s *Server) mcpTrajectoryTools() []mcpTool {
	need := func() error {
		if s.Events == nil {
			return fmt.Errorf("the event log is disabled on this head")
		}
		return nil
	}
	return []mcpTool{
		{
			name: "agent_timeline", title: "Agent timeline",
			description: "Turns (one user prompt and the agent's work on it) of one agent, or of all agents, newest first: title (first prompt line), prompt, outcome (done, aborted, interrupted, running), start/end time and seq range, number of steps, effects and artifacts (non-exec effects), contracts, check summary (pass/fail/unknown) and whether the stenographer has transcribed it. Filter by time (since/until on the start) or seq (after_seq/before_seq on seq_start). Use get_turn for one turn's details.",
			schema: objSchema(nil, map[string]any{
				"agent_id":      strProp("only this agent"),
				"site_id":       strProp("only this site"),
				"outcome":       map[string]any{"type": "string", "enum": []string{trajectory.OutcomeDone, trajectory.OutcomeAborted, trajectory.OutcomeInterrupted, trajectory.OutcomeRunning}},
				"since":         strProp("RFC 3339; turns started at or after"),
				"until":         strProp("RFC 3339; turns started before"),
				"after_seq":     map[string]any{"type": "integer", "description": "turns whose seq_start is greater"},
				"before_seq":    map[string]any{"type": "integer", "description": "turns whose seq_start is less"},
				"untranscribed": map[string]any{"type": "boolean", "description": "only turns the stenographer has not transcribed yet"},
				"limit":         intProp("max turns (default 50)", 1, 500),
				"order":         map[string]any{"type": "string", "enum": []string{"desc", "asc"}, "description": "by start time; default desc"},
			}),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				if err := need(); err != nil {
					return nil, err
				}
				var a turnsArgs
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				q, err := a.query()
				if err != nil {
					return nil, err
				}
				turns, err := s.Events.ListTurns(ctx, q)
				if err != nil {
					return nil, err
				}
				return map[string]any{"turns": turns}, nil
			},
		},
		{
			name: "get_turn", title: "Get turn",
			description: "One turn in full: prompt, observed preconditions (cwd, branch, permission mode), outcome and the agent's own final message, each step (tool, target, clipped input, ok/exit code/duration/error) with its effects (files written, commands, commits, pushes, fetches), and the design-by-contract record of the turn and of each step grouped as inputs, outputs, preconditions, postconditions, invariants and errors. Each contract item has text, an optional clause, status (inferred, accepted, edited, rejected), author and its check: result pass/fail/unknown with reason and the evidence event (seq), n/a for descriptive items without a clause, or pending_review for inferred invariants. standing lists agent/site/global contracts checked on this turn. prev_turn_id/next_turn_id navigate the run.",
			schema:      objSchema([]string{"turn_id"}, map[string]any{"turn_id": strProp("turn id (<run>:t<n>) from agent_timeline")}),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				if err := need(); err != nil {
					return nil, err
				}
				var a struct {
					TurnID string `json:"turn_id"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				d, err := s.Events.GetTurn(ctx, a.TurnID)
				if errors.Is(err, trajectory.ErrNotFound) {
					return nil, fmt.Errorf("no turn %q", a.TurnID)
				}
				if err != nil {
					return nil, err
				}
				return map[string]any{"turn": d}, nil
			},
		},
		{
			name: "list_artifacts", title: "List artifacts",
			description: "Effects agents produced, newest first, with the agent, site, turn (title) and step that produced each: file_write, file_edit, exec (command + exit code), git_commit (sha), git_push, fetch. Answers questions like 'who last touched serve.sh' (path=serve.sh, limit=1). path is a path or glob: without a slash it matches the file name, relative paths and $cwd resolve against each turn's cwd, ** crosses directories, a trailing / means anything below; a path filter looks at file writes/edits unless kind is given.",
			schema: objSchema(nil, map[string]any{
				"kind":     map[string]any{"type": "string", "enum": []string{trajectory.EffectFileWrite, trajectory.EffectFileEdit, trajectory.EffectExec, trajectory.EffectGitCommit, trajectory.EffectGitPush, trajectory.EffectFetch}},
				"kinds":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "several effect kinds"},
				"path":     strProp("file path or glob, e.g. serve.sh, scripts/*.sh, /etc/**"),
				"agent_id": strProp("only this agent"),
				"site_id":  strProp("only this site"),
				"turn_id":  strProp("only this turn"),
				"since":    strProp("RFC 3339; effects at or after"),
				"until":    strProp("RFC 3339; effects before"),
				"limit":    intProp("max results (default 50)", 1, 1000),
			}),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				if err := need(); err != nil {
					return nil, err
				}
				var a artifactsArgs
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				q, err := a.query()
				if err != nil {
					return nil, err
				}
				out, err := s.Events.ListArtifacts(ctx, q)
				if err != nil {
					return nil, err
				}
				return map[string]any{"artifacts": out}, nil
			},
		},
	}
}
