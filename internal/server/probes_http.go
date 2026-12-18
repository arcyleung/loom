package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"loom/internal/trajectory"
	"net/http"
)

// probeRequest is the body of POST /api/v1/probes and the run_probe tool:
// either an ad-hoc probe on an agent (or site), or a contract's probe.
type probeRequest struct {
	AgentID    string          `json:"agent_id"`
	PaneID     string          `json:"pane_id"`
	SiteID     string          `json:"site_id"`
	Probe      json.RawMessage `json:"probe"`
	ContractID string          `json:"contract_id"`
	TurnID     string          `json:"turn_id"`
}

func (s *Server) runProbe(ctx context.Context, req probeRequest, actor string) (trajectory.ProbeResult, error) {
	if s.Prober == nil {
		return trajectory.ProbeResult{}, fmt.Errorf("probes are disabled on this head")
	}
	if req.ContractID != "" {
		if len(req.Probe) > 0 {
			return trajectory.ProbeResult{}, fmt.Errorf("give either probe or contract_id, not both")
		}
		return s.Prober.RunContract(ctx, req.ContractID, req.AgentID, req.TurnID, actor)
	}
	if len(req.Probe) == 0 {
		return trajectory.ProbeResult{}, fmt.Errorf("probe (or contract_id) is required")
	}
	spec, err := trajectory.ParseProbe(req.Probe)
	if err != nil {
		return trajectory.ProbeResult{}, err
	}
	return s.Prober.RunAdhoc(ctx, req.AgentID, req.PaneID, req.SiteID, spec, actor)
}

// probes serves POST /api/v1/probes.
func (s *Server) probes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req probeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "detail": err.Error()})
		return
	}
	res, err := s.runProbe(r.Context(), req, "http")
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, trajectory.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": "probe_failed", "detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.probes.v1", "result": res})
}

func (s *Server) mcpProbeTools() []mcpTool {
	return []mcpTool{{
		name: "run_probe", title: "Run read-only probe",
		description: "Run one allowlisted, read-only probe now over a separate SSH exec on an agent's site (never inside its tmux pane) and return pass/fail/unknown with the evidence. Probes: " +
			`{"file_exists": "<path>"}, {"file_sha256": ["<path>", "<sha256>"]} (or just a path to report the hash), {"port_listening": {"port": 8010, "addr": "127.0.0.1"}}, ` +
			`{"process_running": "<pgrep -f regex>"}, {"git_head": ["<repo>", "<sha>"]} (or a repo), {"git_clean": "<repo>"}, {"http_ok": "http://127.0.0.1:<port>/path"} (loopback only). ` +
			"Relative paths and $cwd resolve against the agent's cwd. Alternatively pass contract_id to re-run a probe contract and update its check (turn_id for a standing postcondition). The result is logged as a probe event (seq).",
		schema: objSchema(nil, map[string]any{
			"agent_id":    strProp("agent whose site and cwd to probe"),
			"pane_id":     strProp("tmux pane id, when the session has several agent panes"),
			"site_id":     strProp("site to probe when no agent is given (absolute paths only)"),
			"probe":       clauseProp(`one probe object, e.g. {"port_listening": {"port": 8010}}`),
			"contract_id": strProp("run this probe contract instead of an ad-hoc probe"),
			"turn_id":     strProp("turn for a standing postcondition contract"),
		}),
		handler: func(ctx context.Context, call *mcpCall, args json.RawMessage) (any, error) {
			var req probeRequest
			if err := decodeArgs(args, &req); err != nil {
				return nil, err
			}
			res, err := s.runProbe(ctx, req, call.client)
			if err != nil {
				return nil, err
			}
			return map[string]any{"result": res}, nil
		},
	}}
}
