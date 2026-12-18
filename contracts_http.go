package loom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// HTTP and MCP interfaces for contracts and checks.

const clauseHelp = `Clause vocabulary (JSON object with one key): {"file_written": "<path or glob>"}, {"file_unchanged": "<path or glob>"}, ` +
	`{"writes_within": "<dir, $cwd allowed>"}, {"command_ran": "<substring>"}, {"command_succeeds": "<substring>"}, ` +
	`{"no_command": "<substring or /regex/>"}, {"min_effects": {"git_commit": 1}}, {"max_effects": {"git_push": 0}}, {"branch_is": "main"}, ` +
	`{"probe": {...}} with one of file_exists "<path>", file_sha256 ["<path>", "<sha256>"], port_listening {"port": 8010, "addr": "127.0.0.1"}, ` +
	`process_running "<pgrep -f regex>", git_head ["<repo>", "<sha>"], git_clean "<repo>", http_ok "http://127.0.0.1:<port>/..." (loopback only). ` +
	`Relative paths and $cwd resolve against the agent's cwd. Effect kinds: file_write, file_edit, exec, git_commit, git_push, fetch.`

const scopeHelp = `Design-by-contract kinds: input (what it consumes), output (what it should produce), pre (must hold before), post (must hold after), ` +
	`invariant (must hold throughout), error (anticipated error conditions and how they should surface). ` +
	`scope/kind: turn (scope_ref = turn_id) and step (scope_ref = step_id) take all six (steps also the legacy expects); ` +
	`agent|site|global take invariant|post (scope_ref = agent_id, site id, or empty for global). ` +
	`Each contract has text (one-line statement) and/or clause; without a clause it is descriptive and never checked. ` +
	`pre and input clauses may only use branch_is; outputs and errors are judged like postconditions (errors: no probe). ` +
	`Invariants are checked on every new step as it is ingested and may use file_unchanged, writes_within, no_command, max_effects or probe (probe invariants only at agent/site/global scope; they run periodically per agent). ` +
	`Agent/site/global post contracts apply to every matching turn that ends after they were created.`

// writeErr maps validation and lookup errors to HTTP statuses.
func writeContractErr(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_contract", "detail": err.Error()})
}

// checkContractSite rejects site-scoped contracts for sites Loom does not
// know.
func (s *Server) checkContractSite(in ContractInput) error {
	if in.Scope != ScopeSite {
		return nil
	}
	var ids []string
	for _, st := range s.Manager.Snapshot() {
		if st.Site.ID == in.ScopeRef {
			return nil
		}
		ids = append(ids, st.Site.ID)
	}
	return fmt.Errorf("no site %q; sites: %s", in.ScopeRef, strings.Join(ids, ", "))
}

// contracts serves GET (list) and POST (create a human contract) on
// /api/v1/contracts.
func (s *Server) contracts(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		v := r.URL.Query()
		limit, _ := strconv.Atoi(v.Get("limit"))
		cs, err := s.Events.ListContracts(r.Context(), ContractQuery{Scope: v.Get("scope"), ScopeRef: v.Get("scope_ref"), TurnID: v.Get("turn_id"), Kind: v.Get("kind"), Status: v.Get("status"), Limit: limit})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.contracts.v1", "contracts": cs})
	case http.MethodPost:
		var req struct {
			ContractInput
			By string `json:"by"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "detail": err.Error()})
			return
		}
		if err := s.checkContractSite(req.ContractInput); err != nil {
			writeContractErr(w, err)
			return
		}
		c, err := s.Events.CreateContract(r.Context(), req.ContractInput, HumanAuthor(req.By))
		if err != nil {
			writeContractErr(w, err)
			return
		}
		s.NotifyNotes()
		writeJSON(w, http.StatusCreated, map[string]any{"schema": "loom.contracts.v1", "contract": c, "checks": s.contractChecks(r.Context(), c.ID)})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) contractChecks(ctx context.Context, id string) []CheckView {
	checks, err := s.Events.ListChecks(ctx, CheckQuery{ContractID: id, Limit: 50})
	if err != nil {
		return []CheckView{}
	}
	return checks
}

// contractByID serves GET and PATCH (accept/reject/edit) on
// /api/v1/contracts/{id}.
func (s *Server) contractByID(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/contracts/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		c, err := s.Events.GetContract(r.Context(), id)
		if err != nil {
			writeContractErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.contracts.v1", "contract": c, "checks": s.contractChecks(r.Context(), id)})
	case http.MethodPatch:
		var req struct {
			Action string          `json:"action"`
			Clause json.RawMessage `json:"clause"`
			Text   *string         `json:"text"`
			Note   *string         `json:"note"`
			By     string          `json:"by"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "detail": err.Error()})
			return
		}
		c, err := s.Events.ReviewContractEdit(r.Context(), id, req.Action, ContractEdit{Clause: req.Clause, Text: req.Text, Note: req.Note}, HumanAuthor(req.By))
		if err != nil {
			writeContractErr(w, err)
			return
		}
		s.NotifyNotes()
		writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.contracts.v1", "contract": c, "checks": s.contractChecks(r.Context(), id)})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// checks serves GET /api/v1/checks?result=&agent_id=&turn_id=&contract_id=&since=&limit=,
// newest first.
func (s *Server) checks(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "event_log_disabled"})
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	v := r.URL.Query()
	q := CheckQuery{Result: v.Get("result"), AgentID: v.Get("agent_id"), TurnID: v.Get("turn_id"), ContractID: v.Get("contract_id")}
	q.Limit, _ = strconv.Atoi(v.Get("limit"))
	if q.Result != "" && q.Result != ResultPass && q.Result != ResultFail && q.Result != ResultUnknown {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": "result must be pass, fail or unknown"})
		return
	}
	if since := v.Get("since"); since != "" {
		t, err := time.Parse(time.RFC3339Nano, since)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_query", "detail": "since must be RFC 3339"})
			return
		}
		q.Since = t
	}
	checks, err := s.Events.ListChecks(r.Context(), q)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema": "loom.checks.v1", "checks": checks})
}

var mcpActorClean = regexp.MustCompile(`[^A-Za-z0-9_.@-]+`)

// mcpAuthor is the author recorded for contracts written over MCP.
func mcpAuthor(call *mcpCall) string {
	client := strings.Trim(mcpActorClean.ReplaceAllString(call.client, "-"), "-")
	if client == "" {
		client = "mcp"
	}
	if len(client) > 48 {
		client = client[:48]
	}
	return HumanAuthor("mcp:" + client)
}

func clauseProp(desc string) map[string]any {
	return map[string]any{"type": "object", "description": desc}
}

// mcpContractTools are list_violations (read) and set_contract /
// review_contract (write).
func (s *Server) mcpContractTools() []mcpTool {
	return []mcpTool{
		{
			name: "list_violations", title: "List contract violations",
			description: "Failed checks, newest first: which contract clause (invariant, postcondition, step expectation) an agent's turn or live state violated, with the reason and evidence_seq (the events.seq of the evidence; query_events with after_seq=evidence_seq-1 shows it). Invariants are checked as each step is ingested.",
			schema: objSchema(nil, map[string]any{
				"agent_id": strProp("only this agent"),
				"turn_id":  strProp("only this turn"),
				"since":    strProp("RFC 3339 time; checks at or after it"),
				"limit":    intProp("max results (default 50)", 1, 500),
			}),
			handler: func(ctx context.Context, _ *mcpCall, args json.RawMessage) (any, error) {
				if s.Events == nil {
					return nil, fmt.Errorf("the event log is disabled on this head")
				}
				var a struct {
					AgentID string `json:"agent_id"`
					TurnID  string `json:"turn_id"`
					Since   string `json:"since"`
					Limit   int    `json:"limit"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				q := CheckQuery{Result: ResultFail, AgentID: a.AgentID, TurnID: a.TurnID, Limit: a.Limit}
				if q.Limit <= 0 {
					q.Limit = 50
				}
				if a.Since != "" {
					t, err := time.Parse(time.RFC3339Nano, a.Since)
					if err != nil {
						return nil, fmt.Errorf("invalid since %q: use RFC 3339", a.Since)
					}
					q.Since = t
				}
				checks, err := s.Events.ListChecks(ctx, q)
				if err != nil {
					return nil, err
				}
				return map[string]any{"violations": checks}, nil
			},
		},
		{
			name: "set_contract", title: "Set contract", write: true,
			description: "Add a human-authored contract clause that Loom's deterministic checker evaluates against agents' recorded effects and read-only probes. Human contracts are never overwritten by the stenographer. " + scopeHelp + " " + clauseHelp,
			schema: objSchema([]string{"scope", "kind"}, map[string]any{
				"scope":     map[string]any{"type": "string", "enum": []string{ScopeStep, ScopeTurn, ScopeAgent, ScopeSite, ScopeGlobal}},
				"scope_ref": strProp("step_id, turn_id, agent_id or site id; empty for global"),
				"kind":      map[string]any{"type": "string", "enum": []string{KindInput, KindOutput, KindPre, KindPost, KindInvariant, KindError, KindExpects}},
				"text":      strProp("one-line human-readable statement (required when there is no clause)"),
				"clause":    clauseProp("optional clause object, e.g. {\"no_command\": \"git push --force\"}; omit for a descriptive item"),
				"note":      strProp("optional short explanation"),
			}),
			handler: func(ctx context.Context, call *mcpCall, args json.RawMessage) (any, error) {
				if s.Events == nil {
					return nil, fmt.Errorf("the event log is disabled on this head")
				}
				var in ContractInput
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				if err := s.checkContractSite(in); err != nil {
					return nil, err
				}
				c, err := s.Events.CreateContract(ctx, in, mcpAuthor(call))
				if err != nil {
					return nil, err
				}
				s.NotifyNotes()
				return map[string]any{"contract": c, "checks": s.contractChecks(ctx, c.ID)}, nil
			},
		},
		{
			name: "review_contract", title: "Review contract", write: true,
			description: "Accept, reject or edit a contract (typically one the stenographer inferred). Reviewed contracts are never replaced by later stenographer passes; rejected ones are no longer checked. Inferred invariants are only enforced once accepted. edit replaces the clause (same scope and kind; null makes it descriptive), the text and/or the note. " + clauseHelp,
			schema: objSchema([]string{"contract_id", "action"}, map[string]any{
				"contract_id": strProp("contract id (c-...)"),
				"action":      map[string]any{"type": "string", "enum": []string{ReviewAccept, ReviewReject, ReviewEdit}},
				"clause":      map[string]any{"type": []string{"object", "null"}, "description": "new clause for edit (null makes the contract descriptive)"},
				"text":        strProp("new statement for edit"),
				"note":        strProp("new note for edit"),
			}),
			handler: func(ctx context.Context, call *mcpCall, args json.RawMessage) (any, error) {
				if s.Events == nil {
					return nil, fmt.Errorf("the event log is disabled on this head")
				}
				var a struct {
					ContractID string          `json:"contract_id"`
					Action     string          `json:"action"`
					Clause     json.RawMessage `json:"clause"`
					Text       *string         `json:"text"`
					Note       *string         `json:"note"`
				}
				if err := decodeArgs(args, &a); err != nil {
					return nil, err
				}
				c, err := s.Events.ReviewContractEdit(ctx, a.ContractID, a.Action, ContractEdit{Clause: a.Clause, Text: a.Text, Note: a.Note}, mcpAuthor(call))
				if err != nil {
					if errors.Is(err, ErrNotFound) {
						return nil, fmt.Errorf("no contract %q", a.ContractID)
					}
					return nil, err
				}
				s.NotifyNotes()
				return map[string]any{"contract": c, "checks": s.contractChecks(ctx, c.ID)}, nil
			},
		},
	}
}
