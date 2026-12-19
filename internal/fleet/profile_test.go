package fleet

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

type localRunner struct{}

func (localRunner) Run(ctx context.Context, _ Site, command string) ([]byte, error) {
	return exec.CommandContext(ctx, "sh", "-c", command).Output()
}

// The sampler script runs for real against this machine.
func TestProfileLocal(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil || runtime.GOOS != "linux" {
		t.Skip("needs linux and python3")
	}
	panes := []Pane{{Socket: "/s", SessionName: "a", PaneID: "%0", PanePID: os.Getpid(), Agent: "claude"}}
	s, err := Profile(context.Background(), localRunner{}, Site{ID: "n"}, panes)
	if err != nil {
		t.Fatal(err)
	}
	if s.Host.MemTotal <= 0 || s.Host.NCPU <= 0 || s.Host.Uptime <= 0 || s.Host.CPUTotal <= 0 {
		t.Fatalf("host = %+v", s.Host)
	}
	if len(s.Agents) != 1 || s.Agents[0].Procs < 1 || s.Agents[0].RSS <= 0 || s.Agents[0].PaneID != "%0" {
		t.Fatalf("agents = %+v", s.Agents)
	}
}

func TestAddRates(t *testing.T) {
	prev := Sample{Host: HostSample{BootTime: 1, Uptime: 100, HZ: 100, CPUTotal: 1000, CPUBusy: 100, NetRx: 1000, NetTx: 500}, Agents: []AgentSample{{AgentID: "a", CPUTicks: 100, WriteBytes: 0}}}
	next := Sample{Host: HostSample{BootTime: 1, Uptime: 110, HZ: 100, CPUTotal: 2000, CPUBusy: 600, NetRx: 2000, NetTx: 100}, Agents: []AgentSample{{AgentID: "a", CPUTicks: 600, WriteBytes: 100}}}
	addRates(&prev, &next)
	if *next.Host.CPUPct != 50 || *next.Host.NetRxBps != 100 || next.Host.NetTxBps != nil {
		t.Fatalf("host = %+v", next.Host)
	}
	if *next.Agents[0].CPUPct != 50 || *next.Agents[0].WriteBps != 10 {
		t.Fatalf("agent = %+v", next.Agents[0])
	}
	rebooted := Sample{Host: HostSample{BootTime: 2, Uptime: 200, CPUTotal: 9000, NetRx: 9000}}
	addRates(&next, &rebooted)
	if rebooted.Host.CPUPct != nil || rebooted.Host.NetRxBps != nil {
		t.Fatal("rates across a reboot")
	}
}

func TestProfileIfDue(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil || runtime.GOOS != "linux" {
		t.Skip("needs linux and python3")
	}
	var got []Sample
	m, err := NewManager(Config{Sites: []Site{{ID: "n", Name: "n", Host: "h", User: "u", Port: 22}}}, ManagerOptions{Runner: localRunner{}, RuntimeDir: t.TempDir(), ProfileInterval: time.Hour, OnSample: func(s Sample) { got = append(got, s) }})
	if err != nil {
		t.Fatal(err)
	}
	m.profileIfDue(context.Background(), "n") // not healthy yet
	m.States["n"].Status = "healthy"
	m.profileIfDue(context.Background(), "n")
	m.profileIfDue(context.Background(), "n") // not due
	if len(got) != 1 || got[0].Error != "" {
		t.Fatalf("samples = %+v", got)
	}
}
