package server

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/trajectory"
	"net/http"
	"strings"
	"time"
)

// siteHealth is the latest sample of a site, as shown in the agent tree.
type siteHealth struct {
	TS      time.Time `json:"ts"`
	Summary string    `json:"summary,omitempty"`
	Error   string    `json:"error,omitempty"`
}

func (s *Server) latestHealth(siteID string) *siteHealth {
	s.healthMu.RLock()
	defer s.healthMu.RUnlock()
	h, ok := s.siteHealth[siteID]
	if !ok {
		return nil
	}
	return &h
}

func formatBytes(v float64) string {
	units := []string{"B", "K", "M", "G", "T", "P"}
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v, i = v/1024, i+1
	}
	if i == 0 {
		return fmt.Sprintf("%.0f%s", v, units[i])
	}
	return fmt.Sprintf("%.1f%s", v, units[i])
}

func hostSummary(h fleet.HostSample) string {
	parts := []string{fmt.Sprintf("mem %.0f%% (%s free)", h.MemUsedPct(), formatBytes(float64(h.MemAvailable)))}
	if m, ok := h.Fullest(); ok {
		parts = append(parts, fmt.Sprintf("disk %s %.0f%% (%s free)", m.Path, m.UsedPct(), formatBytes(float64(m.Avail))))
	}
	parts = append(parts, fmt.Sprintf("load %.1f/%d", h.Load1, h.NCPU))
	if h.CPUPct != nil {
		parts = append(parts, fmt.Sprintf("cpu %.0f%%", *h.CPUPct))
	}
	if h.NetRxBps != nil && h.NetTxBps != nil {
		parts = append(parts, fmt.Sprintf("net ↓%s/s ↑%s/s", formatBytes(*h.NetRxBps), formatBytes(*h.NetTxBps)))
	}
	return strings.Join(parts, " · ")
}

func agentSampleSummary(a fleet.AgentSample) string {
	parts := []string{fmt.Sprintf("agent rss %s", formatBytes(float64(a.RSS))), fmt.Sprintf("%d procs", a.Procs)}
	if a.CPUPct != nil {
		parts = append(parts, fmt.Sprintf("cpu %.0f%%", *a.CPUPct))
	}
	if a.WriteBps != nil {
		parts = append(parts, fmt.Sprintf("writes %s/s", formatBytes(*a.WriteBps)))
	}
	return strings.Join(parts, " · ")
}

// RecordSample stores a health check's readings and logs it as one health
// event for the site and one agent_health event per agent.
func (s *Server) RecordSample(sample fleet.Sample) {
	health := siteHealth{TS: sample.TS, Error: sample.Error}
	site := event.Event{TS: sample.TS, SiteID: sample.SiteID, Kind: event.EventHealth, Source: "profile"}
	if sample.Error != "" {
		site.Text = "health check failed: " + sample.Error
	} else {
		health.Summary = hostSummary(sample.Host)
		site.Text = health.Summary
	}
	s.healthMu.Lock()
	if s.siteHealth == nil {
		s.siteHealth = map[string]siteHealth{}
	}
	s.siteHealth[sample.SiteID] = health
	s.healthMu.Unlock()
	if s.Events == nil {
		return
	}
	events := []event.Event{site}
	if sample.Error == "" {
		rows := []trajectory.SampleRow{}
		add := func(agentID string, v any) {
			data, err := json.Marshal(v)
			if err != nil {
				s.Log.Warn("profile: encode failed", "site", sample.SiteID, "error", err)
				return
			}
			rows = append(rows, trajectory.SampleRow{TS: sample.TS, SiteID: sample.SiteID, AgentID: agentID, Data: data})
		}
		add("", sample.Host)
		for _, a := range sample.Agents {
			add(a.AgentID, a)
			events = append(events, event.Event{TS: sample.TS, SiteID: sample.SiteID, AgentID: a.AgentID, PaneID: a.PaneID, Kind: event.EventAgentHealth, Source: "profile", Text: agentSampleSummary(a) + " | node: " + health.Summary})
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Events.AddSamples(ctx, rows, s.SampleRetention); err != nil {
			s.Log.Warn("profile: store failed", "site", sample.SiteID, "error", err)
		}
	}
	s.RecordEvents(events)
}

// samples serves GET /api/v1/samples?site_id=&agent_id=&since=&until=&limit=.
func (s *Server) samples(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	eq, err := parseEventQuery(r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": err.Error()})
		return
	}
	q := trajectory.SampleQuery{SiteID: eq.SiteID, Since: eq.Since, Until: eq.Until, Limit: eq.Limit}
	if len(eq.AgentIDs) > 0 {
		q.AgentID = eq.AgentIDs[0]
	}
	rows, err := s.Events.Samples(r.Context(), q)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.samples.v1", "samples": rows})
}
