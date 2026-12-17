# Spec: agent trajectories, the stenographer, and design-by-contract records

Status: **implemented** (steps 1–8; see "Implementation corrections" at the end; user guide: [trajectories.md](trajectories.md)). Branch `feat/notes-cwd-mcp`, building on
[notes-mcp-spec.md](notes-mcp-spec.md) and [mcp.md](mcp.md).

## Goal

Help the human understand what each agent did, as a thread of execution: what
it was asked, which steps it took, which artifacts it produced and when, and
whether each step did what it was supposed to without breaking anything. All of
this should be queryable quickly from the web UI and over MCP.

Loom stays an **out-of-band observer**. It reads transcripts and runs read-only
probes. It never asks agents to plan, report or summarize in-band, because that
takes their time and tokens away from the task.

Not in scope: coordinating agents (a kanban board the agents use, as in
Gastown/beads), and PR- or document-level tracking (GitHub Noodles). Loom tracks
operational state changes at a lower, engineering level. It links to the
code-level view through commit SHAs.

## Architecture

```
 site (ssh, read-only)                         Loom head
 ─────────────────────                         ─────────
 ~/.claude/projects/…/<s>.jsonl ─┐  tail from   ┌─────────────┐  deterministic   ┌──────────┐
 ~/.codex/sessions/…/rollout-*  ─┴─ offset ───▶ │ raw spool   │ ───────────────▶ │ runs     │
                                    (scan loop) │ data/raw/…  │  parser (Go)     │ turns    │
                                                └─────┬───────┘                  │ steps    │
                                                      │ every N steps / T time   │ effects  │
                                                      ▼                          └────┬─────┘
                                                ┌─────────────┐  contracts            │
                                                │ stenographer│ ──────────────▶ contracts
                                                │ (vLLM, LLM) │                       │
                                                └─────────────┘                       ▼
 probes (ssh exec, read-only, allowlisted) ◀──────────────────────────────────  checker ──▶ checks
                                                                       (deterministic) │
                                                         events (seq = global order) ◀─┘
```

There are three layers, each with one job:

1. **Ingest + parse (deterministic, no LLM).** Turns, steps and effects are
   built from transcript fields as soon as the bytes arrive. Timelines and
   artifacts work even when the stenographer is down.
2. **Stenographer (LLM, batched, budgeted).** Infers the *contract* of each step
   and turn: intent, expected output, preconditions, postconditions, relevant
   invariants. It writes them as structured records. It **never** decides
   pass/fail.
3. **Checker (deterministic).** Evaluates contract clauses against the recorded
   effects and live probes. It produces `pass`/`fail`/`unknown` with the `seq`
   of the evidence.

## 1. Ingest

### Pane identity and pane → transcript mapping

Checked on the live hosts (tmux 3.4, Claude Code 2.1.323, codex 0.178):

- **Pane identity.** tmux exports `TMUX_PANE=%N` and
  `TMUX=<socket>,<server_pid>,<session_idx>` into every process in a pane.
  `#{pane_index}` is only a position within its window and is renumbered when
  panes move, so it is not used. A pane id `%N` is unique within one tmux
  server but restarts from `%0` when the server restarts. Loom's pane key is
  therefore **(site, socket, server_pid, pane_id)**, which discovery gets from
  `#{pid}` along with `#{pane_id}`. This comes from a separate `SRV|%N|#{pid}` discovery record. Agent processes are found by walking down
  from `#{pane_pid}` and confirmed by `TMUX_PANE` in `/proc/<pid>/environ`.
  That check also skips other users' processes, whose environ is unreadable.
  `agent_id` (the Notes node) stays session-level so existing notes keep their
  links; the pane key is stored alongside it.

| Agent | Mapping | Confidence |
|---|---|---|
| Claude Code | agent pid → `~/.claude/sessions/<pid>.json` (`sessionId`, `cwd`, `procStart`) → `~/.claude/projects/<cwd with every non-alphanumeric character → ->/<sessionId>.jsonl` (falls back to `~/.claude/projects/*/<sessionId>.jsonl`). `procStart` is compared with field 22 of `/proc/<pid>/stat` so a reused pid is never matched. | **exact** |
| Codex | Codex does not keep its rollout open (verified). Read-only query of `~/.codex/state_5.sqlite` `threads` (`id`, `rollout_path`, `cwd`, `updated_at`, `title`, `first_user_message`, `git_sha`, `git_branch`), restricted to threads with an active `~/.codex/thread-writer-locks/<id>.lock`, `cwd` = the pane's cwd, and `updated_at` ≥ the agent process start time. | exact when one thread matches, otherwise `ambiguous` (shown, not guessed) |

Ambiguous or unmapped panes get **no** run. They are logged as `transcript_mapping` events (one per change). A transcript claimed by two panes is ambiguous for both. A run (`runs` row) is one transcript file. When an agent starts a new session in
the same pane, a new run is linked to the same `agent_id`. Codex's `title` and
`first_user_message` are passed to the stenographer as native hints, the same
way Claude Code's `ai-title` records are.

### Incremental tail

On each scan (default every 10s), one SSH command per site, a read-only `python3 -I` script that does mapping and tailing together (so **sites need python3**), runs for all tracked
transcripts. It prints each file's size, inode and up to `LOOM_INGEST_MAX_BYTES`
(default 2 MB) starting at the stored offset. The offset only advances to the last
complete line. If the inode changed or the size shrank, the file was rotated or
truncated: Loom starts a new run and reads it from byte 0.

### Raw spool (your decision 2)

- Raw lines are appended exactly as received to
  `$LOOM_DATA_DIR/raw/<site>/<run>.jsonl` (mode 0600).
- Each run has two watermarks, both byte offsets into the spool:
  `parsed_to` (deterministic parse) and `transcribed_to` (the stenographer
  committed records for everything before it).
- Once the stenographer and checker have finished a range, its bytes are
  **discarded**. The spool is compacted by rewriting the remaining tail, and an
  event `raw_discarded {from,to}` is logged.
- Safety cap: `LOOM_RAW_MAX_MB` per run (default 256). If the stenographer
  falls that far behind, the oldest parsed-but-untranscribed bytes are dropped
  and logged as `raw_dropped`. The deterministic records still exist; only the
  contract inference is lost for that range.

### Deterministic parse (field mapping)

| Record | Claude Code source | Codex source |
|---|---|---|
| turn start | `user` record that is a prompt (not a tool_result), with `promptId`, `timestamp`, `cwd`, `gitBranch`, `permissionMode` | `event_msg/task_started` + `turn_context` |
| turn end | assistant `stop_reason: end_turn` with no pending tool call, the next prompt, or an interruption (`interrupted` → outcome `interrupted`). Sidechain, `isMeta` and slash-command output records are skipped. | `task_complete` (with an error → `aborted`) / `turn_aborted` |
| prompt source | terminal by default, `mcp` if it matches a logged `send`/`ask` | same |
| step | assistant `tool_use` {name, input} paired with `tool_result` / `toolUseResult` by id: `is_error`, `code`, `durationMs`, `interrupted` | `custom_tool_call` / `function_call` + matching `*_output` |
| effects | Write/Edit/MultiEdit → `file_write`/`file_edit` (path). Bash → `exec` (command, exit code), with `git commit`/`git push` parsed into `git_commit` (SHA from output)/`git_push`. WebFetch → `fetch`. | `exec` command text → same classifier. `apply_patch` → `file_edit` per path. |
| summary hint | the turn's final assistant text block; `ai-title` records (native, free) | final `message` of the turn |
| native recap | any scaffold-native summary record found in the transcript (e.g. Claude Code `ai-title`, or a recap if the scaffold writes one) is passed to the stenographer as a hint | — |

File, fetch and git effects are recorded only when their step succeeded. `exec` effects are always recorded, with the exit code.

Only clipped fields are stored on the head: prompt ≤ 4 KB; command ≤ 1 KB;
summary ≤ 4 KB; error ≤ 1 KB, keeping the start and end. File contents and full
tool outputs are never stored outside the raw spool. Secret-looking strings (key
patterns, `Authorization:`, `*_TOKEN=`, private-key blocks) are redacted before
anything is written to SQLite or sent to the stenographer
(`LOOM_REDACT=true`).

Each turn, step and effect also appends an `events` row (kinds `turn_start`,
`turn_end`, `step`, `artifact`). `seq` stays the single global order across
agents and sites.

## 2. Stenographer

### Configuration

| Variable | Default | Meaning |
|---|---|---|
| `LOOM_STENOGRAPHER_HOST` | — (disabled) | OpenAI-compatible base URL (e.g. `https://…/v1`), used as the model endpoint |
| `LOOM_STENOGRAPHER_KEY` | — | API key, sent as `Authorization: Bearer …` |
| `LOOM_STENOGRAPHER_BACKEND` | `codex` | `codex`: run `codex exec` (see below). `chat`: call `POST {HOST}/chat/completions` directly. |
| `LOOM_STENOGRAPHER_WEBSOCKET` | `true` | codex backend: use the Responses WebSocket (`wss`); `false` uses HTTP |
| `LOOM_STENOGRAPHER_MODEL` | `gpt-6-sol` | model name. Verified on the configured endpoint, which also serves Claude models. |
| `LOOM_STENOGRAPHER_EVERY` | `1h` | **hourly**: each agent with untranscribed steps is transcribed once per interval |
| `LOOM_STENOGRAPHER_EVERY_STEPS` | `0` (off) | optional extra trigger: transcribe as soon as an agent has ≥ N untranscribed steps |
| `LOOM_STENOGRAPHER_MAX_INPUT_TOKENS` | `24000` | per request (estimated as bytes ÷ 3.5). Larger windows are split at turn boundaries. |
| `LOOM_STENOGRAPHER_CONCURRENCY` | `2` | requests in flight per batch |
| `LOOM_STENOGRAPHER_DAILY_TOKENS` | `2000000` | hard daily budget, counted from the backend's reported usage. When it's reached, batches wait until the next UTC day and the status shows `budget_exhausted`. |

Nothing is sent when no agent has new steps. A batch is all agents due in that
hour, sent under the concurrency limit.

**`codex` backend (quick-test default, as requested).** It runs the pinned
codex CLI from the image:

```
codex exec --ephemeral --skip-git-repo-check --sandbox read-only \
  -c model_provider=steno -c model_providers.steno.base_url=$LOOM_STENOGRAPHER_HOST \
  -c model_providers.steno.env_key=LOOM_STENOGRAPHER_KEY \
  -c model_providers.steno.wire_api=responses \
  -c model_providers.steno.supports_websockets=$LOOM_STENOGRAPHER_WEBSOCKET \
  --model $LOOM_STENOGRAPHER_MODEL --output-schema <schema> -o <out.json> <prompt>
```

- It runs with a private `CODEX_HOME`, so it never touches the Notes chat's
  Codex config.
- **Transport: WebSocket** (`LOOM_STENOGRAPHER_WEBSOCKET=true`, the
  default) now that the Tailscale Funnel endpoint accepts `wss` (handshake
  returns `101`). Measured with the same request: about **1.0s over WebSocket
  vs 2.0s over HTTP**, with identical tokens. Set it to `false` to fall back
  to HTTP Responses.
- The provider must be **custom** (`model_provider=steno`). Codex's built-in
  `openai` provider still fails to open the WebSocket against this endpoint,
  whether it gets `OPENAI_BASE_URL` or `-c openai_base_url=…`, while the
  same URL and key work through a custom provider. So plain
  `OPENAI_BASE_URL` / `OPENAI_API_KEY` is not used.
- **Cost:** codex adds about **10k tokens of agent overhead per call** (a
  one-line classification used 10,331). Hourly per-agent batching spreads that
  cost; the daily budget counts codex's reported "tokens used".

**`chat` backend.** `POST {HOST}/chat/completions` with
`response_format: {type: json_schema, strict: true}`. Verified on the
endpoint with `gpt-6-sol` and `claude-haiku-4-5`; the same classification cost
about 100–300 tokens. Recommended once the quick test is done.

### Avoiding hindsight contracts

If the model sees a step's result, it writes postconditions that just describe
what happened, and every check passes. So each request is **blind to
outcomes**:

- **Input to the model:** turn prompt, observed preconditions (cwd, branch,
  permission mode), native summary hints, and for each step the tool name plus
  clipped input (command, file path, URL). It also gets the previous turn's
  contract for continuity, and the active human-authored invariants.
- **Withheld:** tool results, exit codes, outputs, the agent's final message.
- **Output (JSON schema enforced): classical design-by-contract records**,
  the same structure at turn level and at step level:

```json
{
  "turns": [ {
    "turn_id": "…",
    "contract": <Contract>,
    "steps": [ {"step_id": "…", "contract": <Contract>} ]
  } ]
}
Contract = {
  "inputs":         [Item],  // what it consumes: files/paths read, arguments, env, services
  "outputs":        [Item],  // what it should produce: artifacts, files, commits, exit status
  "preconditions":  [Item],  // must hold before (e.g. branch, file exists)
  "postconditions": [Item],  // must hold after
  "invariants":     [Item],  // must hold throughout (writes under cwd, no force-push)
  "errors":         [Item]   // anticipated error conditions and how they should surface
}
Item = {"text": "<one-line statement>", "clause": "<one clause as JSON object text>" | null}
```

  `text` is always required. `clause` is optional and only from the clause
  vocabulary below; an item with a clause is checked, an item without one is
  descriptive (stored and returned, never checked). In strict structured
  output the clause travels as a JSON *string* (one-key objects of varying
  shape cannot be expressed in strict mode); Loom parses and validates it.
  Fields map to contract kinds `input`, `output`, `pre`, `post`,
  `invariant`, `error`. There is no LLM goal, intent or category: a turn's
  display title is deterministic (first line of the prompt, else the native
  session title).

Because results are withheld, requests are also much smaller, often 5–10×
fewer tokens than the raw trajectory.

The outcome narrative ("what actually happened") is assembled deterministically
from effects and checks plus the agent's own final message. It doesn't cost an
extra LLM call.

### Clause vocabulary (shared by stenographer, humans and the checker)

Clauses are small JSON predicates, not a general DSL. Unknown kinds are rejected
when written.

| Clause | Checked against |
|---|---|
| `{"file_written": "<path or glob>"}` / `{"file_unchanged": …}` | effects |
| `{"writes_within": "<dir>"}` (`$cwd` allowed) | effects |
| `{"command_ran": "<substring>"}` / `{"command_succeeds": "<substring>"}` | step exit codes |
| `{"no_command": "<substring or /regex/>"}` | effects (invariant) |
| `{"min_effects": {"git_commit": 1}}` / `{"max_effects": {"git_push": 0}}` | effects |
| `{"branch_is": "main"}` | turn preconditions (recorded) |
| `{"probe": {...}}` | live probe, see below |

Which clauses each contract kind may carry (an item may always have no
clause):

| Kind | Scopes | Clauses |
|---|---|---|
| `input` | turn, step | `branch_is` (checked against state recorded at turn start) |
| `pre` | turn, step | `branch_is` |
| `output` | turn, step | any but `branch_is`; judged like a postcondition |
| `post` | turn, step, and standing agent/site/global | any but `branch_is` |
| `invariant` | turn, step, agent, site, global | `file_unchanged`, `writes_within`, `no_command`, `max_effects`; `probe` only at agent/site/global |
| `error` | turn, step | any but `branch_is` and `probe`; judged like a postcondition at the end of the turn/step |
| `expects` (legacy) | step | like `post` |

The stenographer may only emit clauses from this list. If it emits a malformed
clause, that clause is dropped and counted in the job's `rejected_clauses`.

### Records and authority

Every record the stenographer writes or touches carries **`transcribed_at`**
(UTC timestamp), `steno_job_id`, `backend` and `model`. `turns.transcribed_at`
stays NULL until the turn has been transcribed, so "what hasn't been
transcribed yet" is an indexed query.

`contracts` rows carry `author` (`stenographer` + model + prompt version, or
`human:<who>`) and `status` (`inferred` | `accepted` | `rejected` |
`edited`). Human edits and acceptances are never overwritten by a later
stenographer pass. Re-transcription only replaces rows that are still
`inferred`.

## 3. Checker and probes

**Checker.** It runs after each deterministic parse and after each stenographer
commit. For each clause it writes a `checks` row: `pass`/`fail`/`unknown`, the
`evidence_seq`, and a short reason. Invariants (`scope` = agent, site or
global; human-authored or accepted) are checked on every new step as it is
parsed, so violations appear within one scan, without waiting for the
stenographer. A `fail` appends an `events` row of kind `violation`.

**Probes (your decision 3).** These are read-only commands the head runs over a
separate SSH exec, never inside tmux. They don't touch the agent's session or
transcript. Only fixed, parameterized kinds are allowed; arguments are
validated and shell-quoted, and neither the stenographer nor a human can supply
raw shell.

| Probe | Command (sketch) |
|---|---|
| `{"file_exists": p}` / `{"file_sha256": [p, sha]}` | `test -e` / `sha256sum` |
| `{"port_listening": {"port": 8010, "addr": "127.0.0.1"}}` | `ss -ltnH` parsed on the head |
| `{"process_running": "<pattern>"}` | `pgrep -af` |
| `{"git_head": [repo, sha]}` / `{"git_clean": repo}` | `git -C … rev-parse HEAD` / `status --porcelain` |
| `{"http_ok": "http://127.0.0.1:…"}` | `curl -fsS -m 5 -o /dev/null` (loopback only) |

When probes run:

- **Postcondition probes** run once when a turn ends, and again the next time
  the checker runs if the result was `unknown`.
- **Invariant probes** run every `LOOM_PROBE_EVERY` (default 5m) per agent,
  with at most `LOOM_PROBE_CONCURRENCY` per site.
- **Preconditions** can only be checked against state recorded at turn start
  (from the transcript), because the head learns about a turn after it has
  begun. Live precondition probes are therefore not offered.

## 4. Storage (same `events.db`)

```
runs       (run_id, agent_id, pane_key, site_id, agent_kind, session_id, transcript_path, inode, "offset",
            skip_partial, spool_size, parse_state, title, updated,
            spool_parsed_to, spool_transcribed_to, mapping[exact|ambiguous], started, ended)
turns      (turn_id, run_id, seq_start, seq_end, started, ended, prompt, prompt_source,
            outcome[done|aborted|interrupted|running], summary, cwd, git_branch,
            permission_mode, transcribed_at, steno_job_id)
steps      (step_id, turn_id, seq, ts, tool, target, input_clip, ok, exit_code,
            duration_ms, error_clip)
effects    (effect_id, step_id, seq, ts, kind, target, basename, detail)
contracts  (contract_id, scope[step|turn|agent|site|global], scope_ref, turn_id,
            kind[input|output|pre|post|invariant|error|expects], text, clause JSON or '' (descriptive), note, author, backend, model, prompt_version, status, created, updated,
            transcribed_at, steno_job_id)
checks     (check_id, contract_id, turn_id, step_id, result, evidence_seq, reason, checked_at)
steno_jobs (job_id, agent_id, turn_from, turn_to, backend, model, status, tokens_in,
            tokens_out, latency_ms, rejected_clauses, error, created, finished)
```

Indexes:

- `effects(kind, basename, seq)` and `effects(target)`
- `steps(turn_id)`
- `turns(run_id, started)`
- `checks(result, checked_at)`
- `contracts(scope, scope_ref, status)`
- `turns(transcribed_at)`

Each turn's goal and summary also goes into the FTS index so it can be found by
text.

## 5. Interfaces

**MCP read tools (new):**

| Tool | Returns |
|---|---|
| `agent_timeline` | turns of an agent (or all) in a time/seq range: goal, outcome, artifact count, check summary |
| `get_turn` | one turn: prompt, steps with intents, effects, contracts, checks with evidence |
| `list_artifacts` | effects filtered by kind, path or glob, agent, time. Answers "who last touched serve.sh". |
| `list_violations` | failed checks, newest first |
| `steno_status` | last batch, backlog per agent, tokens used today vs budget, errors |
| `run_probe` | run one allowlisted probe now. Read-only, so it is available when `MCP_READONLY=true`. |

`query_events_sql` can query all the new tables.

**MCP write tools** (with `MCP_READONLY=false`): `set_contract` (human clause on
a turn, agent, site or global scope), `review_contract` (accept, reject or edit
an inferred clause), and `transcribe_now` (trigger a stenographer pass for an
agent, still within the budget).

**Web UI:**

- **Side pane "Thread" tab:** one card per turn (prompt → steps with intents →
  artifacts → ✓/✗/? per clause). Inferred clauses have accept/reject/edit
  controls.
- **New "Timeline" tab:** one lane per agent; marks for turns, artifacts and
  violations; brushing selects a time range; clicking opens the turn.
- **Status line:** stenographer backlog and today's token use.

**HTTP:**

- `GET /api/v1/turns`, `/api/v1/turns/{id}`, `/api/v1/artifacts`, `/api/v1/checks`
- `POST /api/v1/contracts`, `PATCH /api/v1/contracts/{id}`
- `GET /api/v1/steno/status`, `POST /api/v1/probes`

## Tests

- **Parser:** golden fixtures (redacted, synthetic) for Claude Code and Codex.
  Cover turn segmentation, tool_use/result pairing, interrupted and aborted
  turns, `git commit` SHA extraction, `apply_patch` paths, and a partial last
  line.
- **Tail:** offset advancement, truncation and rotation → new run, the 2 MB cap.
- **Spool:** discard after transcription, the cap → `raw_dropped`, survival
  across restarts.
- **Stenographer:** fake OpenAI-compatible server that checks the request
  carries no tool results (blind-to-outcome); `response_format` modes; schema
  violations and malformed clauses rejected; triggers (N steps, T time, nothing
  new → no request); daily budget stop; human-accepted clauses untouched by
  re-runs.
- **Checker:** each clause kind pass/fail/unknown, with evidence seq.
  Invariants are checked on parse, before any stenographer pass.
- **Probes:** allowlist only, argument validation and quoting, `ss` parsing.
  The command runs over SSH exec, not tmux.
- **End to end:** a real vLLM endpoint against the three live agents. Check one
  transcribed turn on 40003 in the Thread view and through `get_turn`.

## Work breakdown

1. Transcript discovery and mapping, incremental tail, raw spool (no
   discarding yet).
2. Deterministic parser → runs, turns, steps, effects, events. Redaction.
3. Checker plus human contracts (API, MCP `set_contract`) and invariant
   checks on parse.
4. Probes (allowlist, scheduler, `run_probe`).
5. Stenographer client: triggers, blind request building, structured output,
   budget, `steno_jobs`. Spool discarding after transcription.
6. MCP read tools and HTTP endpoints for turns, artifacts, violations and
   status.
7. UI: Thread tab with review controls, Timeline tab, status line.
8. Docs plus an end-to-end run against a real vLLM endpoint.

## Decisions (from review)

1. **Stenographer for the quick test:** `codex exec` against
   `LOOM_STENOGRAPHER_HOST` / `LOOM_STENOGRAPHER_KEY` through an explicit
   custom provider over the Responses **WebSocket** (verified; about 2× faster
   than HTTP). The `chat` backend is available as the
   cheaper option.
2. **Cadence:** hourly by default (step trigger optional, off). Each
   transcribed record stores `transcribed_at` plus the job, backend and model.
3. **Pane identity:** `TMUX_PANE` and the tmux server pid, not
   `pane_index`. Claude Code is mapped exactly through
   `~/.claude/sessions/<pid>.json`. Codex is mapped through its state DB and
   writer locks, and is `ambiguous` only when two active threads share a cwd.

## Implementation corrections (steps 1–2)

Found while implementing; the sections above already reflect them.

1. **Sites need `python3`.** Mapping and tailing run as one read-only
   `python3 -I` script per site per scan. It reads /proc, Claude's sessions
   JSON, transcripts and Codex's locks, and opens `state_5.sqlite` with
   `mode=ro`. A host without python3 is not ingested.
2. **Claude project directory names** replace *every* non-alphanumeric
   character with `-` (for example `_` too), not only `/`. If that file is
   missing, the session id is looked up across all project directories.
3. **No guessing:** ambiguous or unmapped panes get no run and are logged as
   `transcript_mapping` events. In the live test, 40002's Codex had a writer
   lock but no thread row or rollout yet, so it was unmapped. That is expected
   until the first turn is written.
4. **Pane key** = `site|socket|server_pid|%N`. The tmux server pid comes from a
   new `SRV` discovery record. IDs: turns are `<run>:t<n>`; steps are
   `<run>:<call_id>`.
5. **Extra `runs` columns:** `session_id`, `title`, `spool_size` (used to cut
   a torn append back after a crash), `skip_partial`, `parse_state` (redacted
   parser state, so a restart resumes mid-turn) and `updated`. `offset` is a
   keyword and must be quoted in SQL.
6. **The read cap** (`LOOM_INGEST_MAX_BYTES`) applies per transcript per scan,
   not per site.
7. **Effects only on success** for file, fetch and git effects. `exec` is
   always recorded with its exit code.
8. **Codex details:** `permission_mode` = `approval_policy/sandbox type`;
   `task_complete` with an error → `aborted`; web `open_page` → `fetch`.
   The state DB's `git_sha` / `git_branch` are not stored yet.
9. **Events share the transaction:** turn, step and effect rows and their
   `events` rows (source `transcript`) are written in one transaction, and
   each row stores its `seq`.
10. **Not yet built:** steno_jobs (step 5), spool
    discarding and `LOOM_RAW_MAX_MB`, and a separate FTS index for turns.
    Prompts and summaries are already searchable through the events FTS.
    Mapping runs on every scan, with no "only on pane change" optimisation.

## Implementation corrections (step 3: checker and human contracts)

1. **Scope × kind.** `step` takes `expects`; `turn` takes `pre`/`post`;
   `agent`/`site`/`global` take `invariant` or `post`. An agent/site/global
   `post` is a *standing postcondition*: it is checked on every matching turn.
   Standing contracts only judge turns that end after them in head order
   (`contracts.created_seq` vs `turns.seq_end`), never history.
2. **Clause × kind.** `pre` may only use `branch_is`. `branch_is` is only a
   precondition. Invariants may use `file_unchanged`, `writes_within`,
   `no_command`, `max_effects` and `probe`; "must happen" clauses are refused
   there. Every clause is a one-key object; unknown kinds, extra keys, bad
   regexes/globs, unknown effect kinds and invalid probe arguments are
   rejected on write (HTTP 400, MCP tool error; the stenographer counts them in
   `rejected`).
3. **Clause semantics.** Paths: a glob without `/` matches the file name; a
   relative glob and `$cwd` resolve against the turn's cwd; `**` crosses
   directories; a trailing `/` means anything below. `writes_within` and the
   file clauses look at `file_write`/`file_edit` effects only (shell redirects
   are not tracked). Command substrings are matched with whitespace collapsed;
   `/regex/` is RE2. `command_succeeds` judges the *last* matching command.
   While a turn runs, "must happen" clauses are `unknown` until satisfied;
   "must not happen" clauses are `unknown` for post/expects and `pass` (so far)
   for invariants. `evidence_seq` is the matching effect's seq, or the turn's
   `seq_end` (or `seq_start` for `branch_is`) when the evidence is an absence.
4. **One checks row per (contract, agent, turn)** (unique index). Invariants
   and standing posts get one row per turn; invariant probes one row per agent
   with `turn_id = ''`. A row is only rewritten when result, evidence or
   reason change, so `checked_at` is when the current result was reached.
   Extra columns: `agent_id`, `site_id`, `detail` (JSON, probe output),
   `attempts` (probe retries).
5. **Invariants run inside the ingest transaction** after each parse (under a
   SAVEPOINT, so a checker error is logged and never blocks ingest). A change
   to `fail` appends a `violation` event (source `checker`, attrs
   `contract_id`, `check_id`, `turn_id`, `step_id`, `evidence_seq`, `clause`).
   Creating or reviewing a contract logs a `contract` event and checks it
   immediately (its turn, or the matching agents' running turns).
6. **Authority.** Human contracts: `author = human:<who>` (`human:mcp:<client>`
   over MCP), `status = accepted`, stenographer columns NULL. Reviews set
   `status` and `reviewed_by`; edit keeps scope/kind, replaces clause/note and
   re-checks; reject deletes the contract's checks and stops checking it.
   Inferred invariants are not enforced until accepted (or edited).
   `contracts.turn_id` records the turn a contract belongs to or was inferred
   from. The stenographer's write path is `EventLog.ReplaceInferred(turn,
   meta, author, clauses)`: it deletes only that turn's `inferred` rows,
   skips new clauses equal to any reviewed/human/rejected one (so a rejected
   clause never returns), stores `backend/model/prompt_version/
   transcribed_at/steno_job_id`, and re-checks the turn.
7. **Extra endpoints:** `GET /api/v1/contracts` (filters scope, scope_ref,
   turn_id, kind, status) and `GET /api/v1/contracts/{id}`. `PATCH` takes
   `{"action": "accept|reject|edit", "clause"?, "note"?, "by"?}`.
   `GET /api/v1/checks` filters `result`, `agent_id`, `turn_id`,
   `contract_id`, `since` (on `checked_at`), `limit`, newest first.

## Implementation corrections (step 4: probes)

1. **Commands** (paths resolved to absolute, then shell-quoted; nothing else
   is interpolated): `test -e P`; `sha256sum -- P` only for files ≤ 256 MiB
   (larger → `unknown`), missing → `fail`; `ss -ltnH || ss -ltn` parsed on
   the head (a wildcard listener `0.0.0.0`/`*`/`[::]` satisfies any `addr`);
   `pgrep -af -- PAT` (lines containing the batch marker are dropped, because
   the probing shell's own command line contains the pattern);
   `git -C R rev-parse HEAD` (sha is a prefix match, 7–40 hex);
   `GIT_OPTIONAL_LOCKS=0 git -C R status --porcelain` (so status never
   rewrites the index); `curl -q -fsS -m 5 -o /dev/null -w '%{http_code}'
   --noproxy '*' --proto =http,https URL` (no curlrc, proxy or redirects).
   `file_sha256` and `git_head` without a sha just report the value (`pass`).
2. **Validation.** Paths: absolute, relative to the agent's cwd, or `$cwd/…`;
   no `~`, other variables or control characters. `http_ok` hosts must be
   exactly `127.0.0.1`, `localhost` or `[::1]`, http(s), no credentials.
   `addr` must be an IP literal. `process_running` must compile as a POSIX ERE.
3. **Results.** Exit 126/127 (tool missing), ssh errors and unfinished
   batches are `unknown`. `git` exit 128 (not a repository) is `fail`. Each
   probe run that sets a new result writes a `probe` event (source `probe`),
   whose seq is the check's `evidence_seq`; an unchanged invariant result
   keeps its evidence and only refreshes `checked_at`. Probe output is clipped
   to 1 KB and redacted and stored in `checks.detail`.
4. **Scheduling.** A scheduler pass runs every 15s. Postcondition probe checks
   (turn, step and standing `post`) are created `unknown` by the checker and
   run on the first pass after the turn ended; while `unknown` they are
   retried at most every minute, up to 5 attempts (`checks.attempts`).
   Invariant probes run per live agent when their last check is older than
   `LOOM_PROBE_EVERY` (default 5m), with the agent's live pane cwd. All due
   probes of one site go into one SSH command (identical commands are run
   once); at most `LOOM_PROBE_CONCURRENCY` (default 2) probe commands run per
   site, including on-demand ones. `LOOM_PROBES=false` disables probes.
5. **On demand.** `POST /api/v1/probes` and MCP `run_probe` take
   `{"agent_id", "pane_id"?, "probe"}`, `{"site_id", "probe"}` (absolute paths
   only), or `{"contract_id", "agent_id"?, "turn_id"?}` to re-run a probe
   contract and update its check. Ad-hoc runs are logged as `probe` events but
   are not checks.

## Implementation corrections (step 5: stenographer)

1. **Requests come from SQLite, not the raw spool.** The parsed rows already
   hold everything a blind request may contain (prompt, cwd, branch,
   permission mode, run title, each step's tool, target and clipped input).
   Queries never select `steps.ok/exit_code/duration_ms/error_clip` or
   `turns.summary`. Consequence: the `LOOM_RAW_MAX_MB` cap (`raw_dropped`)
   loses no contract inference.
2. **What is sent.** Only *finished* turns (outcome not `running`, or the run
   ended) with `transcribed_at IS NULL`, oldest first, per agent. One request
   (a *window*) carries as many consecutive turns as fit
   `LOOM_STENOGRAPHER_MAX_INPUT_TOKENS` (system prompt + JSON payload, bytes ÷
   3.5); windows split at turn boundaries, and a single oversized turn is sent
   with its later steps omitted (`steps_omitted`). At most 6 windows per agent
   per pass; the rest waits for the next pass. The payload has `agent`,
   `active_human_contracts` (accepted/edited `invariant` and standing `post`
   contracts of global, the agent's site and the agent), `previous_turn`
   (last transcribed turn's prompt and its post/output items) and `turns` (turn_id,
   started, prompt, prompt_source if not terminal, `observed_preconditions`,
   `native_hints.session_title` = Claude `ai-title` / Codex thread title, and
   steps). Everything is redacted again before sending.
3. **Output schema: classical DbC (changed during step 5 at the user's
   request).** The original turn `goal`/`category`/`pre`/`post`, step
   `intent`/`expects` and `invariants_suggested` were replaced by one
   six-field contract (`inputs`, `outputs`, `preconditions`,
   `postconditions`, `invariants`, `errors`) per turn and per step, each item
   `{text, clause|null}` (see "Avoiding hindsight contracts"). Clause values
   are JSON object *text* because strict structured output cannot express
   one-key objects of varying shape. A reply that is not JSON, misses a field
   (including an item's `clause` key), has an extra field or a wrong type fails
   the job (nothing written; tokens still counted). A clause string that is not
   a JSON object, an unknown or malformed clause, or a clause the kind does not
   allow is counted in `steno_jobs.rejected_clauses` and the item is kept as a
   descriptive one (its text survives). Items for step ids not in that turn
   are rejected. Turns the model leaves out are still marked transcribed (no
   contracts; the job's `error` says how many) so they are not re-sent every
   hour.
4. **Kinds and writes.** New contract kinds `input`, `output`, `error` (plus
   `pre`, `post`, `invariant`; `expects` stays for existing step contracts).
   Turn and step scopes accept all six, for humans too (`POST
   /api/v1/contracts`, `set_contract`); agent/site/global keep `invariant` and
   `post`. `contracts.text` (new column) holds the statement; `clause` is ''
   for a descriptive item, which the checker skips (no checks row; the
   interfaces show it as `n/a`). `PATCH` and `review_contract` also take
   `text`, and `clause: null` makes a contract descriptive. One transaction
   per window: per turn `ReplaceInferred` with the turn's and its steps'
   items. Stenographer invariants are stored at the turn/step scope they were
   written for (not agent scope as first planned), status `inferred`, not
   enforced until reviewed. Then `turns.transcribed_at`, `steno_job_id`, and
   one `transcribed` event per turn. Author `stenographer:<model>:steno-v1`.
   Dedup against reviewed/human/rejected rows uses (scope, ref, kind, clause),
   or the text for descriptive items.
5. **Triggers.** A scheduler tick every minute (or `EVERY` if shorter). An
   agent is due when `EVERY` has passed since its last pass (in memory; after a
   restart its newest `steno_jobs.created`; for an agent never transcribed, the
   stenographer's start, so a deployment does not fire every agent at once), or
   when `EVERY_STEPS` > 0 and its finished untranscribed turns hold at least
   that many steps. Running turns' steps do not count. Agents are transcribed
   in parallel, windows of one agent in order; `CONCURRENCY` bounds requests
   in flight across the head.
6. **Budget.** Usage is `sum(steno_jobs.tokens_total)` since UTC midnight
   (survives restarts). A window is not sent if usage ≥ budget or usage + its
   estimate (+10k for codex overhead) would exceed it; status is then
   `budget_exhausted` until the next UTC day.
7. **`steno_jobs`** also has `site_id`, `turns`, `steps`, `cause`
   (`schedule` | `transcribe_now`), `prompt_version`, `est_tokens`,
   `tokens_total`, `inserted`, `skipped`; status `running` | `done` | `error`.
8. **Backends.** `codex`: the verified command (custom provider `steno`,
   `base_url` TOML-quoted, `env_key=LOOM_STENOGRAPHER_KEY`, `wire_api=responses`,
   `supports_websockets=$LOOM_STENOGRAPHER_WEBSOCKET`) run in an empty temp
   working directory with a private temp `CODEX_HOME` (and `HOME`), removed
   after the call. Its environment is an allowlist (PATH, locale, CA and proxy
   variables) plus the key, so `LOOM_TOKEN` and other secrets are not
   inherited; the key is never on the command line. Prompts over 96 KiB go
   through stdin (`-`). Usage is parsed from codex's `tokens used` line.
   `chat`: `POST {HOST}/chat/completions`, `Authorization: Bearer`,
   `response_format: {type: json_schema, json_schema: {name: loom_stenographer,
   strict: true, schema}}`, usage from `usage`. The key and the host are
   redacted from every stored or logged error. If the codex binary is missing
   the stenographer is disabled with an error log; Loom keeps running.
9. **Spool discarding.** Each turn records `turns.spool_start` (logical spool
   offset of the line that started it). After a window commits, each touched
   run's `spool_transcribed_to` moves to the `spool_start` of its first
   untranscribed turn (or `spool_parsed_to`), and the spool is discarded up to
   there (`raw_discarded {run_id, from, to}`). Offsets stay logical: a
   compacted spool file starts with a fixed-size `#loom-spool base=<n>` header
   and is rewritten via a temp file + rename. The `LOOM_RAW_MAX_MB` cap (default
   256, `0` disables) is enforced after each ingest of a run: the oldest parsed
   bytes are dropped at a line boundary (`raw_dropped`).
10. **Interfaces.** `GET /api/v1/steno/status`, `POST /api/v1/steno/transcribe
    {"agent_id", "max_turns"?}` (waits for the jobs), MCP `steno_status`
    (read) and `transcribe_now` (write, `agent_id`, `max_turns`). The status
    never shows the host or key.

## Implementation corrections (step 6: interfaces for trajectories)

1. **Turn titles are deterministic**: the first line of the prompt (clipped to
   120 bytes), else the run's native session title (Claude `ai-title`, Codex
   thread title), which is also returned as `session_title`.
2. **`GET /api/v1/turns`** (`loom.turns.v1`) and MCP **`agent_timeline`**:
   filters `agent_id`, `site_id`, `run_id`, `outcome`, `since`/`until` (on
   `started`, RFC 3339), `after_seq`/`before_seq` (on `seq_start`),
   `untranscribed`, `limit` (50, max 500), `order` (`desc` default). Each turn:
   `turn_id, run_id, agent_id, site_id, agent_kind, title, session_title,
   prompt (≤300 B), prompt_source, outcome, started, ended, seq_start,
   seq_end, cwd, git_branch, steps, effects, artifacts (non-exec effects),
   contracts (not rejected), checks {pass, fail, unknown}, transcribed_at,
   steno_job_id`.
3. **`GET /api/v1/turns/{id}`** (`loom.turn.v1`) and MCP **`get_turn`**:
   `{turn: <summary, full prompt>, permission_mode, summary (the agent's
   final message, for humans only — never sent to the stenographer),
   prev_turn_id, next_turn_id, contract: <DbC>, steps: [{step_id, seq, ts,
   tool, target, input, ok, exit_code, duration_ms, error, effects: [...],
   contract: <DbC>}], standing: [<item>], checks {pass, fail, unknown},
   descriptive}`. `<DbC>` = `{inputs, outputs, preconditions,
   postconditions, invariants, errors[, expects]}` of items `{contract_id,
   scope, scope_ref, kind, text, clause|null, note, status, author, result,
   reason, evidence_seq, evidence {seq, ts, kind, text}, checked_at,
   detail}`. `result` is the check's `pass|fail|unknown`, `n/a` for a
   descriptive (clause-less) or rejected item, `pending_review` for an
   inferred invariant. `standing` = agent/site/global contracts that have a
   check on this turn.
4. **`GET /api/v1/artifacts`** (`loom.artifacts.v1`) and MCP
   **`list_artifacts`**: newest first by seq; filters `kind` (repeatable or
   comma-separated; MCP `kind`/`kinds`), `path`, `agent_id`, `site_id`,
   `turn_id`, `since`/`until` (on the effect's ts), `limit` (50, max 1000).
   `path` uses the clause path semantics (`matchPath`: no slash → file name,
   relative and `$cwd` → the turn's cwd, `**`, trailing `/`) after a SQL
   `GLOB` prefilter on the basename (at most 20,000 candidate rows); a path
   filter defaults to `file_write`/`file_edit`. Each artifact: `effect_id,
   seq, ts, kind, target, basename, detail, step_id, tool, turn_id,
   turn_title, run_id, agent_id, site_id, agent_kind, cwd`.
5. **New indexes** `effects(step_id)` and `effects(ts)`. `query_events_sql`
   documents all trajectory tables, including `steno_jobs` and the new
   columns.
6. **File modes.** `events.db`, `-wal` and `-shm` are created/chmodded
   `0600` on open (SQLite creates `-wal`/`-shm` with the database file's
   mode), like `notes.json`.
7. **Live check (2026-12-17, local head, real endpoint, claude agent on
   bmc-40003, two turns with 4 steps).** codex backend (local codex 0.172,
   WebSocket): one window of 2 turns, est. 2,210 input tokens, **15,580
   tokens used**, 26.6 s; 28 items stored (14 descriptive, the rest with
   clauses), 0 rejected; the 4 step `command_ran` outputs passed with
   evidence seqs; suggested `file_unchanged $cwd/**` invariants are
   `pending_review`; `transcribed_at` set; the run's whole 247 KB spool was
   discarded (`raw_discarded {0, 247137}`, header-only file left). chat
   backend: re-transcribed the short turn after a reviewer accepted one of its
   items: **2,409 tokens** (2,081 in / 328 out), 6.7 s; the accepted item was
   kept, the other inferred ones replaced. Neither the key nor the host
   appear in the database or logs. The production container's codex reports
   `codex-cli 0.172.0`.

## Implementation corrections (step 7: UI)

1. **Thread tab.** Only agent nodes get the Summary / Thread tabs; site
   nodes keep the summary. Thread shows five turns per page (`before_seq`
   paging on `seq_start`), one `GET /api/v1/turns/{id}` per card. Steps show
   their non-exec effects (an exec effect repeats the step's command) and
   their own contract, collapsed unless a check failed. The pane re-renders on
   the Notes SSE stream (contract writes call `NotifyNotes`), but never while
   an edit or add form is open; a card also refetches itself after a review.
2. **Review controls only on `inferred` items** (accept / reject / edit as
   ✓ ✗ ✎). Human, accepted, edited and rejected items are read-only in the
   UI (`review_contract` or `PATCH` still work). Edit always sends `text` and
   sends `clause` only when it changed; an empty clause field sends `null`
   (descriptive). Invalid JSON is caught in the browser; the head's `detail`
   is shown inline for everything else. The add form creates turn-scoped
   items only (six kinds); standing contracts are created over MCP or HTTP.
   `pending_review` is labelled "review".
3. **Timeline data.** Turns are fetched from `since − min(range, 2h)` so turns
   that started just before the window are drawn, paged by moving `until` to
   the oldest `started` (up to 4 × 500); artifacts are the non-exec kinds
   (up to 3 × 1000); violations are `GET /api/v1/checks?result=fail` placed
   at `checked_at`, clamped into the turn's span (a check row has no evidence
   timestamp). Lane labels come from the Notes graph's session metadata
   (site · session · agent kind), falling back to a short agent id.
4. **Timeline scale.** Marks are capped per lane (800 turn marks across all
   lanes); consecutive turns narrower than 3 px that fit within 8 px are drawn
   as one striped cluster (majority outcome, red ring if any failed) that
   zooms on click; artifact and violation marks are bucketed per 3 px.
   Brushing (≥ 30 s) refetches the window. The view refreshes every 30 s
   unless zoomed. Tested with about 2,400 synthetic turns over 7 days in 6
   lanes: about 250 ms from click to render including the fetches.
5. **Status line.** `GET /api/v1/steno/status` at most every 30 s while the
   Notes or Timeline tab is visible, and right after **transcribe now**.
   Backlog is the sum of the per-agent untranscribed turns. The button is
   disabled when `enabled` is false.
6. **No backend changes.** Verified in headless Chrome against a copy of the
   step 6 database plus the synthetic turns, with no console errors; no LLM
   calls were made (the transcribe-now path was exercised with a mocked
   response).

## Implementation corrections (step 8: docs and deploy config)

1. `docker-compose.yml` passes `LOOM_INGEST`, `LOOM_INGEST_MAX_BYTES`,
   `LOOM_REDACT`, `LOOM_RAW_MAX_MB`, `LOOM_PROBES`, `LOOM_PROBE_EVERY`,
   `LOOM_PROBE_CONCURRENCY` and all ten `LOOM_STENOGRAPHER_*` variables
   through (`${VAR:-}`, or the boolean default); an empty value means the
   default in code. `.env.example` lists them commented out, with
   placeholders only.
2. User docs: [trajectories.md](trajectories.md) (pipeline, contract model,
   clause vocabulary, probes, stenographer, configuration, token costs,
   privacy, UI walkthrough, HTTP), the new tools in [mcp.md](mcp.md), and a
   section in [compose.md](compose.md).
3. The end-to-end run against a real endpoint was done in step 6 (item 7,
   both backends) and is not repeated here.


## Implementation corrections (Settings tab and master switch)

1. **Default backend is `chat`.** `POST {host}/chat/completions` with a strict
   `json_schema` response format costs only the payload; `codex` (about 10k
   tokens of overhead per call) stays selectable.
2. **Master switch, off by default.** The stenographer always exists on the
   head but runs only while its switch is on. The env default is
   `LOOM_STENOGRAPHER_ENABLED` (default `false`), so a fresh deployment never
   spends tokens; a deployment that only sets `LOOM_STENOGRAPHER_HOST` must
   now also turn the switch on. Off means no scheduled pass, no **transcribe
   now** / `transcribe_now`; a request in flight finishes and the agent's
   remaining windows are skipped. The switch cannot be on without a host and
   a key. Turning it on restarts the schedule origin, so never-transcribed
   agents wait one interval instead of all firing at once.
3. **Runtime settings.** A new **Settings** tab edits the switch and the
   endpoint (host, key, backend, model, websocket, interval, every N steps,
   daily budget, concurrency, max input tokens). `LOOM_STENOGRAPHER_*` are
   defaults; saved values override them, live in
   `$LOOM_DATA_DIR/settings.json` (mode 0600, atomic write; in memory without
   a data dir), and can be reset per field. `GET`/`PUT /api/v1/settings` and
   `POST /api/v1/settings/steno/test` (one `GET {host}/models`, no
   completion) use the UI's auth. There is no MCP tool for settings, even
   with `MCP_READONLY=false`. Changes are logged as `settings` events (field
   names and the switch only).
4. **Reconfiguration.** The stenographer reads an immutable configuration
   snapshot (backend, semaphore, config) swapped atomically by
   `Reconfigure`; each pass, and each request window within it, loads the
   current snapshot, so changes apply on the next pass without a restart.
   The budget is still the sum of today's `steno_jobs` tokens, so it keeps
   counting across changes. Redaction covers every key and host configured
   since start.
5. **The API key is write-only.** Views, status, MCP output, events and logs
   only say whether a key is set and where it comes from (`saved`, `env`);
   an empty key field keeps the key and **clear saved key** removes the saved
   one.
6. **`last_success_at`.** `GET /api/v1/steno/status` and `steno_status` add
   `last_success_at` (the `finished` time of the newest `done` job, `null`
   if none), plus `switch` and `disabled_reason`. The status line shows
   `last ok 12m ago` (or `never`) and the Settings tab shows the absolute and
   relative time.
