package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"loom/internal/event"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type ManagerOptions struct {
	Runner       CommandRunner
	RuntimeDir   string
	ScanInterval time.Duration
	DisableFwd   bool
	// OnEvents receives lifecycle, cwd/title/tag and activity events. It is
	// called without the manager lock held.
	OnEvents func([]event.Event)
	// OnSample receives resource samples, taken at most once per
	// ProfileInterval per site. Either left unset disables sampling.
	OnSample        func(Sample)
	ProfileInterval time.Duration
}

type SiteState struct {
	Site      Site       `json:"site"`
	Status    string     `json:"status"`
	Error     string     `json:"error,omitempty"`
	LastScan  time.Time  `json:"last_scan,omitempty"`
	LastError time.Time  `json:"last_error,omitempty"`
	Discovery Discovery  `json:"-"`
	Forwards  []*Forward `json:"-"`
	// Activity is keyed by activityKey(socket, paneID) for agent panes.
	Activity map[string]PaneActivity `json:"-"`

	profiledAt time.Time
	lastSample *Sample
}

type Forward struct {
	SiteID       string `json:"-"`
	RemoteSocket string `json:"-"`
	LocalSocket  string `json:"-"`
	Status       string `json:"status"`
	Error        string `json:"error,omitempty"`
	cmd          *exec.Cmd
}

type Manager struct {
	mu           sync.RWMutex
	cfg          Config
	Runner       CommandRunner
	runtimeDir   string
	ScanInterval time.Duration
	DisableFwd   bool
	States       map[string]*SiteState
	forwards     map[string]*Forward
	activityBusy map[string]bool
	onEvents     func([]event.Event)
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup

	onSample        func(Sample)
	profileInterval time.Duration
}

func NewManager(cfg Config, opts ManagerOptions) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	runtimeDir := opts.RuntimeDir
	if runtimeDir == "" {
		var err error
		runtimeDir, err = os.MkdirTemp("", "loom-")
		if err != nil {
			return nil, fmt.Errorf("create runtime dir: %w", err)
		}
	}
	if err := os.MkdirAll(runtimeDir, 0700); err != nil {
		return nil, fmt.Errorf("create runtime dir: %w", err)
	}
	runner := opts.Runner
	if runner == nil {
		runner = SSHRunner{ControlDir: runtimeDir}
	}
	interval := opts.ScanInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	m := &Manager{cfg: cfg, Runner: runner, runtimeDir: runtimeDir, ScanInterval: interval, DisableFwd: opts.DisableFwd, States: make(map[string]*SiteState), forwards: make(map[string]*Forward), activityBusy: make(map[string]bool), onEvents: opts.OnEvents, onSample: opts.OnSample, profileInterval: opts.ProfileInterval}
	for _, site := range cfg.Sites {
		m.States[site.ID] = &SiteState{Site: site, Status: "disconnected"}
	}
	return m, nil
}

func (m *Manager) Start(parent context.Context) {
	m.ctx, m.cancel = context.WithCancel(parent)
	m.RefreshAll(m.ctx)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		t := time.NewTicker(m.ScanInterval)
		defer t.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-t.C:
				m.RefreshAll(m.ctx)
			}
		}
	}()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		t := time.NewTicker(activityInterval)
		defer t.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-t.C:
				m.PollActivityAll(m.ctx)
			}
		}
	}()
}

func (m *Manager) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	m.wg.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, f := range m.forwards {
		m.stopForwardLocked(key, f)
	}
	m.forwards = map[string]*Forward{}
	_ = os.RemoveAll(m.runtimeDir)
}

func (m *Manager) RefreshAll(ctx context.Context) {
	for _, site := range m.cfg.Sites {
		site := site
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			if m.RefreshSite(ctx, site.ID) == nil {
				m.profileIfDue(ctx, site.ID)
			}
		}()
	}
}

func (m *Manager) RefreshSite(ctx context.Context, siteID string) error {
	m.mu.Lock()
	state, ok := m.States[siteID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("unknown site %q", siteID)
	}
	// Show "connecting" only before the first result; a rescan keeps the last
	// known status so it does not flap (and log lifecycle events) every scan.
	if state.Status == "disconnected" {
		state.Status = "connecting"
	}
	site := state.Site
	m.mu.Unlock()
	d, err := Discover(ctx, m.Runner, site)
	m.mu.Lock()
	prevStatus, prevPanes, scanned := state.Status, state.Discovery.Panes, !state.LastScan.IsZero()
	if err != nil {
		state.Status = "error"
		state.Error = err.Error()
		state.LastError = time.Now().UTC()
	} else {
		state.Status = "healthy"
		state.Error = ""
		state.LastScan = time.Now().UTC()
		state.Discovery = d
		if !m.DisableFwd {
			m.reconcileForwardsLocked(state)
		}
	}
	var events []event.Event
	if m.onEvents != nil {
		events = DiscoveryEvents(site, prevStatus, state.Status, state.Error, prevPanes, d.Panes, scanned, err == nil)
	}
	m.mu.Unlock()
	m.emit(events)
	return err
}

func (m *Manager) emit(events []event.Event) {
	if len(events) > 0 && m.onEvents != nil {
		m.onEvents(events)
	}
}

// DiscoveryEvents diffs two discoveries of one site. scanned reports whether
// the site had a successful scan before (in this head process); sessions found
// on the first scan are recorded with attrs.at_head_startup.
func DiscoveryEvents(site Site, prevStatus, status, errText string, prev, next []Pane, scanned, ok bool) []event.Event {
	var events []event.Event
	if status != prevStatus && (status == "healthy" || status == "error") {
		e := event.Event{SiteID: site.ID, Kind: event.EventSiteStatus, Source: "discovery", Text: status}
		if errText != "" {
			e.Text += ": " + errText
		}
		events = append(events, e)
	}
	if !ok {
		return events
	}
	type paneKey struct{ socket, id string }
	prevPanes := map[paneKey]Pane{}
	prevSessions := map[string]bool{}
	for _, p := range prev {
		if p.Agent != "" {
			prevPanes[paneKey{p.Socket, p.PaneID}] = p
			prevSessions[SessionNodeID(site.ID, p.Socket, p.SessionName)] = true
		}
	}
	nextSessions := map[string]bool{}
	for _, p := range next {
		if p.Agent == "" {
			continue
		}
		agentID := SessionNodeID(site.ID, p.Socket, p.SessionName)
		base := event.Event{SiteID: site.ID, AgentID: agentID, PaneID: p.PaneID, Source: "discovery"}
		if !nextSessions[agentID] && !prevSessions[agentID] {
			e := base
			e.Kind, e.Text = event.EventSessionStart, p.SessionName+" · "+p.Agent
			e.Attrs = map[string]any{"session": p.SessionName, "agent": p.Agent, "cwd": p.CWD, "title": p.Title}
			if !scanned {
				e.Attrs["at_head_startup"] = true
			}
			events = append(events, e)
		}
		nextSessions[agentID] = true
		old, had := prevPanes[paneKey{p.Socket, p.PaneID}]
		if !had {
			continue
		}
		change := func(kind, from, to string) {
			if from != to {
				e := base
				e.Kind, e.Text, e.Attrs = kind, to, map[string]any{"from": from}
				events = append(events, e)
			}
		}
		change(event.EventCWD, old.CWD, p.CWD)
		change(event.EventTitle, old.Title, p.Title)
		change(event.EventTag, old.Tag, p.Tag)
	}
	ended := map[string]bool{}
	for _, p := range prev {
		if p.Agent == "" {
			continue
		}
		agentID := SessionNodeID(site.ID, p.Socket, p.SessionName)
		if !nextSessions[agentID] && !ended[agentID] {
			ended[agentID] = true
			events = append(events, event.Event{SiteID: site.ID, AgentID: agentID, PaneID: p.PaneID, Kind: event.EventSessionEnd, Source: "discovery", Text: p.SessionName + " · " + p.Agent})
		}
	}
	return events
}

func (m *Manager) Snapshot() []SiteState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]SiteState, 0, len(m.States))
	for _, state := range m.States {
		copyState := *state
		copyState.Discovery.Sockets = append([]string(nil), state.Discovery.Sockets...)
		copyState.Discovery.Panes = append([]Pane(nil), state.Discovery.Panes...)
		copyState.Activity = make(map[string]PaneActivity, len(state.Activity))
		for k, v := range state.Activity {
			copyState.Activity[k] = v
		}
		copyState.Forwards = nil
		for _, f := range state.Forwards {
			copyForward := *f
			copyState.Forwards = append(copyState.Forwards, &copyForward)
		}
		result = append(result, copyState)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Site.ID < result[j].Site.ID })
	return result
}

func SocketID(siteID, socket string) string {
	h := sha256.Sum256([]byte(siteID + "\x00" + socket))
	return hex.EncodeToString(h[:])[:16]
}

func TargetID(siteID, socket, session string) string {
	h := sha256.Sum256([]byte(siteID + "\x00" + socket + "\x00" + session))
	return hex.EncodeToString(h[:])[:20]
}

func (m *Manager) LookupTarget(siteID, socketRef, sessionRef string) (Site, string, string, bool) {
	site, socket, session, _, _, ok := m.LookupTargetPane(siteID, socketRef, sessionRef, "")
	return site, socket, session, ok
}

// LookupTargetPane validates a browser target and returns the remote tmux
// pane target to select when attaching. An empty paneRef selects the first
// recognized agent pane in the session.
func (m *Manager) LookupTargetPane(siteID, socketRef, sessionRef, paneRef string) (Site, string, string, string, string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	state, ok := m.States[siteID]
	if !ok {
		return Site{}, "", "", "", "", false
	}
	for _, socket := range state.Discovery.Sockets {
		if SocketID(siteID, socket) != socketRef {
			continue
		}
		for _, pane := range state.Discovery.Panes {
			if pane.Socket != socket || (pane.SessionID != sessionRef && TargetID(siteID, socket, pane.SessionID) != sessionRef) || pane.Agent == "" {
				continue
			}
			if paneRef != "" && pane.PaneID != paneRef {
				continue
			}
			// tmux accepts stable session names together with its internal window
			// and pane IDs. Using the name avoids relying on a shell-visible
			// session ID such as "$1" in the attach target.
			attachTarget := pane.SessionName + ":" + pane.WindowID + "." + pane.PaneID
			return state.Site, socket, pane.SessionName, attachTarget, pane.PaneID, true
		}
	}
	return Site{}, "", "", "", "", false
}

func (m *Manager) localSocket(siteID, remote string) string {
	return filepath.Join(m.runtimeDir, siteID+"-"+SocketID(siteID, remote)+".sock")
}

func (m *Manager) LocalForward(siteID, remote string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	f, ok := m.forwards[siteID+"\x00"+remote]
	if !ok || f.Status != "healthy" {
		return "", false
	}
	if _, err := os.Stat(f.LocalSocket); err != nil {
		return "", false
	}
	return f.LocalSocket, true
}

func (m *Manager) reconcileForwardsLocked(state *SiteState) {
	wanted := make(map[string]bool, len(state.Discovery.Sockets))
	for _, remote := range state.Discovery.Sockets {
		key := state.Site.ID + "\x00" + remote
		wanted[key] = true
		if existing, ok := m.forwards[key]; ok {
			// A forward whose ssh process exited (network drop, remote
			// reboot) must be restarted; otherwise terminal attach keeps
			// failing with forward_failed until Loom itself restarts.
			if existing.Status != "error" {
				continue
			}
			m.stopForwardLocked(key, existing)
		}
		f := &Forward{SiteID: state.Site.ID, RemoteSocket: remote, LocalSocket: m.localSocket(state.Site.ID, remote), Status: "connecting"}
		m.forwards[key] = f
		m.startForwardLocked(key, f, state.Site)
	}
	for key, f := range m.forwards {
		if !strings.HasPrefix(key, state.Site.ID+"\x00") || wanted[key] {
			continue
		}
		m.stopForwardLocked(key, f)
		delete(m.forwards, key)
	}
	state.Forwards = state.Forwards[:0]
	for key, f := range m.forwards {
		if strings.HasPrefix(key, state.Site.ID+"\x00") {
			state.Forwards = append(state.Forwards, f)
		}
	}
}

func (m *Manager) startForwardLocked(key string, f *Forward, site Site) {
	args := []string{"-N", "-T", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes", "-o", "StreamLocalBindUnlink=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8"}
	if site.Port != 22 {
		args = append(args, "-p", fmt.Sprint(site.Port))
	}
	if site.IdentityFile != "" {
		args = append(args, "-i", site.IdentityFile)
	}
	if site.KnownHostsFile != "" {
		args = append(args, "-o", "UserKnownHostsFile="+site.KnownHostsFile)
	}
	args = append(args, "-L", f.LocalSocket+":"+f.RemoteSocket, site.Address())
	f.cmd = exec.Command("ssh", args...)
	if err := f.cmd.Start(); err != nil {
		f.Status, f.Error = "error", err.Error()
		return
	}
	f.Status = "healthy"
	go func() {
		err := f.cmd.Wait()
		m.mu.Lock()
		defer m.mu.Unlock()
		if current, ok := m.forwards[key]; !ok || current != f {
			return
		}
		f.Status = "error"
		if err != nil {
			f.Error = err.Error()
		}
	}()
}

func (m *Manager) stopForwardLocked(key string, f *Forward) {
	if f.cmd != nil && f.cmd.Process != nil {
		_ = f.cmd.Process.Kill()
	}
	_ = os.Remove(f.LocalSocket)
	delete(m.forwards, key)
}

type SpawnRequest struct {
	AgentID string            `json:"agent_id"`
	Command []string          `json:"command"`
	CWD     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func (m *Manager) Spawn(ctx context.Context, siteID string, req SpawnRequest) error {
	if !idPattern.MatchString(req.AgentID) {
		return fmt.Errorf("invalid agent_id")
	}
	if len(req.Command) == 0 || !allowedAgent(req.Command[0]) {
		return fmt.Errorf("command must start with an allowed agent executable")
	}
	if strings.ContainsAny(req.CWD, "\x00\r\n") {
		return fmt.Errorf("invalid cwd")
	}
	for key, value := range req.Env {
		if !envKeyPattern.MatchString(key) || strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("invalid environment")
		}
	}
	m.mu.RLock()
	state, ok := m.States[siteID]
	if !ok {
		m.mu.RUnlock()
		return fmt.Errorf("unknown site")
	}
	for _, pane := range state.Discovery.Panes {
		if pane.SessionName == req.AgentID {
			m.mu.RUnlock()
			return fmt.Errorf("agent_exists")
		}
	}
	site := state.Site
	m.mu.RUnlock()
	// tmux treats the first argument after -s as the command.  Do not insert
	// a conventional `--` separator here: older tmux releases accept it as a
	// command name and silently leave no usable session behind.
	parts := []string{"tmux", "new-session", "-d", "-s", ShellQuote(req.AgentID)}
	command := make([]string, len(req.Command))
	for i, arg := range req.Command {
		if strings.ContainsAny(arg, "\x00\r\n") || arg == "" {
			return fmt.Errorf("invalid command argument")
		}
		command[i] = ShellQuote(arg)
	}
	remote := strings.Join(parts, " ") + " " + strings.Join(command, " ")
	if req.CWD != "" {
		remote = "cd " + ShellQuote(req.CWD) + " && " + remote
	}
	if len(req.Env) > 0 {
		keys := make([]string, 0, len(req.Env))
		for key := range req.Env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		prefix := make([]string, 0, len(keys))
		for _, key := range keys {
			prefix = append(prefix, "export "+key+"="+ShellQuote(req.Env[key]))
		}
		remote = strings.Join(prefix, "; ") + "; " + remote
	}
	if _, err := m.Runner.Run(ctx, site, remote); err != nil {
		return err
	}
	return m.RefreshSite(ctx, siteID)
}

func allowedAgent(command string) bool {
	switch command {
	case "claude", "codex", "grok", "agy", "opencode", "codeagentcli":
		return true
	default:
		return false
	}
}

func ShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// TagRequest assigns a reminder tag and color to an agent pane.
type TagRequest struct {
	SocketID string `json:"socket_id"`
	PaneID   string `json:"pane_id"`
	Tag      string `json:"tag"`
	Color    string `json:"color"`
}

const MaxTagLength = 64

const restoreTitleHook = "select-pane -T '#{@loom_tag}'"

var (
	colorPattern  = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	paneIDPattern = regexp.MustCompile(`^%[0-9]+$`)
)

func validColorOrEmpty(color string) string {
	if colorPattern.MatchString(color) {
		return strings.ToLower(color)
	}
	return ""
}

// SetPaneTag stores the tag and color as pane user options (@loom_tag,
// @loom_color) and mirrors the tag into the pane title with select-pane -T.
// While a tag is set, a pane-title-changed hook restores the title so agents
// that emit terminal-title escapes do not overwrite it.
func (m *Manager) SetPaneTag(ctx context.Context, siteID string, req TagRequest) error {
	req.Tag = strings.TrimSpace(req.Tag)
	if len([]rune(req.Tag)) > MaxTagLength {
		return fmt.Errorf("tag must be at most %d characters", MaxTagLength)
	}
	if strings.IndexFunc(req.Tag, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("tag must not contain control characters")
	}
	if req.Color != "" && !colorPattern.MatchString(req.Color) {
		return fmt.Errorf("color must be #rrggbb")
	}
	if !paneIDPattern.MatchString(req.PaneID) {
		return fmt.Errorf("invalid pane_id")
	}
	m.mu.RLock()
	state, ok := m.States[siteID]
	if !ok {
		m.mu.RUnlock()
		return fmt.Errorf("unknown site")
	}
	socket := ""
	for _, pane := range state.Discovery.Panes {
		if pane.PaneID == req.PaneID && pane.Agent != "" && SocketID(siteID, pane.Socket) == req.SocketID {
			socket = pane.Socket
			break
		}
	}
	site := state.Site
	m.mu.RUnlock()
	if socket == "" {
		return fmt.Errorf("unknown pane")
	}
	tmux := "tmux -S " + ShellQuote(socket) + " "
	target := " -t " + ShellQuote(req.PaneID) + " "
	option := func(name, value string) string {
		if value == "" {
			return tmux + "set-option -p -u" + target + name
		}
		return tmux + "set-option -p" + target + name + " " + ShellQuote(value)
	}
	cmds := []string{
		option("@loom_tag", req.Tag),
		option("@loom_color", strings.ToLower(req.Color)),
		// select-pane -T expands formats; double '#' so tags such as "#(cmd)"
		// stay literal text instead of running a shell command.
		tmux + "select-pane" + target + "-T " + ShellQuote(strings.ReplaceAll(req.Tag, "#", "##")),
	}
	if req.Tag != "" {
		// #{@loom_tag} is expanded once, at hook time, without re-expanding the
		// tag text. Re-setting an unchanged title does not fire the hook again.
		cmds = append(cmds, tmux+"set-hook -p"+target+"pane-title-changed "+ShellQuote(restoreTitleHook))
	} else {
		cmds = append(cmds, tmux+"set-hook -p -u"+target+"pane-title-changed")
	}
	if _, err := m.Runner.Run(ctx, site, strings.Join(cmds, " && ")); err != nil {
		return err
	}
	return m.RefreshSite(ctx, siteID)
}

func SessionNodeID(siteID, socket, session string) string {
	h := sha256.Sum256([]byte(siteID + "\x00" + socket + "\x00" + session))
	return "agent-" + hex.EncodeToString(h[:])[:16]
}
