package server

import (
	"context"
	"encoding/json"
	"loom/internal/event"
	"loom/internal/notes"
	"loom/internal/trajectory"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var eventKindPattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,31}$`)

// RecordEvents appends events to the log and wakes Notes viewers so an open
// side pane refreshes. Errors are logged; event recording never blocks callers
// for long or fails the action that produced the event.
func (s *Server) RecordEvents(events []event.Event) []event.Event {
	if s.Events == nil || len(events) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := s.Events.Append(ctx, events...)
	if err != nil {
		s.Log.Warn("events: append failed", "error", err, "count", len(events))
		return nil
	}
	s.Notes.Notify()
	return out
}

// NotifyNotes wakes Notes viewers after events were written elsewhere (e.g.
// by the transcript ingestor).
func (s *Server) NotifyNotes() {
	if s.Notes != nil {
		s.Notes.Notify()
	}
}

func parseEventQuery(v map[string][]string) (trajectory.EventQuery, error) {
	get := func(k string) string {
		if len(v[k]) > 0 {
			return strings.TrimSpace(v[k][0])
		}
		return ""
	}
	q := trajectory.EventQuery{SiteID: get("site_id"), Repo: get("repo"), Text: get("q"), Desc: get("order") == "desc"}
	for _, k := range []string{"agent_id", "kind"} {
		for _, raw := range v[k] {
			for _, item := range strings.Split(raw, ",") {
				if item = strings.TrimSpace(item); item != "" {
					if k == "agent_id" {
						q.AgentIDs = append(q.AgentIDs, item)
					} else {
						q.Kinds = append(q.Kinds, item)
					}
				}
			}
		}
	}
	for _, raw := range v["exclude_kind"] {
		for _, item := range strings.Split(raw, ",") {
			if item = strings.TrimSpace(item); item != "" && len(q.ExcludeKinds) < 16 {
				q.ExcludeKinds = append(q.ExcludeKinds, item)
			}
		}
	}
	var err error
	num := func(k string, dst *int64) {
		if s := get(k); s != "" && err == nil {
			*dst, err = strconv.ParseInt(s, 10, 64)
		}
	}
	num("after", &q.AfterSeq)
	num("before", &q.BeforeSeq)
	var limit int64
	num("limit", &limit)
	q.Limit = int(limit)
	tm := func(k string, dst *time.Time) {
		if s := get(k); s != "" && err == nil {
			*dst, err = time.Parse(time.RFC3339Nano, s)
		}
	}
	tm("since", &q.Since)
	tm("until", &q.Until)
	return q, err
}

// events serves GET /api/v1/events (query) and POST /api/v1/events (ingest
// external events such as git pushes or CI runs).
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		q, err := parseEventQuery(r.URL.Query())
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": err.Error()})
			return
		}
		events, err := s.Events.Query(r.Context(), q)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
			return
		}
		if events == nil {
			events = []event.Event{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.events.v1", "events": events})
	case http.MethodPost:
		var req struct {
			Events []event.Event `json:"events"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || len(req.Events) == 0 || len(req.Events) > 500 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "events_required", "detail": "send {\"events\":[...]} with 1-500 events"})
			return
		}
		for i := range req.Events {
			e := &req.Events[i]
			if !eventKindPattern.MatchString(e.Kind) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_kind", "index": i})
				return
			}
			// Ingested events keep their own ts (remote clock) and actor, but
			// the head always stamps the source, seq and observed_ts.
			e.Source, e.Seq = "ingest", 0
		}
		out := s.RecordEvents(req.Events)
		if out == nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "append_failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.events.v1", "events": out})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// notesNodeText is the searchable text of a graph node: topic, note, tags and
// the live metadata (cwd, title) of its panes.
func notesNodeText(n map[string]any) string {
	parts := []string{}
	for _, k := range []string{"topic", "note"} {
		if v, _ := n[k].(string); v != "" {
			parts = append(parts, v)
		}
	}
	if tags, _ := n["tags"].([]any); tags != nil {
		for _, t := range tags {
			switch t := t.(type) {
			case string:
				parts = append(parts, t)
			case map[string]any:
				if v, _ := t["text"].(string); v != "" {
					parts = append(parts, v)
				}
			}
		}
	}
	if meta, _ := n["metadata"].(map[string]any); meta != nil {
		if panes, _ := meta["panes"].([]any); panes != nil {
			for _, p := range panes {
				if pm, _ := p.(map[string]any); pm != nil {
					for _, k := range []string{"cwd", "title", "agent"} {
						if v, _ := pm[k].(string); v != "" {
							parts = append(parts, v)
						}
					}
				}
			}
		}
	}
	return strings.ToLower(strings.Join(parts, "\n"))
}

type notesSearchResult struct {
	Nodes   []string      `json:"nodes"`
	LogHits []event.Event `json:"log_hits"`
}

// searchNotes matches q against graph nodes (substring) and the event log
// (full text). Log hits come newest first.
func (s *Server) searchNotes(ctx context.Context, q string, logLimit int) (notesSearchResult, error) {
	res := notesSearchResult{Nodes: []string{}, LogHits: []event.Event{}}
	needle := strings.ToLower(strings.TrimSpace(q))
	if needle == "" {
		return res, nil
	}
	root, _ := s.Notes.Get().Data["nodeData"].(map[string]any)
	var walk func(n map[string]any, depth int)
	walk = func(n map[string]any, depth int) {
		if n == nil || depth > 64 {
			return
		}
		if strings.Contains(notesNodeText(n), needle) {
			if id, _ := n["id"].(string); id != "" {
				res.Nodes = append(res.Nodes, id)
			}
		}
		for _, c := range notes.Children(n) {
			child, _ := c.(map[string]any)
			walk(child, depth+1)
		}
	}
	walk(root, 0)
	if s.Events != nil {
		hits, err := s.Events.Query(ctx, trajectory.EventQuery{Text: q, Desc: true, Limit: logLimit})
		if err != nil {
			return res, err
		}
		if hits != nil {
			res.LogHits = hits
		}
	}
	return res, nil
}

func (s *Server) notesSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	res, err := s.searchNotes(r.Context(), r.URL.Query().Get("q"), 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "search_failed"})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// eventStats serves GET /api/v1/events/stats?agent_id=|site_id= with per-kind
// counts in total and over the last 24 hours.
func (s *Server) eventStats(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	agentID, siteID := r.URL.Query().Get("agent_id"), r.URL.Query().Get("site_id")
	if agentID == "" && siteID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent_id_or_site_id_required"})
		return
	}
	st, err := s.Events.Stats(r.Context(), agentID, siteID, time.Now().Add(-24*time.Hour))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
		return
	}
	writeJSON(w, http.StatusOK, st)
}
