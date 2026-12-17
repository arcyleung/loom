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
| `query_events_sql` | One read-only SQLite `SELECT` over the event log |

Write (only with `MCP_READONLY=false`):

| Tool | Purpose |
|---|---|
| `add_note`, `update_note`, `delete_note`, `move_note` | Edit user notes. Live site and agent nodes cannot be changed. |
| `set_agent_tag` | Set an agent's tag and color |
| `send_to_agent` | Paste a prompt into an agent and submit it. Refused while the agent is working unless `force`. |
| `ask_agent` | Send a prompt, wait for the agent's turn to finish (default 60s, max 600s), and return the new output. On timeout it returns `still_working`. |

`agent_id` is the agent's node id in the Notes graph (`agent-<hex>`), so
notes, events and tools all refer to the same agent.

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
summary and history. Ctrl+F also matches log text.

HTTP: `GET /api/v1/events?agent_id=&site_id=&kind=&repo=&q=&after=&before=&since=&until=&limit=&order=`,
`GET /api/v1/events/stats?agent_id=|site_id=`, `GET /api/v1/notes/search?q=`.
