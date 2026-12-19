package server

import (
	"context"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/trajectory"
	"testing"
	"time"
)

func TestRecordSample(t *testing.T) {
	manager, err := fleet.NewManager(fleet.Config{Sites: []fleet.Site{{ID: "n", Name: "n", Host: "h", User: "u", Port: 22}}}, fleet.ManagerOptions{RuntimeDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(manager, nil)
	if err != nil {
		t.Fatal(err)
	}
	log, err := trajectory.OpenEventLog("")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	s.Events, s.SampleRetention = log, time.Hour
	ctx := context.Background()
	sample := func(ts time.Time) fleet.Sample {
		return fleet.Sample{SiteID: "n", TS: ts, Host: fleet.HostSample{MemTotal: 100, MemAvailable: 25}, Agents: []fleet.AgentSample{{AgentID: "agent-1", Procs: 3}}}
	}
	now := time.Now().UTC()
	s.RecordSample(sample(now.Add(-2 * time.Hour)))
	s.RecordSample(sample(now))
	// The older sample and its events fell out of retention.
	for _, agent := range []string{"", "agent-1"} {
		rows, err := log.Samples(ctx, trajectory.SampleQuery{SiteID: "n", AgentID: agent})
		if err != nil || len(rows) != 1 {
			t.Fatalf("samples(%q) = %d, %v", agent, len(rows), err)
		}
	}
	all, err := log.Query(ctx, trajectory.EventQuery{SiteID: "n"})
	if err != nil || len(all) != 2 || all[0].Kind != event.EventHealth || all[1].AgentID != "agent-1" {
		t.Fatalf("events = %+v, %v", all, err)
	}
	hidden, err := log.Query(ctx, trajectory.EventQuery{ExcludeKinds: []string{event.EventHealth, event.EventAgentHealth}})
	if err != nil || len(hidden) != 0 {
		t.Fatalf("excluded = %+v, %v", hidden, err)
	}
	if h := s.latestHealth("n"); h == nil || h.Summary == "" {
		t.Fatalf("health = %+v", h)
	}
	s.RecordSample(fleet.Sample{SiteID: "n", TS: now, Error: "python3: not found"})
	if h := s.latestHealth("n"); h.Error == "" {
		t.Fatalf("health = %+v", h)
	}
}
