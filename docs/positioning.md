# Where Loom fits: understanding the whole agentic system

*Written 18 December 2026. This is based on public docs, READMEs, articles and
paper abstracts, not hands-on use of the other tools. "Not found" means we did
not see it in what we read, not that it cannot be done.*

## The problem

Running one coding agent, you can watch its terminal. Running a dozen across
several machines, the questions change:

- **Who** did this, and **who** should I talk to?
- **What** did it run and change?
- **Where**: which machine, directory, branch?
- **When**, and in what order relative to the others?
- **Why**: what was it asked to do, and did it do that?
- And what is it doing to the **machines**: memory, disk, network?

Plenty of work helps agents do what the user asked, and much tooling records
trajectories and tool calls. Loom's subject is the step after that: a
structured, system-wide picture that a person can take in without reading
transcripts, covering both the agents and the compute they run on.

## Design stance: watch from outside, impose no workflow

Loom is **out-of-band** and **unopinionated**. It defines no roles, adds nothing
to `AGENTS.md`, installs no hooks, and asks agents to learn no CLI. You run
your agents however you like, in tmux, and Loom reads what they already leave
behind: transcripts, process state and node metrics.

The alternative is to put a tracking tool **in-band**, between the agent's
scaffold and its model, and have the agent keep the record itself. That buys
things Loom cannot get by watching: an explicit plan, dependencies, claims on
work, and state that survives the session and is visible to other agents. It
also has a cost:

- **Attention.** Keeping the record is extra work in the same context as the
  task. Our concern is that some agents either neglect the updates or spend
  effort on them at the task's expense. We have not measured this.
- **Model fit.** How well it works depends on how well a model follows that
  tool's workflow, which may not be one it was trained on.
- **One more thing to break.** The tool sits in the agent's path, so its
  defects and setup problems reach the agent. In this repository, whose agent
  instructions require the `bd` CLI, agents have run on a machine where `bd`
  was not installed, so the instruction could not be followed.

With Loom, if ingest breaks or a transcript format changes, you lose visibility
and the agent carries on unaffected. That is the main trade: **fewer ways to
interfere with the work, in exchange for knowing only what can be observed.**

Loom can act on a session, but only when you tell it to: spawn an agent, type
into its terminal, tag its pane, or send it a prompt from the UI or over MCP
(MCP writes are off by default). Contracts and the stenographer work on the
record after the fact, without the agent taking part.

## Why this matters now

Anthropic's account of
[redesigning source control](https://www.anthropic.com/research/redesigning-source-control)
(October 2026) says the bottleneck is now "developer infrastructure built for
human scale: source control, builds, and CI". Its answer is infrastructure: a
new source control system, Scion, with its own review and search tools. It also
says engineers "still supplied the invaluable understanding of the high-level
inter-system components". Scion is internal, and the authors say it is "by no
means a suitable replacement for git for general use".

Supervising agents in parallel is itself a research problem.
[ParallelPilot](https://arxiv.org/abs/2609.33113) (September 2026) describes the
challenge as shifting to "coordinating and monitoring concurrent agent work".
In its user study (N=16, short coding tasks) better tooling raised ticket
throughput by 63% and reduced tracking effort, but did not significantly
improve participants' perceived control.

## The landscape

These tools overlap because they record the same activity and keep different
slices of it.

| Tool | Main job | Unit of record | Question it answers | Host resources |
|---|---|---|---|---|
| [Scion](https://www.anthropic.com/research/redesigning-source-control) (Anthropic, internal) | Source control at agent scale | changeset | Can very many changes land in one monorepo? | About its own footprint |
| [gitai](https://github.com/feder-cr/git-ai) | Open-source Git server in Scion's spirit | changeset | Can many agents push without a merge queue? | Not found |
| [Git AI](https://github.com/git-ai-project/git-ai) | Line-level attribution | checkpoint, per tool call | Which agent and session wrote this line? | Not found |
| [Entire](https://github.com/entireio/cli) | Session history beside commits | checkpoint, per commit | Why was this commit made? | Not found |
| [Amp](https://ampcode.com/manual) | Run and share agents | thread | Can my team see and drive this work? | Not found |
| [GitHub Noodles](https://docs.github.com/en/github-noodles/about-github-noodles) | Plan with agents | decision, checklist | What did we agree to build? | Not found |
| [Beads](https://github.com/gastownhall/beads) | Task graph and memory for agents | bead (issue) | What work exists, what blocks it, who claimed it? | Not found |
| [Gas Town](https://github.com/gastownhall/gastown) | Orchestrate a multi-agent workspace | agent, convoy, bead | Which agents are stalled or need help? | Not found |
| [Honeycomb](https://www.honeycomb.io/use-cases/agent-observability) | Trace agents in production | conversation, span | Why did this run fail, loop or cost so much? | Not on the agent page |
| [Datadog Agent Console](https://docs.datadoghq.com/ai_agents_console/) | Adoption and spend of coding agents | session, cost | Is AI spend showing up in pull requests? | Not on the pages read; Datadog monitors infrastructure separately |
| **Loom** | Watch agents and their machines | run, turn, step, effect, sample | Who did what, where and when, and what did it cost the node? | Yes: per node and per agent process tree |

### Gas Town and Beads

These are the closest in spirit, so the difference needs care. Gas Town already
gives people a real-time feed, a web dashboard, and a problems view that
"surfaces agents needing human intervention", backed by watchdogs that detect
stuck agents. It can also export telemetry over OpenTelemetry. Beads keeps the
task graph, dependencies, assignees and an audit trail.

The difference is what they ask of you and your agents.

- **Gas Town has a model of how work should run**: a Mayor that coordinates,
  Polecats that do the work, Witnesses that watch them, a Refinery that merges,
  and more. It injects role instructions and, for Claude Code, hooks. It also
  has a minimal mode in which you start agents yourself and it tracks state.
- **Beads asks the agent to use it.** By default `bd init` writes `AGENTS.md`
  guidance and installs agent integrations (`--skip-agents` or `--stealth` opt
  out). The guidance tells the agent to run `bd prime` and not to keep markdown
  TODO lists. In return, task state is externalized and durable, which an
  agent's built-in task list is not.
- **Loom asks the agent for nothing**, so it also covers agents you started by
  hand, in whatever workflow you use.

The tooling itself can fail like any software. For example,
[beads #8836](https://github.com/gastownhall/beads/issues/8836) (open when we
read it) reports that after a failed server-mode `bd init`, the next run wrongly
says the workspace is already initialized. That is a setup defect, not evidence
about how well agents perform with beads.

In the Gas Town material we read, we found nothing about host memory, CPU or
disk.

The two can be used together. A bead records what should be done; Loom records
what happened on the machine while it was being done.

## What Loom can answer today

Loom is a self-hosted head that reaches nodes over SSH. Nodes need `tmux` and,
for trajectories and resource samples, `python3`. It follows Claude Code,
Codex, Grok and Antigravity (`agy`) sessions, and lists `opencode` and
`codeagentcli` panes without reading their transcripts.

| Question | What Loom gives you | What it does not |
|---|---|---|
| **Who** | A stable `agent_id` per tmux session, with agent kind and tag | Identity of the person behind an agent |
| **What** | Commands with exit codes, file writes and edits, commits, pushes, fetches | Shell redirects as file writes; subagent work |
| **Where** | Node, tmux session and pane, working directory, git branch | Branch for Grok and `agy`; which container |
| **When** | Source timestamps, plus one head-assigned sequence across all nodes | The sequence is the order Loom recorded events, not a causal order |
| **Why** | The prompt, the agent's final message, and optional [design-by-contract checks](trajectories.md) | The model's real reasons; inferred contracts need your review |
| **What it costs the node** | CPU, memory, pressure, disk and network per node; CPU, memory and writes per agent | Containers and network per agent; spikes between samples |

You can ask through the web UI, the HTTP API or [MCP](mcp.md). For example,
"who changed `serve.sh`, where and when, and what were they asked to do?":

```sql
SELECT r.agent_id, r.agent_kind, r.site_id, t.cwd, e.ts, e.kind, e.target, t.prompt
FROM effects e
JOIN steps s ON s.step_id = e.step_id
JOIN turns t ON t.turn_id = s.turn_id
JOIN runs  r ON r.run_id  = t.run_id
WHERE e.kind IN ('file_write', 'file_edit') AND e.basename = 'serve.sh'
ORDER BY e.seq DESC;
```

[Resource samples](profiling.md) share the database, so the same query tool can
show what a node's memory was doing at that time.

## The gap, and what is not built yet

Each neighbour answers part of this. A team could join an agent tracing tool to
a host metrics stack on a shared host or session id. We did not find a tool
that does that join for coding agents running directly on their machines,
without instrumenting them. Our search was short, and this claim should be
rechecked before anyone relies on it.

Loom collects both halves today. It does **not** yet turn them into the
understanding this document argues for:

- **Findings.** No "node 1 will run out of disk in one to three hours, mostly
  because of this agent", and no "ten agents are downloading at once". You
  read the numbers yourself.
- **Attention ranking.** Nothing orders agents by who needs you now. Gas Town's
  problems view is ahead of Loom here, for the agents it manages.
- **A single overview.** Node readings appear under each node in the tree, and
  trajectories are per agent.
- **Proof that it helps.** We have no measurement that Loom saves anyone time.

The aim is for a finding to be to operations what a bead is to work: a small,
durable record that is opened, updated and resolved, and that a person can read
in a few seconds with the evidence one click away.

## Related reading

- [GitHub Noodles vs Loom](noodles-comparison.md)
- [Trajectories, contracts and the stenographer](trajectories.md)
- [Node health checks and resource samples](profiling.md)
