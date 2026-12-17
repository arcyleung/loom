package loom

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AgentPane is one live agent pane with everything needed to describe it or
// act on it, addressed by the same agent_id as its Notes graph node.
type AgentPane struct {
	AgentID  string       `json:"agent_id"`
	SiteID   string       `json:"site_id"`
	SiteName string       `json:"site_name"`
	Host     string       `json:"host"`
	Session  string       `json:"session"`
	PaneID   string       `json:"pane_id"`
	Agent    string       `json:"agent"`
	CWD      string       `json:"cwd,omitempty"`
	Title    string       `json:"title,omitempty"`
	Tag      string       `json:"tag,omitempty"`
	Activity *PaneStatus  `json:"activity,omitempty"`
	site     Site         `json:"-"`
	pane     Pane         `json:"-"`
	state    PaneActivity `json:"-"`
}

// PaneStatus is the activity of a pane in a form meant for people and LLMs.
type PaneStatus struct {
	State string    `json:"state"`
	Since time.Time `json:"since"`
	For   string    `json:"for"`
}

func siteHost(site Site) string {
	h := site.Address()
	if site.Port != 0 && site.Port != 22 {
		h += ":" + strconv.Itoa(site.Port)
	}
	return h
}

// Agents lists live agent panes, optionally for one site, sorted by site and
// session.
func (m *Manager) Agents(siteID string) []AgentPane {
	var out []AgentPane
	now := time.Now()
	for _, st := range m.Snapshot() {
		if siteID != "" && st.Site.ID != siteID {
			continue
		}
		if st.Status != "healthy" {
			continue
		}
		for _, p := range st.Discovery.Panes {
			if p.Agent == "" {
				continue
			}
			a := AgentPane{AgentID: sessionNodeID(st.Site.ID, p.Socket, p.SessionName), SiteID: st.Site.ID, SiteName: st.Site.Name, Host: siteHost(st.Site), Session: p.SessionName, PaneID: p.PaneID, Agent: p.Agent, CWD: p.CWD, Title: p.Title, Tag: p.Tag, site: st.Site, pane: p}
			if act, ok := st.Activity[activityKey(p.Socket, p.PaneID)]; ok {
				a.state = act
				a.Activity = &PaneStatus{State: act.State, Since: act.Since, For: now.Sub(act.Since).Round(time.Second).String()}
			}
			out = append(out, a)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SiteID != out[j].SiteID {
			return out[i].SiteID < out[j].SiteID
		}
		return out[i].Session < out[j].Session
	})
	return out
}

// ResolveAgent finds the agent pane for agentID, using paneID when the session
// has several agent panes. The error lists valid ids so an LLM can recover.
func (m *Manager) ResolveAgent(agentID, paneID string) (AgentPane, error) {
	agents := m.Agents("")
	var match []AgentPane
	for _, a := range agents {
		if a.AgentID == agentID && (paneID == "" || a.PaneID == paneID) {
			match = append(match, a)
		}
	}
	if len(match) == 0 {
		var ids []string
		for _, a := range agents {
			ids = append(ids, a.AgentID+" ("+a.SiteID+" "+a.Session+" "+a.PaneID+" "+a.Agent+")")
		}
		return AgentPane{}, fmt.Errorf("no live agent %q%s; live agents: %s", agentID, map[bool]string{true: " pane " + paneID, false: ""}[paneID != ""], strings.Join(ids, ", "))
	}
	return match[0], nil
}

// CapturePanes returns the last `lines` lines (visible screen plus scrollback)
// of each pane, grouped into one SSH command per site. Panes that could not be
// captured are missing from the result.
func (m *Manager) CapturePanes(ctx context.Context, agents []AgentPane, lines int) map[string]string {
	if lines <= 0 {
		lines = 60
	}
	bySite := map[string][]AgentPane{}
	for _, a := range agents {
		bySite[a.SiteID] = append(bySite[a.SiteID], a)
	}
	out := map[string]string{}
	type result struct{ texts map[string]string }
	ch := make(chan result, len(bySite))
	for _, group := range bySite {
		group := group
		go func() {
			ch <- result{captureSite(ctx, m.runner, group, lines)}
		}()
	}
	for range bySite {
		for k, v := range (<-ch).texts {
			out[k] = v
		}
	}
	return out
}

func captureKey(a AgentPane) string { return a.SiteID + "\x00" + a.pane.Socket + "\x00" + a.PaneID }

func captureSite(ctx context.Context, runner CommandRunner, group []AgentPane, lines int) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	marker := "LOOMCAP" + hex.EncodeToString(nonce)
	var b strings.Builder
	for i, a := range group {
		fmt.Fprintf(&b, "printf '%s|%d\\n'; tmux -S %s capture-pane -p -J -S -%d -t %s 2>/dev/null; ", marker, i, shellQuote(a.pane.Socket), lines, shellQuote(a.PaneID))
	}
	b.WriteString("true")
	raw, err := runner.Run(ctx, group[0].site, b.String())
	if err != nil {
		return nil
	}
	texts := map[string]string{}
	cur := -1
	var buf []string
	flush := func() {
		if cur >= 0 && cur < len(group) {
			texts[captureKey(group[cur])] = tailLines(strings.Join(buf, "\n"), lines)
		}
		buf = nil
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, marker+"|"); ok {
			flush()
			cur, _ = strconv.Atoi(rest)
			continue
		}
		buf = append(buf, line)
	}
	flush()
	return texts
}

// tailLines trims trailing blank lines (tmux pads the visible screen) and
// keeps the last n lines.
func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n \t"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

var wideSpace = regexp.MustCompile(` {4,}`)

// compactScreen drops blank lines and pure rule lines (TUI borders) and
// collapses wide padding, so a screen excerpt shows content rather than chrome.
func compactScreen(s string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.Trim(t, "─━═│┃╭╮╰╯┌┐└┘├┤┬┴┼-_=~ ") == "" {
			continue
		}
		out = append(out, wideSpace.ReplaceAllString(strings.TrimRight(line, " "), "   "))
	}
	return strings.Join(out, "\n")
}
