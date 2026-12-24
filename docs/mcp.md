# Loom MCP server

The Loom head serves a [Model Context Protocol](https://modelcontextprotocol.io)
endpoint at `/mcp`. An agent on your laptop (Claude Code, Codex, or any MCP
client) connects to the head and can ask which agent runs where and what each
one is doing. When writes are enabled, it can also edit the Notes graph and send
prompts to agents. The head does the work on the sites over its existing SSH
connections, so nothing has to be installed on the sites.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `LOOM_MCP` | `true` | Serve `/mcp` (`--mcp`) |
| `MCP_READONLY` | `true` | `true`: read tools only. `false`: also note edits, agent tags, `send_to_agent` and `ask_agent` (`--mcp-readonly`) |
| `LOOM_DATA_DIR` | `/data` in Compose | Holds `notes.json` (the Notes graph) and `events.db` (the event log) |

Put them in `.env` next to `docker-compose.yml`, then run
`docker compose up -d`.

Auth is the Loom token, sent as `Authorization: Bearer $LOOM_TOKEN`. The
browser login cookie is **not** accepted on `/mcp`.

> With `MCP_READONLY=false`, anyone holding the token can type into your agent
> sessions, which means running code on every site. Reach the head over
> Tailscale or an SSH tunnel. Do not expose port 8990 publicly.

## Connecting from your laptop

The head here is behind NAT. Reach it over Tailscale (`<head-tailscale-ip>`), or
through an SSH tunnel: `ssh -L 8990:127.0.0.1:8990 <head>`, then use
`127.0.0.1:8990`.

Claude Code:

```bash
claude mcp add --transport http loom http://<head-tailscale-ip>:8990/mcp \
  --header "Authorization: Bearer $LOOM_TOKEN"
```

Codex (`~/.codex/config.toml`):

```toml
[mcp_servers.loom]
url = "http://<head-tailscale-ip>:8990/mcp"
bearer_token_env_var = "LOOM_TOKEN"
```

Then ask, for example: *"which agent is looking into my stablediffusion
setup?"* or *"what did agents on bmc-40002 do in the last hour?"*

## Tools

Read (always available):

| Tool | Purpose |
|---|---|
| `list_agents` | Every live agent: `agent_id`, site, host, session/pane, kind, cwd, title, tag, activity, attached notes, and the last message sent through Loom. Also lists unreachable sites. |
| `find_agents` | All agents ranked by literal matches of a query against cwd, title, tag, notes, events and the recent screen, with evidence. The calling model makes the semantic judgment ("stable diffusion" ≈ `sdxl`). |
| `read_agent_screen` | Recent terminal output of an agent. TUI borders and padding are removed unless `raw`. |
| `get_notes_graph` | The Notes graph as an outline or as JSON |
| `search_notes` | Search the graph and the event log |
| `query_events` | Event log filtered by agent, site, kind, repo, text, seq or time, in head order |
| `query_events_sql` | One read-only SQLite `SELECT` over the event log, including the trajectory tables (`runs`, `turns`, `steps`, `effects`, `contracts`, `checks`, `steno_jobs`) |
| `agent_timeline` | Turns of one agent (or all), newest first: title, outcome, start/end, seq range, step/effect/artifact counts, check summary, whether the stenographer has transcribed it. Filters: `agent_id`, `site_id`, `outcome`, `since`/`until`, `after_seq`/`before_seq`, `untranscribed`, `limit`, `order`. |
| `get_turn` | One turn in full: prompt, observed preconditions, outcome and the agent's final message, each step with its effects, and the design-by-contract record of the turn and of each step with check results and evidence. `prev_turn_id`/`next_turn_id` navigate the run. |
| `list_artifacts` | Effects (file writes/edits, commands, commits, pushes, fetches) newest first, with the agent, turn and step that produced them. `path` takes a path or glob, so *"who last touched serve.sh"* is `path=serve.sh, limit=1`. |
| `list_violations` | Failed checks, newest first, with the contract, reason and `evidence_seq` |
| `story_digest` | A plain-text digest since a time (default: the user's last catch-up in the Story view), grouped by attention: waiting for the user, failing checks, aborted, interrupted, running, done. Each episode has a templated headline, goal, warnings, overlaps, first failed check, where it left off and its turn ids. No model writes it. |
| `list_episodes` | Episodes (runs of related turns by one agent) in a time range with status, headline, goal, warnings, question, moments, first failed check, overlaps, counts, importance and turn ids |
| `steno_status` | Stenographer state, the master switch and why it is disabled (`switch`, `disabled_reason`), `last_success_at` (finish time of the newest successful job, `null` if none), tokens used today vs the daily budget, last batch, backlog per agent, recent jobs and errors. Never the host or API key. |
| `run_probe` | Run one allowlisted read-only probe now (file exists/sha256, port listening, process running, git HEAD/clean, loopback HTTP), or re-run a probe contract by `contract_id`. Read-only, so it is available with `MCP_READONLY=true`. |

Write (only with `MCP_READONLY=false`):

| Tool | Purpose |
|---|---|
| `add_note`, `update_note`, `delete_note`, `move_note` | Edit user notes. Live site and agent nodes cannot be changed. |
| `set_agent_tag` | Set an agent's tag and color |
| `send_to_agent` | Paste a prompt into an agent and submit it. Refused while the agent is working unless `force`. |
| `ask_agent` | Send a prompt, wait for the agent's turn to finish (default 60s, max 600s), and return the new output. On timeout it returns `still_working`. |
| `set_contract` | Add a human contract item: `scope` (`turn`, `step`, `agent`, `site`, `global`), `scope_ref`, `kind` (`input`, `output`, `pre`, `post`, `invariant`, `error`), `text` and/or `clause`. Human items are never overwritten by the stenographer. |
| `review_contract` | `accept`, `reject` or `edit` a contract (typically one the stenographer inferred). `edit` replaces `text`, `clause` (`null` makes it descriptive) and/or `note`. Inferred invariants are only enforced once accepted. |
| `transcribe_now` | Run a stenographer pass for one agent now (`agent_id`, optional `max_turns`) instead of waiting for the hourly schedule. Still bound by the daily token budget; refused while the stenographer is off; waits for the result. |

Head settings (the stenographer's master switch, endpoint and API key) can
**not** be read in full or changed over MCP, even with `MCP_READONLY=false`.
They are changed only by a human in the UI's Settings tab (the authenticated
`/api/v1/settings` HTTP API); `steno_status` shows their non-secret state.

`agent_id` is the agent's node id in the Notes graph (`agent-<hex>`), so
notes, events and tools all refer to the same agent.

The trajectory tools (turns, steps, effects, contracts, checks, probes and the
stenographer) are described in [trajectories.md](trajectories.md), including
the contract model and the clause vocabulary that `set_contract` and
`review_contract` accept. Example questions: *"what did the agent on site-b do
in its last three turns, and did anything fail?"* (`agent_timeline`, then
`get_turn`), *"which agent last edited serve.sh?"* (`list_artifacts`), *"make
sure nobody force-pushes"* (`set_contract` with scope `global`, kind
`invariant`, clause `{"no_command": "git push --force"}`).

## Event log

`events.db` is SQLite (WAL, FTS5). Every event gets a head-assigned `seq`,
which is the authoritative order across all agents and sites. `ts` is the
source's clock and `observed_ts` is the head's.

Recorded automatically:

- MCP messages: `send`, `ask`, `reply`, `timeout`, with the MCP client name as `actor`
- `activity` transitions between working and idle (2s resolution)
- `cwd`, `title` and `tag` changes
- `session_start` and `session_end`. Sessions found when the head starts carry `attrs.at_head_startup`.
- `site_status` changes

External events such as git pushes and CI runs can be posted to the ingest
endpoint. Use any lowercase `kind`. The head stamps `source=ingest`, `seq` and
`observed_ts`:

```bash
curl -H "Authorization: Bearer $LOOM_TOKEN" -H 'content-type: application/json' \
  http://<head>:8990/api/v1/events -d '{"events":[{"kind":"git_push",
  "agent_id":"agent-…","repo":"sdxl","ref":"main","commit":"abc123",
  "text":"push VAE fix","ts":"2026-12-17T03:00:00Z"}]}'
```

Ordering questions then become SQL. For example, everything after agent-10's
last push:

```sql
SELECT seq, ts, agent_id, kind, text FROM events
WHERE seq > (SELECT max(seq) FROM events WHERE agent_id = 'agent-10' AND kind = 'git_push')
ORDER BY seq LIMIT 50
```

The Notes tab shows the same log: select an agent or site node to open its
summary and history. Ctrl+F also matches log text. Agent nodes also have a
Thread tab, and the Timeline tab shows every agent's turns over time (see
[trajectories.md](trajectories.md#web-ui)).

Transcript ingest, the checker, probes and the stenographer add more event
kinds: `turn_start`, `turn_end`, `step`, `artifact` (source `transcript`),
`violation` and `contract` (source `checker`), `probe`, `transcribed` and
`raw_discarded` (source `stenographer`), `raw_dropped` and `transcript_mapping`.
A settings change in the UI is logged as `settings` (source `ui`) with the
names of the changed fields and the switch, never their values.

HTTP: `GET /api/v1/events?agent_id=&site_id=&kind=&repo=&q=&after=&before=&since=&until=&limit=&order=`,
`GET /api/v1/events/stats?agent_id=|site_id=`, `GET /api/v1/notes/search?q=`.
