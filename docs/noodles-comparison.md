# GitHub Noodles vs Loom

A short survey written to place Loom next to GitHub Noodles. It is based on
GitHub's announcement,
["GitHub Noodles is in technical preview"](https://blog.github.com/changelog/2026-12-15-github-noodles-in-technical-preview/)
(15 Dec 2026), and the linked
[documentation](https://docs.github.com/github-noodles). Noodles is
invite-only, so this covers what GitHub has published, not hands-on use.

## What Noodles is

> "A noodle is a living workspace on GitHub built for humans and coding agents
> working together. Your notes, prototypes, whiteboards, decisions, and
> checklists live next to your repositories, so every decision carries its
> reasoning forward…"

What a noodle contains:

- **Decisions as a first-class primitive**: each has an owner, a deadline and
  "the reasoning behind it".
- **Clickable HTML prototypes**, so stakeholders can test ideas "before
  writing production code".
- **Shared Markdown pages**: start private, share when ready, refine with
  inline comments from the team and agents.
- **Checklists → GitHub issues**: approved plans are broken into tasks for
  teammates or agents and tracked "through to merged pull requests".
- **Doodle whiteboards** for flows and diagrams.
- **Agents**: Copilot in the browser drafts and reviews pages. Local coding
  agents connect through the Noodles plugin (an MCP server, tools and skills)
  to "read the workspace, pick up tasks, and post progress updates".

Availability: technical preview by invitation (waitlist). Copilot features use
GitHub AI Credits. GitHub positions it as the complement to being "the system
of record for code through commits, pull requests, reviews, and checks". It
records decisions, plans and prototypes **before and around** the code.

## What Loom is

A self-hosted head that observes AI coding agents (Claude Code, Codex, …)
running in tmux on your own machines over SSH. It shows the human, in one web
UI and over MCP:

- **Where each agent runs and what it is doing**: site, working directory,
  title, activity.
- **The thread of execution**: the turns, steps, commands and artifacts each
  agent produced, and when. It reads the agents' own transcripts
  incrementally, out of band.
- **Design-by-contract records**: a stenographer LLM infers each step's
  expected outcome without seeing the result. A deterministic checker verifies
  it against recorded effects and live read-only probes. Human invariants
  ("writes stay under cwd", "no force-push") are checked on every step.
- **One ordered event log** (head-assigned `seq`) for ad-hoc ordering queries
  across agents: "agent-10 pushed, CI ran, agent-20's workspace changed".

The human runs things from the web UI. Agents are not asked to plan or report
in-band.

## Side by side

| | GitHub Noodles | Loom |
|---|---|---|
| **Core question** | *What did we decide to build, and why?* | *What did each agent actually do, to which systems, and did it hold up?* |
| **Level** | Product/planning: requirements, decisions, prototypes, tasks → issues → PRs | Engineering/operations: prompts, tool calls, commands, file writes, commits, process/port/git state |
| **Source of truth** | Repositories plus the noodle workspace (docs, decisions, checklists) | The agents' runtime trajectories (transcripts), the live state of the hosts, and Loom's event log |
| **When it matters** | Before and while code is written; reviewed at PR time | While agents run and right after; incident review ("what changed at 14:02?") |
| **How agents take part** | **In-band**: agents read the workspace, pick up tasks and post progress updates | **Out of band**: agents are only observed; transcripts are read and summarized without spending agent time or tokens |
| **Structure** | Decisions (owner, deadline, reasoning), pages, checklists | Runs, turns, steps, effects, contracts (pre/post/invariant), checks with evidence |
| **Verification** | Human review of plans; code review and checks on PRs | Contract checks on each step, invariant violations within one scan, live probes |
| **Where it runs** | GitHub-hosted SaaS, tied to GitHub repos and Copilot | Self-hosted head on your network; agents on any SSH-reachable machine (GPU boxes, clusters) |
| **Agent coupling** | Copilot plus MCP plugin for local agents | Agent-agnostic. Currently Claude Code and Codex in tmux; MCP server for any client |
| **Cost model** | GitHub plan + AI Credits for Copilot features | Your own infrastructure + your stenographer endpoint, with a configurable token budget |

## Value proposition and users

**Noodles.** Its value is keeping *intent* (decisions, reasoning, prototypes,
plans) attached to the code that implements it, so humans and agents start
each loop with the full context. Its users are software product teams: PMs,
designers, engineers and stakeholders who already work in GitHub, assigning
planned work to people and to Copilot or other agents. The announcement speaks
of "teammates", "stakeholders" and "your team".

**Loom.** Its value is making autonomous agent work *legible and
accountable at the execution level*: which agent ran which command on which
box, what it produced, whether that matched what the step was meant to do,
and what broke an invariant. Nothing has to be installed in the agents, and
nothing leaves your infrastructure. Its users are engineers and operators
running several long-lived agents directly on servers, GPU nodes or clusters
(ML infrastructure, SRE/devops, research engineering). They want a cockpit
and flight recorder, not a planning board.

## How they fit together

They overlap little and fit together well. Noodles answers "should we and
what" up to the PR. Loom answers "what actually happened on the machines"
while agents work, including work that never becomes a PR (deployments,
experiments, cluster operations). The natural join is the **commit SHA**: a
Loom `git_commit` / `git_push` effect points at the commit a PR is built from.
A Loom turn's goal could link to the Noodles decision or checklist item that
asked for it.

Loom is also different from Gastown/beads, which is a coordination board
*for agents* (autonomous task claiming). Loom keeps the human as the
conductor and the agents as observed workers.
