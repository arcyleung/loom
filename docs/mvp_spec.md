# Loom MVP specification

**Status:** Approved MVP contract (decisions D1–D4 confirmed by the owner).

**Source requirements:** `.humans/README.md` (human-authored and read-only), with
the checked-in `hosts.yaml` used as the initial configuration example. This
document translates the MVP paragraph and the supporting workflow/philosophy
into an implementation contract. It does not expand the MVP to include the
later monitoring or Scratchpad features.

## 1. MVP outcome

The MVP lets a user run one Loom Head service, connect it to the nodes listed in
`hosts.yaml` over SSH using already-authorized public keys, discover the agent
tmux sessions on each node, and select any discovered session in a browser to
view and interact with it through the Loom Head.

The service must also forward each discovered tmux server's Unix socket to the
Loom Head. The browser never receives SSH credentials or direct access to a
worker node; the Head owns SSH connections, socket forwards, tmux attachment,
and the browser transport.

The MVP is intentionally a connectivity and visibility layer. It does not
choose an agent-orchestration protocol or impose a kanban/task workflow.

## 2. Goals and non-goals

### In scope

- Load a list of SSH targets from `hosts.yaml`.
- Connect, authenticate, and report per-node connection state and errors.
- Scan worker nodes for tmux servers, sessions, windows, panes, and recognized
  agent processes.
- Present a site/session tree in a dense web UI.
- Maintain a secure, reconnecting Head-local forward for every discovered tmux
  server socket.
- Open a selected session as an interactive browser terminal, including input,
  output, resize, and close/reconnect behavior.
- Spawn a new agent session on a selected site by running a validated command
  inside a new detached tmux session, then discover and forward its socket
  automatically.
- Refresh discovery without restarting the service and visibly distinguish
  connecting, healthy, stale, disconnected, and error states.
- Run the backend as a Go service and keep the frontend small and dependency
  light. Serve it on `0.0.0.0:4567` protected by a generated login token.

### Out of scope for this MVP

- Prometheus-style CPU, memory, storage, or other node metrics.
- A process tree for arbitrary subprocesses or a subagent hierarchy.
- Scratchpad/Reed notebooks, executable snippets, immutable execution logs, or
  Codex chat editing.
- Multi-user accounts, roles, collaborative editing, or audit identity.
- VNC/Apache Guacamole.
- File browsing, artifact previews, or copying files between nodes.
- Automatic installation/configuration of tmux, SSH keys, or agent CLIs.

The source README contains an incomplete sentence, “Users can also spawn new
agent s”. The confirmed MVP interpretation is the narrow spawn operation
specified in section 8: create one detached tmux session with a validated
agent command over the site's existing SSH connection.

## 3. Terminology and state

- **Head:** the Loom service host running the Go backend and web UI.
- **Site:** one configured SSH target, identified by the stable `id` in
  `hosts.yaml` and displayed using its configured `name`.
- **tmux server:** one remote tmux socket and the sessions served by that
  socket. A site may have more than one server/socket.
- **Session:** a tmux session, with its windows and panes.
- **recognized agent:** a process whose executable basename is one of
  `claude`, `codex`, `opencode`, or `codeagentcli`, found in a pane's process
  ancestry. Matching must not rely on a substring in arbitrary arguments.
- **forward:** a Head-local Unix-domain socket connected to a remote tmux Unix
  socket over SSH.

Each site and forward has a lifecycle state:

`disconnected` → `connecting` → `healthy` → `stale`/`error` →
`reconnecting`/`disconnected`.

State includes a human-readable message, last successful scan time, last error
time, and (where applicable) retry timing. A failed site must not prevent other
sites from being scanned or used.

## 4. Configuration contract

The MVP input is structured YAML. The checked-in `hosts.yaml` is the canonical
example and has this shape:

```yaml
sites:
  - id: node-a
    name: node-a
    host: 7.156.133.55
    user: root
    port: 22
```

`sites` is required and must be a non-empty sequence. Each entry requires a
unique stable `id`, `host`, and `user`; `name` defaults to `id`; `port` defaults
to 22. Hostnames and IP addresses are accepted, but shell syntax is not. An
optional `identity_file` may point to a private key readable by the Head. An
optional `known_hosts_file` selects strict host-key verification for that site;
otherwise the process-level known-hosts policy applies. Private key material is
never returned through the API or sent to the browser.

The loader rejects unknown top-level fields, duplicate IDs, empty required
fields, invalid ports, and malformed YAML before attempting connections. IDs
are immutable target references in API URLs and must match `[A-Za-z0-9][A-Za-z0-9_.-]{0,63}`.

Configuration is loaded at startup from an explicit `--config` path, defaulting
to `./hosts.yaml` relative to the process working directory. A manual reload
endpoint or UI action may re-read the file, but must reconcile additions and
removals without interrupting unaffected sites. The service startup help must
show an example invocation using `--config ./hosts.yaml`.

## 5. SSH and remote discovery

For each site, the Head maintains bounded, cancellable SSH work. Connection and
command timeouts are finite and configurable; no request may wait forever on a
dead node.

The discovery loop must:

1. Establish SSH using the configured user and the Head's public-key
   authentication facilities.
2. Enumerate tmux socket candidates available to that user, including the
   normal per-user tmux socket directory and any socket path exposed by the
   configured environment.
3. Query each candidate with tmux in a machine-readable format to obtain
   server, session, window, and pane identifiers. Shell output must be safely
   escaped and parsed without treating names as commands.
4. For each pane, inspect the process starting at the pane PID and walk its
   parent chain. Mark the pane/session as agent-backed when a recognized agent
   executable is present.
5. Return enough metadata for the UI tree: site, socket, session name/id,
   window and pane, agent executable (when recognized), process ID (when
   available), and observation timestamp.
6. Return partial results plus per-socket/per-command errors. One inaccessible
   socket must not hide healthy sessions on the same site.

The scan is repeatable and idempotent. A later scan removes sessions and
forwards no longer observed, subject to a short grace period that prevents a
transient SSH failure from making the tree flicker. The grace period and scan
interval must be configurable; defaults should be documented.

## 6. tmux socket forwarding and attachment

For every discovered remote socket, the Head creates a private local Unix
socket with a deterministic, collision-safe path under a service-owned runtime
directory. The path must not be exposed as a public TCP listener and must have
permissions that prevent unrelated local users from attaching.

The forwarder must:

- use SSH stream-local forwarding (or an equivalent implementation) from the
  local socket to the exact remote tmux socket;
- fail fast when forwarding cannot be established;
- expose forward state and the associated site/socket in the internal model;
- detect EOF, SSH disconnect, and remote socket disappearance;
- close file descriptors and remove stale local socket files on shutdown and
  reconciliation;
- reconnect with bounded exponential backoff and jitter, without creating
  duplicate forwards;
- preserve the original error for UI display while retrying.

The Head must never accept a browser-supplied arbitrary socket path or command.
All attach targets are selected from the server-side discovery model.

## 7. Browser experience

The initial page is a dense, information-first layout:

- a left tree of sites → tmux sockets (if more than one) → sessions → windows
  and panes;
- state badges and concise last-error text at site/socket/session level;
- a main terminal area for the selected session;
- a small connection/status strip showing the selected target, forward state,
  last scan, and reconnect status.

The UI must not claim a session is interactive until the Head has a live forward
and attach has succeeded. Empty, stale, disconnected, and permission-denied
states are explicit rather than blank panels.

The frontend should use plain HTML/CSS/TypeScript or an equivalently small
stack. It must not require a large application runtime merely to render the
tree and terminal. The chosen terminal renderer is an implementation detail,
but the protocol below is stable.

## 8. Head API and terminal protocol

The backend serves the static UI and a versioned JSON API under `/api/v1`.
Responses include a schema/version field so the lightweight frontend can fail
clearly when incompatible.

Minimum endpoints:

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/api/v1/health` | Process health and build/version information. |
| `GET` | `/login` | Render the token login form. |
| `POST` | `/login` | Validate the submitted token and set the login cookie. |
| `POST` | `/logout` | Clear the login cookie. |
| `GET` | `/api/v1/sites` | Site, socket, session tree and current states. |
| `POST` | `/api/v1/sites/{siteID}/refresh` | Request an immediate bounded rescan. |
| `POST` | `/api/v1/sites/{siteID}/agents` | Create a detached tmux agent session over SSH. |
| `GET` | `/api/v1/terminal` (WebSocket upgrade) | Attach to a server-selected session target. |

The terminal WebSocket carries framed messages with at least these types:

- client → server: `input` (UTF-8 bytes), `resize` (rows/columns), `ping`,
  `close`;
- server → client: `output` (terminal bytes), `state`, `error`, `pong`,
  `close`.

The server validates site/socket/session/window/pane IDs against its current
model, starts a PTY-backed tmux client through the Head-local forward, and
bridges bytes until either side closes. Input is never accepted for a target
that was removed or whose forward is not healthy. Resize events are
rate-limited and applied to the PTY/tmux client. Multiple browser viewers may
observe one session. The MVP permits one active writer per target; additional
viewers are read-only until the writer disconnects.

HTTP and WebSocket errors use stable machine-readable codes (for example
`site_unavailable`, `target_stale`, `forward_failed`, `attach_failed`) plus a
safe human-readable message. Remote command output and SSH secrets must not be
written to browser responses or ordinary logs.

### Agent spawning

`POST /api/v1/sites/{siteID}/agents` accepts JSON of the following form:

```json
{
  "agent_id": "review-42",
  "command": ["claude"],
  "cwd": "/workspace/project",
  "env": {"FOO": "bar"}
}
```

`agent_id` is required and must match the same allowlist as site IDs. `command`
is a non-empty argv array; the first element must be one of the configured
agent executables (`claude`, `codex`, `opencode`, or `codeagentcli`) unless an
operator explicitly extends that allowlist in configuration. `cwd` and `env`
are optional and are validated as ordinary remote process values. The server
constructs the remote operation as a direct argv invocation equivalent to:

```text
tmux new-session -d -s <agent_id> -- <command...>
```

It must use an SSH exec request with safely encoded arguments rather than
concatenating browser text into a shell command. A duplicate `agent_id` returns
`agent_exists`; SSH or tmux failures return stable error codes and do not create
a local forward.

After tmux reports success, the Head immediately rescans that site, identifies
the new session and its server socket, creates or reuses the matching local
forward, and returns the discovered target when available. The endpoint may
return a bounded `spawn_pending` result while discovery is still in progress;
the UI must show the pending state and converge through the normal refresh path.
The operation is complete only when the remote tmux session exists; forwarding
is retried by the same lifecycle manager used for pre-existing sessions.

## 9. Backend architecture

The backend is a single Go process with these separable components:

1. **Config loader** — parses and validates `hosts.yaml`.
2. **Site manager** — owns site lifecycle, SSH clients, scan scheduling, and
   per-site isolation.
3. **Discovery adapter** — runs remote tmux/process probes and converts their
   output into typed records.
4. **Forward manager** — owns local socket paths and SSH stream-local forwards.
5. **Target registry** — reconciles observations, stable IDs, grace periods,
   and state transitions.
6. **Agent manager** — validates spawn requests, executes tmux creation through
   SSH, and triggers discovery/forward reconciliation.
7. **Terminal manager** — validates targets, allocates PTYs, attaches tmux, and
   bridges WebSockets.
8. **HTTP/UI server** — serves the API and static assets, with request limits
   and graceful shutdown.

Components communicate through typed Go structs and contexts. A slow scan must
not block terminal I/O or scans for other sites. Goroutine and open-channel
limits are explicit, and shutdown cancels all SSH, forward, scan, PTY, and WebSocket
work before removing runtime sockets.

The MVP may keep the discovered state in memory; `hosts.yaml` remains the
configuration source of truth. Any durable storage added later must not be
required to attach to a live session.

## 10. Security and operational requirements

- Bind the web server to `0.0.0.0:4567` by default, as required for the MVP.
- At every startup, generate a cryptographically random, high-entropy login
  token (at least 32 random bytes encoded with base64url). Print it once to the
  startup log/console and keep the token in memory;
  do not expose it through an API response or include it in URLs. A restart
  invalidates the previous token. The startup output must clearly identify the
  token and the login URL.
- Provide a token login page. A successful token submission sets an HttpOnly,
  SameSite cookie scoped to the Head UI; API clients may instead send the token
  as `Authorization: Bearer <token>`. Compare tokens in constant time. Require
  authentication for the UI, all API endpoints except a minimal health probe,
  and WebSocket upgrades. WebSockets authenticate using the login cookie or
  bearer header, never a query-string token.
- Because the service binds to all interfaces, document that access to port
  4567 grants terminal control to anyone who obtains the current token. Do not
  add a second user/role system to the MVP.
- Use strict SSH host-key verification through the Head's known-hosts policy by
  default. Unknown or changed host keys are surfaced as site errors, not
  silently accepted.
- Do not expose private keys, SSH agent operations, raw socket paths, or
  unconstrained arbitrary shell execution through browser-controlled values.
  Agent spawning is limited to the validated argv contract in section 8.
- Validate all IDs and path components; use allowlisted target records rather
  than concatenated shell commands.
- Set maximum WebSocket message size, attach count, scan concurrency, and
  command duration. Return controlled errors on limit exhaustion.
- Escape terminal output only at the terminal renderer boundary; do not render
  it as HTML.
- Log structured lifecycle events (site, socket, target, state, duration, error
  code) without credentials or full terminal contents. The default log level
  must be suitable for a low-overhead service.
- Handle SIGTERM/SIGINT with graceful cleanup and a bounded shutdown timeout.

## 11. Acceptance criteria

The MVP is complete when all of the following are demonstrated against a test
fixture or reachable Linux nodes with tmux and at least one recognized agent
process:

1. Starting the Go service with the checked-in structured `hosts.yaml` creates
   one site per valid entry and reports malformed entries without crashing.
2. A reachable site becomes healthy; an unreachable site becomes an error with
   a timeout/error code, and the other sites remain usable.
3. A site with multiple tmux sockets and sessions shows the complete discovered
   tree, including recognized agent metadata and explicit non-agent/empty
   states where relevant.
4. The Head creates one private local forward per discovered remote socket;
   reconnecting SSH restores the forward without duplicate local sockets.
5. Selecting a healthy session opens a browser terminal. Typed input reaches
   the selected tmux session, output is visible, resize works, and closing the
   browser releases the PTY and WebSocket resources.
6. An authenticated user can spawn an allowed agent command on a healthy site;
   the new detached tmux session appears in the tree and its socket is forwarded
   automatically. Invalid IDs, disallowed commands, duplicate IDs, and SSH or
   tmux failures return stable errors without creating an unauthorized forward.
7. Selecting a stale, disconnected, removed, or unauthorized target returns a
   stable error and cannot attach to an arbitrary path or command.
8. A scan can be manually requested; removed sessions disappear after the
   documented grace period, while transient scan failures preserve the last
   known tree and show staleness.
9. The service binds to `0.0.0.0:4567`, generates a new token at startup, shows
   the token once in startup output, and rejects unauthenticated UI, non-health
   API, and WebSocket access while accepting valid cookie or bearer
   authentication. The minimal health probe remains available without login.
10. The service shuts down without orphaning SSH processes, PTYs, forwards, or
   runtime socket files.
11. Automated tests cover config parsing, site state transitions, discovery
    parsing, target authorization, forward reconciliation, spawn validation,
    WebSocket framing, token authentication, and at least one end-to-end attach
    using a fake SSH/tmux adapter.
12. The UI remains usable at the intended dense layout without requiring VNC,
    Guacamole, or a heavyweight frontend runtime.

## 12. Confirmed decisions

| Decision | Confirmed MVP choice |
|---|---|
| Browser transport | Direct WebSocket terminal backed by the Head-local forwarded tmux socket. |
| Configuration | Structured YAML entries with stable site IDs and SSH connection fields. |
| Web access | Bind `0.0.0.0:4567`; generate a fresh random token at startup and require token login/cookie or bearer authentication. |
| Agent spawning | Include spawning through a validated remote `tmux new-session` argv operation, followed by automatic discovery and socket forwarding. |

## 13. Suggested delivery sequence

1. Define typed config, IDs, state machine, and fake SSH/tmux adapters.
2. Implement config loading and per-site SSH health checks.
3. Implement tmux/process discovery and parser tests.
4. Implement forward lifecycle and reconciliation tests.
5. Implement API, WebSocket framing, PTY/tmux attach, and authorization tests.
6. Build the dense site/session tree and terminal UI.
7. Add reconnect, shutdown, limits, structured logging, and end-to-end tests.
8. Validate the acceptance criteria on the real nodes listed in `hosts.yaml`.

