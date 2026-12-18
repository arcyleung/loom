package server

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/trajectory"
	"net/http"
	"strings"
)

// HTTP and MCP interfaces of the stenographer.

func (s *Server) stenoStatus(ctx context.Context) (trajectory.StenoStatus, error) {
	if s.Events == nil {
		return trajectory.StenoStatus{}, fmt.Errorf("the event log is disabled on this head")
	}
	if s.Steno == nil {
		return trajectory.StenoStatusBase(ctx, s.Events)
	}
	return s.Steno.Status(ctx)
}

// stenoStatusHTTP serves GET /api/v1/steno/status.
func (s *Server) stenoStatusHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	st, err := s.stenoStatus(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable", "detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.steno.v1", "status": st})
}

type transcribeRequest struct {
	AgentID  string `json:"agent_id"`
	MaxTurns int    `json:"max_turns"`
}

func (s *Server) transcribeNow(ctx context.Context, req transcribeRequest) (map[string]any, error) {
	if s.Steno == nil {
		return nil, fmt.Errorf("the stenographer is not available on this head")
	}
	if !strings.HasPrefix(req.AgentID, "agent-") {
		return nil, fmt.Errorf("agent_id must be an agent id (agent-<hex>)")
	}
	if req.MaxTurns < 0 || req.MaxTurns > 500 {
		return nil, fmt.Errorf("max_turns must be 0-500")
	}
	batch, jobs, err := s.Steno.TranscribeNow(ctx, req.AgentID, req.MaxTurns)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"batch": batch, "jobs": jobs}
	if batch.Budget {
		out["note"] = "the daily token budget is exhausted; remaining turns wait for the next UTC day"
	} else if len(batch.Agents) == 0 {
		out["note"] = "nothing to transcribe: the agent has no finished, untranscribed turns"
	}
	return out, nil
}

// stenoTranscribeHTTP serves POST /api/v1/steno/transcribe
// {"agent_id", "max_turns"?}. It waits for the jobs to finish.
func (s *Server) stenoTranscribeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req transcribeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "detail": err.Error()})
		return
	}
	out, err := s.transcribeNow(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "transcribe_failed", "detail": err.Error()})
		return
	}
	out["schema"] = "loom.steno.v1"
	writeJSON(w, http.StatusOK, out)
}

// stenoBacklogHTTP serves POST /api/v1/steno/backlog: start transcribing every
// agent in the backlog now. It returns immediately with the agents started;
// poll /api/v1/steno/status for progress.
func (s *Server) stenoBacklogHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.Steno == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "transcribe_failed", "detail": "the stenographer is not available on this head"})
		return
	}
	started, err := s.Steno.TranscribeBacklog(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "transcribe_failed", "detail": err.Error()})
		return
	}
	agents, turns := make([]string, 0, len(started)), 0
	for _, b := range started {
		agents = append(agents, b.AgentID)
		turns += b.Turns
	}
	out := map[string]any{"schema": "loom.steno.v1", "agents": agents, "turns": turns}
	if len(agents) == 0 {
		out["note"] = "nothing to start: the backlog is empty or every agent in it is already being transcribed"
	}
	writeJSON(w, http.StatusAccepted, out)
}

func (s *Server) mcpStenoTools() []mcpTool {
	return []mcpTool{
		{
			name: "steno_status", title: "Stenographer status",
			description: "Status of Loom's stenographer (the LLM that infers contracts for finished agent turns, blind to their outcomes): state (disabled, idle, running, budget_exhausted), the master switch and why it is disabled (switched off in the head's Settings, no host or key), last_success_at (finish time of the newest successful job, null if none), backend and model, cadence, tokens used today vs the daily budget, the last batch, the backlog of untranscribed finished turns per agent (with next_due), recent jobs (tokens, inserted/rejected clauses, errors) and recent errors.",
			schema:      objSchema(nil, map[string]any{}),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				if err := decodeArgs(args, &struct{}{}); err != nil {
					return nil, err
				}
				st, err := s.stenoStatus(ctx)
				if err != nil {
					return nil, err
				}
				return map[string]any{"status": st}, nil
			},
		},
		{
			name: "transcribe_now", title: "Transcribe agent now", write: true,
			description: "Run a stenographer pass for one agent now instead of waiting for the hourly schedule: its finished, untranscribed turns (oldest first) are sent to the model without their outcomes, and the inferred contracts are stored as status inferred and checked. Still bound by the daily token budget. Waits for the result.",
			schema: objSchema([]string{"agent_id"}, map[string]any{
				"agent_id":  strProp("agent_id (agent-<hex>)"),
				"max_turns": intProp("only the oldest N untranscribed turns (default: all, in as few requests as fit)", 0, 500),
			}),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				var req transcribeRequest
				if err := decodeArgs(args, &req); err != nil {
					return nil, err
				}
				return s.transcribeNow(ctx, req)
			},
		},
	}
}
