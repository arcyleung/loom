package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"loom/internal/fleet"
	"loom/internal/notes"
	"loom/internal/settings"
	"loom/internal/trajectory"
	"net/http"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

type Server struct {
	Manager *fleet.Manager
	Token   string
	Log     *slog.Logger
	Active  map[string]*terminalClient
	Mu      sync.Mutex
	// Notes is the head-hosted Notes graph. NewServer starts an in-memory
	// store; main replaces it with a file-backed one before serving.
	Notes *notes.NotesStore
	// Events is the agent event log; nil disables it.
	Events *trajectory.EventLog
	// Prober runs read-only probes; nil disables them.
	Prober *trajectory.Prober
	// Steno is the stenographer (it may be switched off); nil when the event
	// log is disabled.
	Steno *trajectory.Stenographer
	// Settings holds the head settings (stenographer switch and endpoint);
	// nil disables /api/v1/settings. Never exposed over MCP.
	Settings *settings.SettingsStore
	// MCP configures the /mcp endpoint.
	MCP         MCPOptions
	mcpSessions mcpSessions
	httpRoot    string
	// SampleRetention bounds how long resource samples and health events are
	// kept; zero keeps them forever.
	SampleRetention time.Duration
	healthMu        sync.RWMutex
	siteHealth      map[string]siteHealth
}

var httpRootPattern = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+$`)

func NewServer(manager *fleet.Manager, logger *slog.Logger) (*Server, error) {
	root := strings.TrimSuffix(strings.TrimSpace(os.Getenv("LOOM_HTTP_ROOT")), "/")
	if root != "" && (!httpRootPattern.MatchString(root) || path.Clean(root) != root) {
		return nil, fmt.Errorf("LOOM_HTTP_ROOT must be an absolute URL path, got %q", root)
	}
	token := strings.TrimSpace(os.Getenv("LOOM_TOKEN"))
	if token == "" {
		tokenBytes := make([]byte, 32)
		if _, err := rand.Read(tokenBytes); err != nil {
			return nil, fmt.Errorf("generate login token: %w", err)
		}
		token = base64.RawURLEncoding.EncodeToString(tokenBytes)
	}
	if logger == nil {
		logger = slog.Default()
	}
	notes, _ := notes.OpenNotesStore("")
	return &Server{Manager: manager, Token: token, Log: logger, Active: map[string]*terminalClient{}, Notes: notes, MCP: MCPOptions{Enabled: true, ReadOnly: true}, httpRoot: root}, nil
}

// HTTPPath returns the public URL path for an absolute Loom route.
func (s *Server) HTTPPath(route string) string {
	return s.httpRoot + route
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", s.health)
	mux.HandleFunc("/login", s.login)
	mux.HandleFunc("/logout", s.logout)
	mux.HandleFunc("/api/v1/sites", s.sites)
	mux.HandleFunc("/api/v1/sites/", s.siteAction)
	mux.HandleFunc("/api/v1/activity", s.activity)
	mux.HandleFunc("/api/v1/notes", s.notes)
	mux.HandleFunc("/api/v1/notes/chat", s.notesChat)
	mux.HandleFunc("/api/v1/notes/events", s.notesEvents)
	mux.HandleFunc("/api/v1/notes/search", s.notesSearch)
	mux.HandleFunc("/api/v1/events", s.events)
	mux.HandleFunc("/api/v1/samples", s.samples)
	mux.HandleFunc("/api/v1/events/stats", s.eventStats)
	mux.HandleFunc("/api/v1/contracts", s.contracts)
	mux.HandleFunc("/api/v1/contracts/", s.contractByID)
	mux.HandleFunc("/api/v1/checks", s.checks)
	mux.HandleFunc("/api/v1/probes", s.probes)
	mux.HandleFunc("/api/v1/turns", s.turns)
	mux.HandleFunc("/api/v1/turns/", s.turnByID)
	mux.HandleFunc("/api/v1/artifacts", s.artifacts)
	mux.HandleFunc("/api/v1/steno/status", s.stenoStatusHTTP)
	mux.HandleFunc("/api/v1/steno/transcribe", s.stenoTranscribeHTTP)
	mux.HandleFunc("/api/v1/steno/backlog", s.stenoBacklogHTTP)
	mux.HandleFunc("/api/v1/settings", s.settingsHTTP)
	mux.HandleFunc("/api/v1/settings/steno/test", s.settingsStenoTestHTTP)
	mux.HandleFunc("/mcp", s.mcp)
	mux.HandleFunc("/api/v1/terminal", s.terminal)
	mux.Handle("/static/", staticHandler())
	mux.HandleFunc("/", s.ui)
	handler := s.auth(mux)
	if s.httpRoot == "" {
		return handler
	}
	// Tailscale Funnel strips the mount path. Accept the public paths as well
	// for direct access and for proxies that forward the mount path intact.
	mounted := http.StripPrefix(s.httpRoot, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" {
			r.URL.Path = "/"
		}
		handler.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		if p == s.httpRoot || strings.HasPrefix(p, s.HTTPPath("/")) {
			mounted.ServeHTTP(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /mcp checks its own Bearer token (and never the session cookie).
		if r.URL.Path == "/api/v1/health" || r.URL.Path == "/login" || r.URL.Path == "/logout" || r.URL.Path == "/mcp" {
			next.ServeHTTP(w, r)
			return
		}
		if s.authenticated(r) {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || websocket.IsWebSocketUpgrade(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		http.Redirect(w, r, s.HTTPPath("/login"), http.StatusFound)
	})
}

func (s *Server) authenticated(r *http.Request) bool {
	candidate := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		candidate = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if candidate == "" {
		if cookie, err := r.Cookie("loom_session"); err == nil {
			candidate = cookie.Value
		}
	}
	return candidate != "" && subtle.ConstantTimeCompare([]byte(candidate), []byte(s.Token)) == 1
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.v1", "status": "ok", "time": time.Now().UTC()})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(loginPage))
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := ""
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		token = body.Token
	} else {
		_ = r.ParseForm()
		token = r.Form.Get("token")
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.Token)) != 1 {
		if strings.HasPrefix(r.Header.Get("Accept"), "application/json") || strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_token"})
		} else {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("invalid token"))
		}
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "loom_session", Value: s.Token, Path: s.cookiePath(), HttpOnly: true, SameSite: http.SameSiteStrictMode})
	if strings.HasPrefix(r.Header.Get("Accept"), "application/json") || strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeJSON(w, http.StatusOK, map[string]any{"status": "authenticated"})
		return
	}
	http.Redirect(w, r, s.HTTPPath("/"), http.StatusFound)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "loom_session", Value: "", Path: s.cookiePath(), MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	if r.Method == http.MethodPost {
		writeJSON(w, http.StatusOK, map[string]any{"status": "logged_out"})
		return
	}
	http.Redirect(w, r, s.HTTPPath("/login"), http.StatusFound)
}

func (s *Server) cookiePath() string {
	if s.httpRoot == "" {
		return "/"
	}
	return s.httpRoot
}

type siteView struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Host     string       `json:"host"`
	User     string       `json:"user"`
	Port     int          `json:"port"`
	Status   string       `json:"status"`
	Error    string       `json:"error,omitempty"`
	LastScan time.Time    `json:"last_scan,omitempty"`
	Sockets  []socketView `json:"sockets"`
	Health   *siteHealth  `json:"health,omitempty"`
}

type socketView struct {
	ID       string        `json:"id"`
	Label    string        `json:"label"`
	Status   string        `json:"status"`
	Error    string        `json:"error,omitempty"`
	Sessions []sessionView `json:"sessions"`
}

type sessionView struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Agent    string       `json:"agent,omitempty"`
	PaneID   string       `json:"pane_id"`
	Tag      string       `json:"tag,omitempty"`
	Color    string       `json:"color,omitempty"`
	CWD      string       `json:"cwd,omitempty"`
	Title    string       `json:"title,omitempty"`
	Activity string       `json:"activity,omitempty"`
	Windows  []windowView `json:"windows"`
}

type windowView struct {
	ID    string     `json:"id"`
	Name  string     `json:"name"`
	Panes []paneView `json:"panes"`
}

type paneView struct {
	ID             string `json:"id"`
	WindowID       string `json:"window_id"`
	PID            int    `json:"pid"`
	CurrentCommand string `json:"current_command"`
	Agent          string `json:"agent,omitempty"`
	Tag            string `json:"tag,omitempty"`
	Color          string `json:"color,omitempty"`
	CWD            string `json:"cwd,omitempty"`
	Title          string `json:"title,omitempty"`
	Activity       string `json:"activity,omitempty"`
}

func (s *Server) sites(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	views := make([]siteView, 0)
	for _, state := range s.Manager.Snapshot() {
		view := buildSiteView(state)
		view.Health = s.latestHealth(state.Site.ID)
		views = append(views, view)
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.v1", "sites": views})
}

func buildSiteView(state fleet.SiteState) siteView {
	v := siteView{ID: state.Site.ID, Name: state.Site.Name, Host: state.Site.Host, User: state.Site.User, Port: state.Site.Port, Status: state.Status, Error: state.Error, LastScan: state.LastScan, Sockets: []socketView{}}
	for _, remote := range state.Discovery.Sockets {
		sv := socketView{ID: fleet.SocketID(state.Site.ID, remote), Label: remoteLabel(remote), Status: "healthy", Sessions: []sessionView{}}
		for _, f := range state.Forwards {
			if f.RemoteSocket == remote {
				sv.Status, sv.Error = f.Status, f.Error
			}
		}
		seen := map[string]int{}
		for _, pane := range state.Discovery.Panes {
			// Keep the tree focused on agent panes. Shells and helper processes
			// remain available inside tmux but are not useful targets here.
			if pane.Socket != remote || pane.Agent == "" {
				continue
			}
			idx, ok := seen[pane.SessionID]
			if !ok {
				sv.Sessions = append(sv.Sessions, sessionView{ID: fleet.TargetID(state.Site.ID, remote, pane.SessionID), Name: pane.SessionName, Agent: pane.Agent, PaneID: pane.PaneID, Tag: pane.Tag, Color: pane.Color, CWD: pane.CWD, Title: pane.Title, Windows: []windowView{}})
				idx = len(sv.Sessions) - 1
				seen[pane.SessionID] = idx
			} else if sv.Sessions[idx].Agent == "" && pane.Agent != "" {
				sv.Sessions[idx].Agent = pane.Agent
			}
			session := &sv.Sessions[idx]
			winIdx := -1
			for i := range session.Windows {
				if session.Windows[i].ID == pane.WindowID {
					winIdx = i
				}
			}
			if winIdx < 0 {
				session.Windows = append(session.Windows, windowView{ID: pane.WindowID, Name: pane.WindowName})
				winIdx = len(session.Windows) - 1
			}
			session.Windows[winIdx].Panes = append(session.Windows[winIdx].Panes, paneView{ID: pane.PaneID, WindowID: pane.WindowID, PID: pane.PanePID, CurrentCommand: pane.CurrentCommand, Agent: pane.Agent, Tag: pane.Tag, Color: pane.Color, CWD: pane.CWD, Title: pane.Title, Activity: state.Activity[fleet.ActivityKey(remote, pane.PaneID)].State})
			session.Activity = fleet.MergeActivity(session.Activity, state.Activity[fleet.ActivityKey(remote, pane.PaneID)].State)
		}
		v.Sockets = append(v.Sockets, sv)
	}
	return v
}

func remoteLabel(path string) string {
	parts := strings.Split(strings.TrimRight(path, "/"), "/")
	if len(parts) == 0 {
		return path
	}
	return parts[len(parts)-1]
}

func (s *Server) siteAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 4 || parts[0] != "api" || parts[1] != "v1" || parts[2] != "sites" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	siteID, action := parts[3], ""
	if len(parts) >= 5 {
		action = parts[4]
	}
	if action == "refresh" && r.Method == http.MethodPost {
		if err := s.Manager.RefreshSite(r.Context(), siteID); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "site_unavailable", "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "refreshed"})
		return
	}
	if action == "tags" && r.Method == http.MethodPost {
		var req fleet.TagRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		if err := s.Manager.SetPaneTag(r.Context(), siteID, req); err != nil {
			status := http.StatusBadRequest
			if strings.Contains(err.Error(), "ssh ") {
				status = http.StatusBadGateway
			}
			writeJSON(w, status, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "tagged", "pane_id": req.PaneID})
		return
	}
	if action == "agents" && r.Method == http.MethodPost {
		var req fleet.SpawnRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		if err := s.Manager.Spawn(r.Context(), siteID, req); err != nil {
			status := http.StatusBadRequest
			if strings.Contains(err.Error(), "ssh ") || strings.Contains(err.Error(), "connect") {
				status = http.StatusBadGateway
			}
			writeJSON(w, status, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "spawned", "agent_id": req.AgentID})
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
}

type notesChatRequest struct {
	Message string `json:"message"`
}

type notesChatResponse struct {
	Schema   string         `json:"schema"`
	Reply    string         `json:"reply"`
	Data     map[string]any `json:"data"`
	Version  int64          `json:"version"`
	Provider string         `json:"provider"`
}

const maxNotesBody = 2 << 20

// notes returns the mind map for the Notes tab. GET builds a fresh map from
// the live tree; POST {"data": savedMap} merges the live tree into a saved map.
// Run keeps live site and session nodes in the head's Notes graph current,
// whether or not a browser is open.
func (s *Server) Run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		s.mergeLiveNotes()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// mergeLiveNotes merges discovery into the graph once every site has finished
// its first scan, so sessions are not briefly marked offline at startup.
func (s *Server) mergeLiveNotes() {
	states := s.Manager.Snapshot()
	for _, st := range states {
		if st.LastScan.IsZero() && st.LastError.IsZero() {
			return
		}
	}
	if err := s.Notes.MergeLive(states); err != nil {
		s.Log.Warn("notes: live merge failed", "error", err)
	}
}

// notes serves the head-hosted Notes graph. GET returns it; PUT saves a
// browser's copy ({base_version, data}) and answers 409 with the current graph
// when someone else edited it since base_version.
func (s *Server) notes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, notesResponse(s.Notes.Get()))
	case http.MethodPut:
		var req struct {
			BaseVersion int64          `json:"base_version"`
			Data        map[string]any `json:"data"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxNotesBody)).Decode(&req); err != nil || req.Data == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		snap, err := s.Notes.Put(req.BaseVersion, req.Data, s.Manager.Snapshot())
		if errors.Is(err, notes.ErrNotesConflict) {
			resp := notesResponse(snap)
			resp["error"] = "conflict"
			writeJSON(w, http.StatusConflict, resp)
			return
		}
		if err != nil {
			s.Log.Error("notes: save failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "save_failed"})
			return
		}
		writeJSON(w, http.StatusOK, notesResponse(snap))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func notesResponse(snap notes.NotesSnapshot) map[string]any {
	return map[string]any{"schema": "loom.v3", "version": snap.Version, "has_user_data": snap.HasUserData, "updated_at": snap.UpdatedAt, "data": snap.Data}
}

// notesEvents streams {"version":N} as Server-Sent Events whenever the graph
// (or an agent log shown with it) changes.
func (s *Server) notesEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ch, cancel := s.Notes.Subscribe()
	defer cancel()
	send := func(v int64) bool {
		_, err := fmt.Fprintf(w, "data: {\"version\":%d}\n\n", v)
		flusher.Flush()
		return err == nil
	}
	if !send(s.Notes.Get().Version) {
		return
	}
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case v := <-ch:
			if !send(v) {
				return
			}
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) notesChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req notesChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxNotesBody)).Decode(&req); err != nil || strings.TrimSpace(req.Message) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "message_required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	reply, ops, provider, err := notes.RunCodexNotes(ctx, req.Message, s.Notes.Get().Data)
	if err != nil {
		s.Log.Warn("notes chat: codex unavailable, using local fallback", "error", err)
		reply, ops = notes.FallbackNotes(req.Message)
		reply += "\n\nCodex error: " + truncateRunes(err.Error(), 300)
		provider = "local-fallback"
	}
	snap, err := s.Notes.Update(func(data map[string]any) (bool, error) {
		_, n := notes.ApplyNotesOperations(data, ops)
		return n > 0, nil
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "save_failed"})
		return
	}
	writeJSON(w, http.StatusOK, notesChatResponse{Schema: "loom.v3", Reply: reply, Data: snap.Data, Version: snap.Version, Provider: provider})
}

func (s *Server) terminal(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "websocket_required"})
		return
	}
	siteID, socketRef, sessionRef, paneRef := r.URL.Query().Get("site_id"), r.URL.Query().Get("socket_id"), r.URL.Query().Get("session_id"), r.URL.Query().Get("pane_id")
	site, remoteSocket, sessionName, attachTarget, _, ok := s.Manager.LookupTargetPane(siteID, socketRef, sessionRef, paneRef)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "target_stale"})
		return
	}
	_, ok = s.Manager.LocalForward(site.ID, remoteSocket)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "forward_failed"})
		return
	}
	key := siteID + "\x00" + socketRef + "\x00" + attachTarget
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, ReadBufferSize: 4096, WriteBufferSize: 4096}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	client := &terminalClient{conn: conn}
	s.claimWriter(key, client)
	defer s.releaseWriter(key, client)
	// A tmux Unix socket relies on same-user peer credentials.  An SSH
	// stream-local forward carries the byte stream but cannot preserve those
	// credentials, so some tmux servers reject a client through the forwarded
	// socket with "not a terminal".  Keep the forward for discovery/liveness,
	// and attach through the site's SSH connection with a real PTY instead.
	sshArgs := []string{"-tt", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3"}
	if site.Port != 22 {
		sshArgs = append(sshArgs, "-p", fmt.Sprint(site.Port))
	}
	if site.IdentityFile != "" {
		sshArgs = append(sshArgs, "-i", site.IdentityFile)
	}
	sshArgs = append(sshArgs, site.User+"@"+site.Host, "tmux -S "+fleet.ShellQuote(remoteSocket)+" attach-session -t "+fleet.ShellQuote(attachTarget))
	cmd := exec.Command("ssh", sshArgs...)
	// tmux uses TERM to select a terminal capability set.  The Go service may
	// itself run under a supervisor without a terminal environment, even though
	// pty.Start gives the child a real pseudo-terminal.  Provide a conservative
	// default so attach works for browser clients in that case.
	env := make([]string, 0, len(os.Environ())+1)
	for _, value := range os.Environ() {
		// Do not inherit the Head's own tmux client marker.  When Loom is
		// launched from a tmux pane, forwarding TMUX makes the attach command
		// target the nested client instead of the selected remote server.
		if strings.HasPrefix(value, "TMUX=") {
			continue
		}
		env = append(env, value)
	}
	env = append(env, "TERM=xterm-256color")
	cmd.Env = env
	ptmx, err := pty.Start(cmd)
	if err != nil {
		_ = conn.WriteJSON(map[string]any{"type": "error", "code": "attach_failed"})
		return
	}
	defer func() { _ = ptmx.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 8192)
		for {
			n, readErr := ptmx.Read(buf)
			if n > 0 {
				_ = client.send(websocket.BinaryMessage, append([]byte(nil), buf[:n]...))
			}
			if readErr != nil {
				s.Log.Info("terminal PTY ended", "site", site.ID, "session", sessionName, "target", attachTarget, "error", readErr)
				_ = client.sendJSON(map[string]any{"type": "state", "state": "closed"})
				_ = conn.Close()
				return
			}
		}
	}()
	for {
		messageType, data, readErr := conn.ReadMessage()
		if readErr != nil {
			return
		}
		if messageType != websocket.TextMessage && messageType != websocket.BinaryMessage {
			continue
		}
		var msg struct {
			Type string `json:"type"`
			Data string `json:"data"`
			Rows uint16 `json:"rows"`
			Cols uint16 `json:"cols"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "input":
			if client.writer.Load() {
				_, _ = ptmx.Write([]byte(msg.Data))
			}
		case "resize":
			if msg.Rows > 0 && msg.Cols > 0 {
				_ = pty.Setsize(ptmx, &pty.Winsize{Rows: msg.Rows, Cols: msg.Cols})
			}
		case "close":
			return
		case "ping":
			_ = client.sendJSON(map[string]any{"type": "pong"})
		}
	}
}

func (s *Server) ui(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(strings.Replace(indexPage, `<base href="/">`, `<base href="`+s.HTTPPath("/")+`">`, 1)))
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// activity returns agent pane activity keyed by "siteID|socketID|paneID", the
// same identifiers the browser gets from /api/v1/sites.
func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	panes := map[string]fleet.PaneActivity{}
	for _, state := range s.Manager.Snapshot() {
		for _, pane := range state.Discovery.Panes {
			if a, ok := state.Activity[fleet.ActivityKey(pane.Socket, pane.PaneID)]; ok {
				panes[state.Site.ID+"|"+fleet.SocketID(state.Site.ID, pane.Socket)+"|"+pane.PaneID] = a
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.v1", "panes": panes})
}

// terminalClient is one browser terminal connection. Only one client per pane
// may type; the newest connection takes control and the previous writer is
// switched to read-only, so a stale or duplicate connection never locks a
// user out of a pane.
type terminalClient struct {
	conn   *websocket.Conn
	writer atomic.Bool
	mu     sync.Mutex // gorilla/websocket allows one concurrent writer
}

func (c *terminalClient) send(messageType int, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return nil
	}
	return c.conn.WriteMessage(messageType, data)
}

func (c *terminalClient) sendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.send(websocket.TextMessage, b)
}

func (s *Server) claimWriter(key string, c *terminalClient) {
	s.Mu.Lock()
	prev := s.Active[key]
	s.Active[key] = c
	c.writer.Store(true)
	if prev != nil {
		prev.writer.Store(false)
	}
	s.Mu.Unlock()
	_ = c.sendJSON(map[string]any{"type": "state", "state": "writer"})
	if prev != nil {
		_ = prev.sendJSON(map[string]any{"type": "state", "state": "readonly"})
	}
}

func (s *Server) releaseWriter(key string, c *terminalClient) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.Active[key] == c {
		delete(s.Active, key)
	}
}
