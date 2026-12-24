package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"loom/internal/trajectory"
)

// episodes serves the Story view.
//
//	GET  /api/v1/episodes?since=&until=&agent_id=&gap=
//	POST /api/v1/episodes/seen {"at"?: RFC 3339}  (default now)
func (s *Server) episodes(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	q := trajectory.EpisodeQuery{AgentID: queryGet(r, "agent_id"), Since: time.Now().Add(-24 * time.Hour)}
	for _, p := range []struct {
		key string
		dst *time.Time
	}{{"since", &q.Since}, {"until", &q.Until}} {
		if v := queryGet(r, p.key); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": p.key + " must be an RFC 3339 time"})
				return
			}
			*p.dst = t
		}
	}
	if v := queryGet(r, "gap"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute || d > 24*time.Hour {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": "gap must be a duration between 1m and 24h"})
			return
		}
		q.Gap = d
	}
	page, err := s.Events.ListEpisodes(r.Context(), q)
	if err == nil {
		err = s.Events.AttachNarrations(r.Context(), page.Episodes)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
		return
	}
	out := map[string]any{"schema": "loom.episodes.v1", "episodes": page.Episodes, "last_seen": page.LastSeen, "capped": page.Capped}
	if s.Narrator != nil {
		out["narrator"] = s.Narrator.Status(r.Context())
	} else {
		out["narrator"] = trajectory.NarratorStatus{Reason: "the narrator is not available on this head"}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) episodesSeen(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		At *time.Time `json:"at"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
		return
	}
	at := time.Now()
	if req.At != nil && req.At.Before(at) {
		at = *req.At
	}
	if err := s.Events.SetStoryLastSeen(r.Context(), at); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "update_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "last_seen": at.UTC()})
}

// episodesNarrate serves POST /api/v1/episodes/narrate {"id", "force"?}.
func (s *Server) episodesNarrate(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil || s.Narrator == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "narrator_unavailable"})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID    string `json:"id"`
		Force bool   `json:"force"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request", "detail": `{"id": "ep:…", "force"?: bool}`})
		return
	}
	nar, err := s.Narrator.Narrate(r.Context(), req.ID, req.Force)
	switch {
	case errors.Is(err, trajectory.ErrEpisodeNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
	case errors.Is(err, trajectory.ErrNarratorDisabled):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "narrator_disabled", "detail": err.Error()})
	case errors.Is(err, trajectory.ErrNarratorBudget):
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "budget_exhausted", "detail": err.Error()})
	case errors.Is(err, trajectory.ErrNarratorBusy):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "busy", "detail": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "narration_failed", "detail": redactErr(err)})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.narration.v1", "narration": nar})
	}
}

// digest serves GET /api/v1/digest?since= (default: when you last caught up).
func (s *Server) digest(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	since, err := s.digestSince(r, queryGet(r, "since"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": err.Error()})
		return
	}
	text, n, err := s.Events.Digest(r.Context(), since)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.digest.v1", "since": since.UTC(), "episodes": n, "text": text})
}

func (s *Server) digestSince(r *http.Request, v string) (time.Time, error) {
	if v == "" {
		return s.Events.StoryLastSeen(r.Context())
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, errors.New("since must be an RFC 3339 time")
	}
	return t, nil
}

// redactErr is an error message safe to return (the backend already
// redacts keys and hosts).
func redactErr(err error) string {
	msg := err.Error()
	if len(msg) > 600 {
		msg = msg[:600]
	}
	return msg
}

// mcpStoryTools exposes the digest and episodes to agents (read-only).
func (s *Server) mcpStoryTools() []mcpTool {
	return []mcpTool{
		{
			name: "story_digest", title: "Story digest",
			description: "A plain-text digest of agent work since a time (default: when the user last caught up in the Story view), grouped by attention: waiting for the user (the agent ended with a question), failing checks, aborted, interrupted, still running, done. Each episode (a run of related turns by one agent) has a templated headline, the goal, warnings, files other agents also wrote, the first failed check, where it left off, and its turn ids for get_turn. Deterministic: no model writes it.",
			schema:      objSchema(nil, map[string]any{"since": strProp("RFC 3339; default: the user's last catch-up")}),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				if s.Events == nil {
					return nil, errors.New("the event log is disabled on this head")
				}
				var a struct {
					Since string `json:"since"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				var since time.Time
				var err error
				if a.Since == "" {
					since, err = s.Events.StoryLastSeen(ctx)
				} else {
					since, err = time.Parse(time.RFC3339Nano, a.Since)
				}
				if err != nil {
					return nil, fmt.Errorf("since: %v", err)
				}
				text, n, err := s.Events.Digest(ctx, since)
				if err != nil {
					return nil, err
				}
				return map[string]any{"since": since.UTC(), "episodes": n, "text": text}, nil
			},
		},
		{
			name: "list_episodes", title: "List episodes",
			description: "Episodes (runs of related turns by one agent, split on idle gaps, cwd/branch changes, pushes and prompt source) active in a time range, newest first: status (needs_you, failing, aborted, interrupted, running, done), headline, goal, why (warnings), question, moments, first failed check, overlaps with other agents, counts, importance and turn ids. Default range: the last 24 hours.",
			schema: objSchema(nil, map[string]any{
				"since":    strProp("RFC 3339; default 24h ago"),
				"until":    strProp("RFC 3339; default now"),
				"agent_id": strProp("only this agent"),
			}),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				if s.Events == nil {
					return nil, errors.New("the event log is disabled on this head")
				}
				var a struct{ Since, Until, AgentID string }
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				q := trajectory.EpisodeQuery{AgentID: a.AgentID, Since: time.Now().Add(-24 * time.Hour)}
				for _, p := range []struct {
					v   string
					dst *time.Time
				}{{a.Since, &q.Since}, {a.Until, &q.Until}} {
					if p.v != "" {
						t, err := time.Parse(time.RFC3339Nano, p.v)
						if err != nil {
							return nil, fmt.Errorf("since/until must be RFC 3339: %v", err)
						}
						*p.dst = t
					}
				}
				page, err := s.Events.ListEpisodes(ctx, q)
				if err != nil {
					return nil, err
				}
				return map[string]any{"episodes": page.Episodes, "last_seen": page.LastSeen}, nil
			},
		},
	}
}
