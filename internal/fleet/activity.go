package fleet

import (
	"context"
	"fmt"
	"loom/internal/event"
	"strconv"
	"strings"
	"time"
)

// Agent activity: an agent pane is "working" while the agent holds control
// and "idle" once it has returned control to the user.
//
// Claude Code and Codex print "esc to interrupt" in their footer only while a
// turn is running, Grok "Ctrl+c:cancel" and Antigravity (agy) "esc to cancel",
// so the bottom of the visible screen is checked for it. agy also shows its
// marker while it waits at a permission prompt, which counts as idle.
// Agents without a known marker fall back to "screen changed since the last
// poll", since their spinners and timers redraw while they work.

const (
	ActivityWorking = "working"
	ActivityIdle    = "idle"

	activityInterval = 2 * time.Second
	activityTimeout  = 8 * time.Second
	// Only the last few non-empty lines are checked so transcript text that
	// merely mentions the marker does not count.
	activityMarkerLines = 8
	activityMarker      = "esc to interrupt"
)

type PaneActivity struct {
	State string    `json:"state"`
	Since time.Time `json:"since"`
	hash  string
}

func ActivityKey(socket, paneID string) string { return socket + "\x00" + paneID }

// activityMarkers returns the text that means the agent is working and, for
// agents that need it, text that overrides it because the agent is waiting for
// the user. An empty busy marker means the agent has none.
func activityMarkers(agent string) (busy, waiting string) {
	switch agent {
	case "claude", "codex":
		return activityMarker, ""
	case "grok":
		return "ctrl+c:cancel", ""
	case "agy":
		return "esc to cancel", "tab amend"
	}
	return "", ""
}

func agentHasActivityMarker(agent string) bool {
	busy, _ := activityMarkers(agent)
	return busy != ""
}

// activityScript prints "ACT|<index>|<marker 0/1>|<checksum>" per target pane.
func activityScript(targets []Pane) string {
	var b strings.Builder
	for i, p := range targets {
		busy, waiting := activityMarkers(p.Agent)
		if busy == "" {
			busy = activityMarker
		}
		check := fmt.Sprintf("printf '%%s' \"$t\" | grep -qiF %s && m=1; ", ShellQuote(busy))
		if waiting != "" {
			check += fmt.Sprintf("printf '%%s' \"$t\" | grep -qiF %s && m=0; ", ShellQuote(waiting))
		}
		fmt.Fprintf(&b, "c=$(tmux -S %s capture-pane -p -t %s 2>/dev/null) && { m=0; t=$(printf '%%s\\n' \"$c\" | grep -v '^[[:space:]]*$' | tail -n %d); %sprintf 'ACT|%d|%%s|%%s\\n' \"$m\" \"$(printf '%%s' \"$c\" | cksum | cut -d' ' -f1)\"; }\n",
			ShellQuote(p.Socket), ShellQuote(p.PaneID), activityMarkerLines, check, i)
	}
	b.WriteString("true\n")
	return b.String()
}

type activitySample struct {
	marker bool
	hash   string
}

func parseActivity(output string, n int) map[int]activitySample {
	samples := map[int]activitySample{}
	for _, line := range strings.Split(output, "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 4 || f[0] != "ACT" {
			continue
		}
		i, err := strconv.Atoi(f[1])
		if err != nil || i < 0 || i >= n {
			continue
		}
		samples[i] = activitySample{marker: f[2] == "1", hash: f[3]}
	}
	return samples
}

// nextActivity derives the new state of one pane from its previous state and
// a fresh sample.
func nextActivity(prev PaneActivity, hadPrev bool, agent string, s activitySample, now time.Time) PaneActivity {
	working := s.marker
	if !agentHasActivityMarker(agent) {
		working = working || (hadPrev && prev.hash != "" && prev.hash != s.hash)
	}
	state := ActivityIdle
	if working {
		state = ActivityWorking
	}
	next := PaneActivity{State: state, Since: prev.Since, hash: s.hash}
	if !hadPrev || prev.State != state {
		next.Since = now
	}
	return next
}

func (m *Manager) PollActivityAll(ctx context.Context) {
	for _, site := range m.cfg.Sites {
		siteID := site.ID
		m.mu.Lock()
		busy := m.activityBusy[siteID]
		m.activityBusy[siteID] = true
		m.mu.Unlock()
		if busy {
			continue
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer func() {
				m.mu.Lock()
				m.activityBusy[siteID] = false
				m.mu.Unlock()
			}()
			_ = m.PollActivity(ctx, siteID)
		}()
	}
}

// PollActivity samples every agent pane of one site in a single SSH command.
func (m *Manager) PollActivity(ctx context.Context, siteID string) error {
	m.mu.RLock()
	state, ok := m.States[siteID]
	if !ok {
		m.mu.RUnlock()
		return fmt.Errorf("unknown site %q", siteID)
	}
	site := state.Site
	var targets []Pane
	if state.Status == "healthy" {
		for _, p := range state.Discovery.Panes {
			if p.Agent != "" {
				targets = append(targets, p)
			}
		}
	}
	m.mu.RUnlock()
	samples := map[int]activitySample{}
	if len(targets) > 0 {
		ctx, cancel := context.WithTimeout(ctx, activityTimeout)
		defer cancel()
		out, err := m.Runner.Run(ctx, site, activityScript(targets))
		if err != nil {
			return err
		}
		samples = parseActivity(string(out), len(targets))
	}
	now := time.Now().UTC()
	var events []event.Event
	defer func() { m.emit(events) }() // runs after the unlock below
	m.mu.Lock()
	defer m.mu.Unlock()
	next := make(map[string]PaneActivity, len(samples))
	for i, p := range targets {
		s, ok := samples[i]
		if !ok {
			continue // pane vanished between discovery and sampling
		}
		key := ActivityKey(p.Socket, p.PaneID)
		prev, had := state.Activity[key]
		next[key] = nextActivity(prev, had, p.Agent, s, now)
		if had && prev.State != next[key].State {
			events = append(events, event.Event{SiteID: siteID, AgentID: SessionNodeID(siteID, p.Socket, p.SessionName), PaneID: p.PaneID, Kind: event.EventActivity, Source: "activity", Text: next[key].State, Attrs: map[string]any{"from": prev.State, "agent": p.Agent}})
		}
	}
	state.Activity = next
	return nil
}

// MergeActivity aggregates pane states into a session state: any working pane
// makes the session working.
func MergeActivity(current, pane string) string {
	if current == ActivityWorking || pane == ActivityWorking {
		return ActivityWorking
	}
	if current == ActivityIdle || pane == ActivityIdle {
		return ActivityIdle
	}
	return ""
}
