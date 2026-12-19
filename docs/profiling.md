# Node health checks and resource samples

After a successful discovery scan, Loom samples a node if its last sample is
older than the interval. A sample is one read-only `python3` script run over the
existing SSH connection. Nodes need `python3` and Linux; nothing is installed.

| Setting | Default | Meaning |
|---|---|---|
| `LOOM_PROFILE_INTERVAL` / `--profile-interval` | `5m` | Time between samples of a node; `0` disables. The scan interval (10s) is the finest cadence. |
| `LOOM_PROFILE_RETENTION` | `720h` | Age at which samples and health events are deleted; `0` keeps them. |

## What is sampled

- **Node:** CPU, load, memory, swap, pressure stall (`/proc/pressure`), network
  and disk throughput, and space and inodes of local filesystems.
- **Agent:** process count, resident memory, CPU and bytes written, summed over
  the process trees of the agent's tmux panes.

Rates and CPU percentages are averages since the previous sample, so the first
sample after Loom starts has none.

## Limits

- A 5 minute average hides short spikes.
- Containers are not attributed to agents: they are children of the container
  daemon, not of the agent's pane.
- Network traffic is measured per node, not per agent.
- Agent memory counts shared pages once per process, so it can overstate.
- Network filesystems are skipped, because a hung mount would block the sample.

## Where it shows up

- The agent tree (**sites** view) shows each node's latest reading.
- Each sample is logged as a `health` event for the node and an `agent_health`
  event per agent. The Notes side pane hides them until **show health checks**
  is ticked. A failed sample is logged as a `health` event with the error.
- `GET /api/v1/samples?site_id=&agent_id=&since=&until=&limit=` returns the raw
  readings, newest first. Without `agent_id` it returns the node's readings.
- The `samples` table is queryable with MCP `query_events_sql`:

```sql
SELECT ts, json_extract(data, '$.mem_available') FROM samples
WHERE site_id = 'node1' AND agent_id = '' ORDER BY ts DESC LIMIT 100;
```
