package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// A minimal Model Context Protocol server (Streamable HTTP transport, tools
// only) at POST /mcp. Each POST carries one JSON-RPC message; requests get a
// JSON response, notifications get 202. There is no server-initiated stream,
// so GET returns 405.
//
// Auth is the Loom token as a Bearer header. The browser session cookie is
// deliberately not accepted here, so a web page cannot drive the MCP server
// with a logged-in user's cookie.

const (
	mcpLatestProtocol = "2025-06-18"
	mcpServerName     = "loom"
	mcpServerVersion  = "0.3.0"
	maxMCPBody        = 1 << 20
)

var mcpSupportedProtocols = map[string]bool{"2025-06-18": true, "2025-03-26": true, "2024-11-05": true}

type MCPOptions struct {
	Enabled  bool
	ReadOnly bool
}

type jsonrpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonrpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

// mcpSessions remembers the client name from initialize, used as the actor on
// logged events. Unknown session ids are accepted (actor "mcp") so clients keep
// working across head restarts.
type mcpSessions struct {
	mu      sync.Mutex
	clients map[string]mcpSession
}

type mcpSession struct {
	client  string
	created time.Time
}

func (s *mcpSessions) add(client string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients == nil {
		s.clients = map[string]mcpSession{}
	}
	// Bound memory: drop sessions older than a day.
	for k, v := range s.clients {
		if time.Since(v.created) > 24*time.Hour {
			delete(s.clients, k)
		}
	}
	s.clients[id] = mcpSession{client: client, created: time.Now()}
	return id
}

func (s *mcpSessions) client(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.clients[id]; ok && c.client != "" {
		return c.client
	}
	return "mcp"
}

// mcpCall carries per-request context into tool handlers.
type mcpCall struct {
	client string
}

func (s *Server) mcp(w http.ResponseWriter, r *http.Request) {
	if !s.MCP.Enabled {
		http.NotFound(w, r)
		return
	}
	auth := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(s.Token)) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="loom"`)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized", "detail": "send Authorization: Bearer <LOOM_TOKEN>"})
		return
	}
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK) // session end; nothing to clean up
		return
	default:
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req jsonrpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMCPBody)).Decode(&req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		writeJSON(w, http.StatusBadRequest, jsonrpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &jsonrpcError{Code: -32700, Message: "invalid JSON-RPC message (batches are not supported)"}})
		return
	}
	if len(req.ID) == 0 { // notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	call := &mcpCall{client: s.mcpSessions.client(r.Header.Get("Mcp-Session-Id"))}
	resp := jsonrpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
			ClientInfo      struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := p.ProtocolVersion
		if !mcpSupportedProtocols[version] {
			version = mcpLatestProtocol
		}
		w.Header().Set("Mcp-Session-Id", s.mcpSessions.add(p.ClientInfo.Name))
		resp.Result = map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": mcpServerName, "version": mcpServerVersion},
			"instructions":    s.mcpInstructions(),
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		var tools []map[string]any
		for _, t := range s.mcpTools() {
			if t.write && s.MCP.ReadOnly {
				continue
			}
			tools = append(tools, map[string]any{"name": t.name, "title": t.title, "description": t.description, "inputSchema": t.schema, "annotations": t.annotations()})
		}
		resp.Result = map[string]any{"tools": tools}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &jsonrpcError{Code: -32602, Message: "invalid params"}
			break
		}
		resp.Result, resp.Error = s.callMCPTool(r.Context(), call, p.Name, p.Arguments)
	default:
		resp.Error = &jsonrpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) callMCPTool(ctx context.Context, call *mcpCall, name string, args json.RawMessage) (any, *jsonrpcError) {
	var tool *mcpTool
	for _, t := range s.mcpTools() {
		if t.name == name {
			t := t
			tool = &t
			break
		}
	}
	if tool == nil {
		return nil, &jsonrpcError{Code: -32602, Message: "unknown tool: " + name}
	}
	if tool.write && s.MCP.ReadOnly {
		return mcpToolError(fmt.Errorf("%s is disabled: the Loom head runs with MCP_READONLY=true", name)), nil
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	result, err := tool.handler(ctx, call, args)
	if err != nil {
		return mcpToolError(err), nil
	}
	b, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return mcpToolError(err), nil
	}
	out := map[string]any{"content": []any{map[string]any{"type": "text", "text": string(b)}}}
	// structuredContent must be a JSON object.
	var obj map[string]any
	if json.Unmarshal(b, &obj) == nil {
		out["structuredContent"] = obj
	}
	return out, nil
}

func mcpToolError(err error) map[string]any {
	return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": err.Error()}}}
}

func (s *Server) mcpInstructions() string {
	mode := "read-only (MCP_READONLY=true): you can inspect agents, their screens, the Notes graph and the event log, but not change anything."
	if !s.MCP.ReadOnly {
		mode = "read-write: you can also add and review contracts (set_contract, review_contract), run the stenographer now (transcribe_now), edit user notes, set agent tags, and send prompts to agents (send_to_agent / ask_agent). Sending text to an agent runs it in that agent's session; confirm with the user before doing so unless they asked for it."
	}
	return "Loom manages AI coding agents (claude, codex, ...) running in tmux on remote sites. " +
		"Each live agent session has an agent_id (agent-<hex>), which is also its node id in the Notes graph. " +
		"Start with list_agents for who runs where (site, host, cwd, title, activity). " +
		"To work out which agent handles a topic, call find_agents and judge the returned evidence yourself: names differ " +
		"(e.g. 'stable diffusion' vs a 'sdxl' directory), so do not rely only on the score. " +
		"read_agent_screen shows what an agent is doing right now; query_events and query_events_sql answer what happened when, " +
		"in head order (seq). agent_timeline lists an agent's turns (prompt, outcome, artifacts, check summary), get_turn shows one turn's steps, effects and " +
		"design-by-contract record (inputs, outputs, pre/postconditions, invariants, errors) with checks, list_artifacts answers who touched a file. " +
		"steno_status shows the stenographer (contract inference) backlog and token budget. list_violations lists failed contract checks (invariants are checked as each agent step is ingested); " +
		"run_probe runs an allowlisted read-only probe (file, port, process, git, loopback HTTP) on an agent's site. This server is " + mode
}

// mcpTool describes one tool. Write tools are hidden and refused when the head
// runs with MCP_READONLY=true.
type mcpTool struct {
	name, title, description string
	schema                   map[string]any
	write, destructive       bool
	handler                  func(ctx context.Context, call *mcpCall, args json.RawMessage) (any, error)
}

func (t mcpTool) annotations() map[string]any {
	return map[string]any{"title": t.title, "readOnlyHint": !t.write, "destructiveHint": t.destructive, "idempotentHint": !t.write, "openWorldHint": false}
}

// decodeArgs unmarshals tool arguments strictly so typos surface as errors.
func decodeArgs(args json.RawMessage, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(args)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// Schema helpers.
func objSchema(required []string, props map[string]any) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func intProp(desc string, min, max int) map[string]any {
	return map[string]any{"type": "integer", "description": desc, "minimum": min, "maximum": max}
}
