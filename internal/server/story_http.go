package server

import (
	"encoding/json"
	"errors"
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
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.episodes.v1", "episodes": page.Episodes, "last_seen": page.LastSeen, "capped": page.Capped})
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
