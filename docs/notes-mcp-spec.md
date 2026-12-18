# Spec: head-hosted Notes graph, agent working directories, Loom MCP server

Status: **implemented** on branch `feat/notes-cwd-mcp`. User docs: [mcp.md](mcp.md).

### Changes from this spec during implementation

- **Event log storage:** embedded SQLite (pure-Go `modernc.org/sqlite`, WAL,
  FTS5, head-assigned `seq`) instead of JSONL. It was chosen to support
  hundreds of agents and ad-hoc ordering queries. Go was bumped to 1.26 for
  the driver. It records all event kinds automatically (activity,
  cwd/title/tag, session/site lifecycle), not only messages. Git/CI events
  come in through `POST /api/v1/events`.
- **History API:** `GET /api/v1/events` (filters) and `/api/v1/events/stats`
  replace `/api/v1/agents/{id}/log`. The MCP tool `get_agent_history`
  became `query_events`, and `query_events_sql` was added for read-only
  ad-hoc SQL.
- **Discovery:** cwd and title come from separate `TITLE`/`CWD` records (one
  free-text field each) instead of a shared `META` record. Titles that only
  repeat the hostname, tag or cwd basename are dropped.
- **Site status:** rescans no longer flip a site to `connecting`. That flip
  bumped the Notes version every scan and would have logged fake lifecycle
  events.
- **Conflicts:** a browser save is rejected (409) only when a *user/MCP* edit
  happened after its base version. Live merges never cause a conflict.
- **`ask_agent`:** default wait is 60s (below typical MCP client timeouts).
  Prompts are sent as a tmux bracketed paste so newlines do not submit early.
- **`/mcp` auth:** Bearer only. The browser cookie is ignored.


## Goals

1. **The Loom head owns the Notes graph.** It stores the graph and serves it.
   A browser on any laptop shows the same graph, and so does any agent that
   talks to the head's MCP server.
2. Each agent session node shows the **absolute working directory** (and
   agent-supplied title) of every agent pane in it.
3. The head runs an **MCP server** that can query the graph and the live agents.
   It is read-only by default; when enabled, it can also edit nodes and send
   messages to agents.
4. **Every message sent to an agent is logged on the head.** The log is
   searchable from the Notes UI. Selecting an agent node opens a side pane with
   an operational summary and the message history.

### Phases

- **Phase 1 (this branch):** the user's agent on their laptop (Claude Code,
  Codex, …) connects to the head's MCP endpoint. The head does everything on
  the sites over its existing SSH connections.
- **Phase 2 (later, not built here):** agents running on the sites connect to
  the same endpoint (each through a reverse forward, with a token). The graph
  becomes shared operational memory between agents. Notes on that phase are at
  the end.

### Acceptance test (phase 1)

With codex on bmc-40002, claude on bmc-40003 and codex on bmc-40004: on the
laptop, Claude Code with the Loom MCP server is asked *"which agent is looking
into my stablediffusion setup?"* It answers **the claude session on
bmc-40003** (`/shared_workspace_mfs/arthur/sdxl`, title "SDXL inference
server deployment"), using only Loom MCP tools.

## Findings that shape the design

| Finding | Consequence |
|---|---|
| Today the graph lives only in the browser's `localStorage`. The head merges the live tree but stores nothing. | We add a store on the head. The browser becomes a client of it, and `localStorage` is used only once, to carry existing notes over. |
| tmux `#{pane_current_path}` gives the cwd of the pane's foreground process. Checked: 40003 `%2 claude /shared_workspace_mfs/arthur/sdxl`. | Gets the cwd without extra remote processes. |
| Claude Code sets the pane title to a summary of its task (40003: `✳ SDXL inference server deployment`). | We also collect `#{pane_title}`. It's the strongest "what is it doing" signal. Loom's tag hook overrides the title when a tag is set, so tag and title are reported separately. |
| "stablediffusion" does not appear in the cwd (`sdxl`) or the title. | Keyword matching on the head can't answer the test query alone. The tools return rich per-agent context, and the calling LLM makes the semantic match. |
| The head is behind NAT (192.168.2.x). It is on Tailscale (<head-tailscale-ip>). | A laptop reaches the head over Tailscale (or `ssh -L`). Phase 1 needs no reverse forwards. |
| `go.mod` is go 1.22. The official MCP Go SDK needs a newer Go and adds dependencies. | We hand-roll the subset we need: JSON-RPC over Streamable HTTP, tools only. About 300 lines, with tests. |

## Configuration (env, also as CLI flags)

| Variable | Default | Meaning |
|---|---|---|
| `LOOM_DATA_DIR` | `/data` (Compose volume `loom-data`) | Holds `notes.json` and `agent-log.jsonl` |
| `LOOM_MCP` | `true` | Serve `/mcp` |
| `MCP_READONLY` | `true` | `true`: read tools only. `false`: also graph edit tools and `send_to_agent`/`ask_agent`. |

Read-only mode is enforced in two places. Write tools are left out of
`tools/list`, and if a client calls one anyway, `tools/call` refuses it.
`MCP_READONLY` only limits the MCP endpoint. The browser UI, which uses the
same token, can always edit.

## Part 1: working directory and title

**Discovery (`internal/fleet/discovery.go`).** For each socket, run a second `list-panes`
that prints one record per pane, with free-text fields last:

```
META|#{pane_id}|#{pane_title}|#{pane_current_path}
```

We use a separate record because the existing `PANE` line already ends in the
free-text tag. A path containing `|` is kept because it is the last field. If a
title contains `|`, that pane's path is dropped and nothing else is affected.
`Pane` gains `CWD` and `Title`.

**Graph (`internal/notes/notes.go`).** Session node topic:

```
0 · claude
/shared_workspace_mfs/arthur/sdxl
```

The topic has one line per distinct agent pane, with the full absolute path.
`metadata.loom` gains `site_id`, `host`, and
`panes: [{pane_id, agent, cwd, title}]`.

**API.** `paneView` and `sessionView` in `/api/v1/sites` gain `cwd` and
`title`. In the Agents list view, the cwd is added to the row tooltip.

## Part 2: Notes graph hosted on the head

- **`NotesStore` (`internal/notes/notes_store.go`).** Stores `$LOOM_DATA_DIR/notes.json` as
  `{version, updated_at, data}`. Writes are atomic (temp file + rename) and go
  through one mutex. The live merge runs on every discovery scan, so the graph
  stays current even when no browser is open. The version is bumped only when
  the merge changes something.
- **HTTP:**
  - `GET /api/v1/notes` returns `{version, data}`.
  - `PUT /api/v1/notes` takes `{base_version, data}`. If the version is
    stale, it returns `409` with the current graph. Live node fields are always
    overwritten by the merge, so a browser can't change them.
  - `GET /api/v1/notes/events` is an SSE stream of `{version}` that fires on
    every change: a browser save, an MCP edit, the live merge, a new log entry.
- **Browser.** Loads from the head and saves (300 ms debounce) with `PUT`.
  When the SSE stream reports a newer version, it re-fetches. While a node is
  being edited, an incoming update is held until the edit ends. On a `409` it
  takes the head's copy and shows "updated elsewhere — reloaded". This is a
  single-user tool, so at most one debounce window of typing is lost.
- **Migration.** If the head store is empty and the browser has a
  `loom.notesMap` in `localStorage`, the browser uploads it once. After that
  `localStorage` is no longer the source of the graph.
- The existing Codex Notes chat writes through the store.

## Part 3: agent message log + Notes side pane

**Log (`agent_log.go`).** An append-only `$LOOM_DATA_DIR/agent-log.jsonl`.
Each line looks like:

```json
{"id":"log-…","time":"…","agent_id":"agent-…","site_id":"bmc-40003",
 "pane_id":"%2","kind":"send|ask|reply|timeout",
 "source":"mcp","client":"claude-code","text":"…","truncated":false}
```

- `send`/`ask` hold the text sent. `reply` holds the screen lines that came
  back from `ask_agent`, capped at 8 KB per entry.
- `client` comes from the MCP `initialize` `clientInfo.name`.
- An in-memory index (by agent id, plus a lowercase text field for searching)
  is built at startup. If the log grows past 50 MB it is rotated to
  `agent-log.1.jsonl`.
- Phase 1 logs messages sent through MCP. Keystrokes typed into the browser
  terminal are not messages and are not logged.

**HTTP.**
- `GET /api/v1/agents/{agent_id}/log?limit=&before=` returns history for one
  agent.
- `GET /api/v1/notes/search?q=` returns `{nodes:[id…], log_hits:[{agent_id, entry}]}`.
  It searches topics, notes, tags, cwd, title **and** the log.

**Notes UI.**
- **Search (Ctrl+F)** uses the head's search endpoint. An agent node whose log
  matches is highlighted like a topic match, and the hit list shows
  "log: …snippet".
- **Side pane.** Selecting a site or agent node opens a right-hand pane
  (closed with Esc or ×; drag to resize, width remembered).
  - **Operational summary** (built from live state, no LLM): site / host:port,
    session, and for each agent pane its agent, cwd, title, tag, activity +
    duration ("working 4m"), the last message sent and the last reply snippet,
    message counts (today / total). For a site node: its status and a one-line
    summary of each agent.
  - **History:** log entries, newest first, with send/ask/reply grouped as
    one exchange. Search hits are highlighted; "load older" pages back.
  - Actions: **open terminal** (jumps to the Agents tab) and **copy agent_id**
    (for prompting the MCP client).

## Part 4: MCP server

**Transport.** MCP Streamable HTTP at `POST /mcp` on the Loom listener:
protocol `2025-06-18`, JSON responses only, no server-initiated stream. Auth is
`Authorization: Bearer $LOOM_TOKEN`; requests without it get 401. Methods:
`initialize`, `notifications/initialized`, `ping`, `tools/list`,
`tools/call`. Anything else gets `-32601`. Code goes in `internal/server/mcp.go`
(protocol) and `internal/server/mcp_tools.go`.

**Addressing.** `agent_id` is the session node id (`agent-<hash>`), the same
ID used in the graph and the log. `pane_id` is optional and defaults to the
session's agent pane.

### Read tools (always available)

| Tool | Input | Returns |
|---|---|---|
| `list_agents` | `site_id?` | Each live agent pane: ids, site, host:port, session, agent kind, `cwd`, `title`, `tag`, activity + since, attached user notes, last log exchange. Also lists unreachable sites with their errors. |
| `find_agents` | `query` | **All** live agents, ranked by token matches against cwd segments, title, tag, notes, log, and the last 80 screen lines. Each comes with its matching evidence. The tool description tells the model to judge semantically (e.g. "stablediffusion" ≈ "sdxl") rather than trust the rank. |
| `read_agent_screen` | `agent_id, pane_id?, lines=60 (≤500)` | `capture-pane -p -J -S -N`, ANSI stripped. Agent panes only. |
| `get_notes_graph` | `format: outline\|json` | The graph |
| `get_agent_history` | `agent_id, limit=20, query?` | Log entries |
| `search_notes` | `query` | Same results as the UI search |

### Write tools (only when `MCP_READONLY=false`)

| Tool | Behaviour |
|---|---|
| `add_note` / `update_note` / `delete_note` / `move_note` | Change user notes only. Live site/agent nodes and the root are refused. `delete_note` removes the subtree. |
| `set_agent_tag` | Wraps the existing `SetPaneTag` |
| `send_to_agent` | `agent_id, pane_id?, text, submit=true, force=false`. Sends `tmux send-keys -l` and then `Enter`. Refused while the pane is `working` unless `force`. Text is capped at 4 KB; control characters other than newline are rejected. Writes a `send` log entry. |
| `ask_agent` | Like `send_to_agent`, then waits for the pane to go working → idle or for `timeout_s` (default 120, max 600). Returns the screen lines after the prompt. Logs `ask` + `reply`, or `timeout` with partial output and `status: "still_working"`, so the client can follow up with `read_agent_screen`. |

### Laptop setup (documented in `docs/mcp.md`)

```bash
# Claude Code on the laptop; head reachable over Tailscale
claude mcp add --transport http loom http://<head-tailscale-ip>:8990/mcp \
  --header "Authorization: Bearer $LOOM_TOKEN"
```

```toml
# Codex ~/.codex/config.toml
[mcp_servers.loom]
url = "http://<head-tailscale-ip>:8990/mcp"
bearer_token_env_var = "LOOM_TOKEN"
```

Without Tailscale: `ssh -L 8990:127.0.0.1:8990 <head>` and use
`http://127.0.0.1:8990/mcp`.

## Security notes

- With `MCP_READONLY=false`, anyone holding the token can type into agent
  sessions, which means running code on every site. That is the reason for the
  default. The token is the only protection, so Loom should be reached over
  Tailscale or an SSH tunnel, never exposed on a public interface.
- Read-only mode still exposes what is on agent screens, which can include
  secrets. `read_agent_screen` refuses non-agent panes.

## Tests

- `discovery_test`: `META` parsing (`|` in the path, empty title).
- `notes_test`: cwd in the topic and metadata; edit helpers refuse live nodes.
- `notes_store_test`: atomic save, 409 on a stale version, one-time
  `localStorage` migration, the live merge bumps the version only on change.
- `agent_log_test`: append/reload, per-agent paging, search, rotation.
- `mcp_test` (httptest): initialize / tools/list / tools/call; 401 without the
  token; with `MCP_READONLY=true`, write tools are missing from the list and
  refused on call.
- `find_agents` fixture matching the live layout: "stablediffusion" returns
  all three agents, with 40003 carrying `sdxl` / "SDXL" evidence.
- Manual end-to-end: run the acceptance query from Claude Code on the laptop
  against the deployed head. Then, with `MCP_READONLY=false`, run one
  `ask_agent` and check that it appears in the side pane history and in search.

## Work breakdown (one commit each)

0. ✅ Bring over master's uncommitted SSH-entrypoint and `LOOM_PORT` Compose
   changes (`6b24b3b`). `hosts.yaml` was deliberately not committed.
1. Discovery `META` (cwd, title) + API fields + graph topic/metadata.
2. `NotesStore` + GET/PUT/SSE + live merge on scan + browser sync/migration + Compose volume.
3. Agent log + log/search endpoints.
4. Notes side pane + server-backed search UI.
5. MCP core + read tools + `MCP_READONLY` handling.
6. Write tools (`notes_*`, `set_agent_tag`, `send_to_agent`, `ask_agent`) with logging.
7. `docs/mcp.md`, redeploy, end-to-end acceptance run.

## Phase 2 notes (not in this branch)

- Each site's agents reach the head through an `ssh -O forward -R
  127.0.0.1:48990:127.0.0.1:<loom-port>` on the head's existing control
  connection. The user installs the MCP config and token on that host.
- Each client gets its own token, with its own read-only/write scope, so a
  site agent can be read-only while the laptop can write. Log entries record
  which agent sent which message to which other agent.
- Agents publish to the graph themselves (a "status" child they own), which
  turns it into shared operational memory.
