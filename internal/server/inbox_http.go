package server

import (
	"encoding/json"
	"net/http"
	"time"

	"loom/internal/trajectory"
)

// inbox serves the notification inbox of finished turns.
//
//	GET  /api/v1/inbox?filter=unread|all&q=&agent_id=&before=&limit=
//	POST /api/v1/inbox {"action":"read"|"unread","turn_ids":[...]} or {"action":"read_all"}
func (s *Server) inbox(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := trajectory.InboxQuery{AgentID: queryGet(r, "agent_id"), Search: queryGet(r, "q")}
		switch f := queryGet(r, "filter"); f {
		case "", "all":
		case "unread":
			q.UnreadOnly = true
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": "filter must be unread or all"})
			return
		}
		if v := queryGet(r, "before"); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": "before must be an RFC 3339 time"})
				return
			}
			q.Before = t
		}
		lim, err := queryInt64(r, "limit")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": err.Error()})
			return
		}
		q.Limit = int(lim)
		page, err := s.Events.ListInbox(r.Context(), q)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.inbox.v1", "items": page.Items, "unread": page.Unread, "read_before": page.ReadBefore, "more": page.More, "terms": page.Terms, "matches": page.Matches})
	case http.MethodPost:
		var req struct {
			Action  string   `json:"action"`
			TurnIDs []string `json:"turn_ids"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		var err error
		changed := 0
		switch req.Action {
		case "read", "unread":
			if len(req.TurnIDs) == 0 || len(req.TurnIDs) > 500 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request", "detail": "turn_ids must list 1 to 500 turns"})
				return
			}
			changed, err = s.Events.MarkInbox(r.Context(), req.TurnIDs, req.Action == "read")
		case "read_all":
			err = s.Events.MarkInboxAllRead(r.Context(), time.Now())
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request", "detail": "action must be read, unread or read_all"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "update_failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "changed": changed})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
