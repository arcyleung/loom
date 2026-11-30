package loom

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

type Server struct {
	Manager *Manager
	Token   string
	Log     *slog.Logger
	Active  map[string]bool
	Mu      sync.Mutex
}

func NewServer(manager *Manager, logger *slog.Logger) (*Server, error) {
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
	return &Server{Manager: manager, Token: token, Log: logger, Active: map[string]bool{}}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", s.health)
	mux.HandleFunc("/login", s.login)
	mux.HandleFunc("/logout", s.logout)
	mux.HandleFunc("/api/v1/sites", s.sites)
	mux.HandleFunc("/api/v1/sites/", s.siteAction)
	mux.HandleFunc("/api/v1/notes", s.notes)
	mux.HandleFunc("/api/v1/notes/chat", s.notesChat)
	mux.HandleFunc("/api/v1/terminal", s.terminal)
	mux.Handle("/static/", staticHandler())
	mux.HandleFunc("/", s.ui)
	return s.auth(mux)
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" || r.URL.Path == "/login" || r.URL.Path == "/logout" {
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
		http.Redirect(w, r, "/login", http.StatusFound)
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
	http.SetCookie(w, &http.Cookie{Name: "loom_session", Value: s.Token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	if strings.HasPrefix(r.Header.Get("Accept"), "application/json") || strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeJSON(w, http.StatusOK, map[string]any{"status": "authenticated"})
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "loom_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	if r.Method == http.MethodPost {
		writeJSON(w, http.StatusOK, map[string]any{"status": "logged_out"})
		return
	}
	http.Redirect(w, r, "/login", http.StatusFound)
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
}

type socketView struct {
	ID       string        `json:"id"`
	Label    string        `json:"label"`
	Status   string        `json:"status"`
	Error    string        `json:"error,omitempty"`
	Sessions []sessionView `json:"sessions"`
}

type sessionView struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Agent   string       `json:"agent,omitempty"`
	PaneID  string       `json:"pane_id"`
	Windows []windowView `json:"windows"`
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
}

func (s *Server) sites(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	views := make([]siteView, 0)
	for _, state := range s.Manager.Snapshot() {
		views = append(views, buildSiteView(state))
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.v1", "sites": views})
}

func buildSiteView(state SiteState) siteView {
	v := siteView{ID: state.Site.ID, Name: state.Site.Name, Host: state.Site.Host, User: state.Site.User, Port: state.Site.Port, Status: state.Status, Error: state.Error, LastScan: state.LastScan, Sockets: []socketView{}}
	for _, remote := range state.Discovery.Sockets {
		sv := socketView{ID: socketID(state.Site.ID, remote), Label: remoteLabel(remote), Status: "healthy", Sessions: []sessionView{}}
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
				sv.Sessions = append(sv.Sessions, sessionView{ID: targetID(state.Site.ID, remote, pane.SessionID), Name: pane.SessionName, Agent: pane.Agent, PaneID: pane.PaneID, Windows: []windowView{}})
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
			session.Windows[winIdx].Panes = append(session.Windows[winIdx].Panes, paneView{ID: pane.PaneID, WindowID: pane.WindowID, PID: pane.PanePID, CurrentCommand: pane.CurrentCommand, Agent: pane.Agent})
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
	if action == "agents" && r.Method == http.MethodPost {
		var req SpawnRequest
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
	XML     string `json:"xml,omitempty"`
}

type notesChatResponse struct {
	Schema   string `json:"schema"`
	Reply    string `json:"reply"`
	XML      string `json:"xml"`
	Provider string `json:"provider"`
}

func (s *Server) notes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	states := s.Manager.Snapshot()
	sites := make([]siteView, 0, len(states))
	for _, state := range states {
		sites = append(sites, buildSiteView(state))
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.v1", "xml": notesDiagramXML(states), "sites": sites})
}

func (s *Server) notesChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	var req notesChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Message) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "message_required"})
		return
	}
	xml := req.XML
	if !strings.Contains(xml, "<mxGraphModel") {
		xml = notesDiagramXML(s.Manager.Snapshot())
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	reply, updated, provider, err := runCodexNotes(ctx, req.Message, xml, s.Manager.Snapshot())
	if err != nil {
		reply, updated = fallbackNotes(req.Message, xml, s.Manager.Snapshot())
		provider = "local-fallback"
	}
	writeJSON(w, http.StatusOK, notesChatResponse{Schema: "loom.v1", Reply: reply, XML: updated, Provider: provider})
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
	_, ok = s.Manager.localForward(site.ID, remoteSocket)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "forward_failed"})
		return
	}
	key := siteID + "\x00" + socketRef + "\x00" + attachTarget
	s.Mu.Lock()
	writer := !s.Active[key]
	if writer {
		s.Active[key] = true
	}
	s.Mu.Unlock()
	defer func() {
		if !writer {
			return
		}
		s.Mu.Lock()
		delete(s.Active, key)
		s.Mu.Unlock()
	}()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, ReadBufferSize: 4096, WriteBufferSize: 4096}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	if !writer {
		_ = conn.WriteJSON(map[string]any{"type": "state", "state": "readonly"})
	}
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
	sshArgs = append(sshArgs, site.User+"@"+site.Host, "tmux -S "+shellQuote(remoteSocket)+" attach-session -t "+shellQuote(attachTarget))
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
				_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte(nil), buf[:n]...))
			}
			if readErr != nil {
				s.Log.Info("terminal PTY ended", "site", site.ID, "session", sessionName, "target", attachTarget, "error", readErr)
				_ = conn.WriteJSON(map[string]any{"type": "state", "state": "closed"})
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
			if writer {
				_, _ = ptmx.Write([]byte(msg.Data))
			}
		case "resize":
			if msg.Rows > 0 && msg.Cols > 0 {
				_ = pty.Setsize(ptmx, &pty.Winsize{Rows: msg.Rows, Cols: msg.Cols})
			}
		case "close":
			return
		case "ping":
			_ = conn.WriteJSON(map[string]any{"type": "pong"})
		}
	}
}

func (s *Server) ui(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(indexPage))
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
