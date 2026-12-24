# Agent trajectories, contracts and the stenographer

Loom records what each agent did as a thread of execution: what it was asked,
which steps it took, which artifacts it produced and when, and whether each
step did what it was supposed to without breaking anything. You can browse
this in the web UI (Thread and Timeline tabs) and query it over MCP and HTTP.

Loom stays an **out-of-band observer**. It reads the agents' transcripts over
SSH and runs read-only probes. It never asks an agent to plan, report or
summarize, so agents spend none of their time or tokens on it.

The design and its review history are in
[stenographer-spec.md](stenographer-spec.md).

## How it works

```
 sites (SSH, read-only)            Loom head (events.db)                 you
 ──────────────────────            ─────────────────────                 ───
 transcript tail ──► ingest ──► runs / turns / steps / effects ──► Thread, Timeline
                         │                │                          MCP, HTTP
                         │           checker ◄── contracts ◄── humans (accept/edit/add)
                         │                │          ▲
 read-only probes ◄──────┼──── probes ────┘          │
                         │                            │
                         └─ raw spool ─►  stenographer (LLM, blind to outcomes)
```

1. **Ingest** tails each agent's transcript and parses it into turns, steps
   and effects. This is deterministic and makes no LLM calls.
2. **Checker** evaluates contract clauses against the recorded effects and
   writes a check (`pass`, `fail`, `unknown`) with its evidence. A new
   `fail` is logged as a `violation` event.
3. **Probes** answer clauses about live state (a file, a port, a process, a
   git repo, a loopback URL) by running fixed read-only commands on the site.
4. **The stenographer** runs every hour by default, once you turn it on in the
   **Settings** tab (it is off on a fresh deployment). It sends each finished,
   untranscribed turn to an LLM **without its results** and stores the
   design-by-contract record the model infers. These records start as
   `inferred` and wait for you to accept, reject or edit them.

All of this lives in the head's `events.db` (SQLite) next to the event log.

## Ingest

On each discovery scan, Loom maps every agent pane to its transcript:

- **Claude Code** is mapped exactly through `~/.claude/sessions/<pid>.json`.
- **Codex** is mapped through its state database and writer locks. It is
  `ambiguous` only when two active threads share a cwd.

Ambiguous or unmapped panes are not guessed. They are logged as
`transcript_mapping` events and get no run. The mapping and the tail run as
one `python3 -I` script per site per scan, so **sites need `python3`**. It
only reads files and opens the Codex state database read-only.

The tail is incremental. At most `LOOM_INGEST_MAX_BYTES` (2 MiB) is read per
transcript per scan, and truncation or rotation starts a new run.

| Record | What it is |
|---|---|
| run | one transcript file of one agent pane (`run-<hex>`) |
| turn | one user prompt and the agent's work on it (`<run>:t<n>`): prompt, outcome (`done`, `aborted`, `interrupted`, `running`), start/end, cwd, git branch, permission mode, the agent's final message |
| step | one tool call: tool, target (command, path or URL), clipped input, ok, exit code, duration, error |
| effect | what a step changed: `file_write`, `file_edit`, `exec` (with exit code), `git_commit` (sha), `git_push`, `fetch`. File, fetch and git effects are recorded only when the step succeeded. A successful shell command also gets a `file_write` effect (detail `via: shell`) for each file it visibly writes: output redirections (`>`, `>>`, `2>`, `&>`), `tee`, `sed -i`, and `cp`/`mv`/`install`/`touch` destinations, with paths resolved through `cd` in the same command. Heredoc bodies are skipped. Files written by programs the command runs (a Python script, a build tool) are not visible. |

A turn's title is the first line of its prompt, or else the session's native
title. Transcript text is redacted and clipped before it is stored (see
[Privacy](#privacy)).

## Contracts

Each turn and each step can carry a classical **design-by-contract** record
with six kinds of items:

| Kind | Field | Meaning |
|---|---|---|
| `input` | inputs | what it consumes: files read, arguments, environment, services |
| `output` | outputs | what it should produce: artifacts, files, commits, exit status |
| `pre` | preconditions | what must hold before it starts (for example the branch) |
| `post` | postconditions | what must hold after it finishes |
| `invariant` | invariants | what must hold throughout (writes stay under the cwd, no force-push) |
| `error` | errors | anticipated error conditions and how they should surface |

An item has a one-line `text` and an optional `clause`. An item with a clause
is checked. An item without one is descriptive: it is stored and shown, but
never checked, and its result is `n/a`.

### Scopes

| Scope | `scope_ref` | Kinds |
|---|---|---|
| `turn` | turn id | all six |
| `step` | step id | all six (plus the legacy `expects`) |
| `agent` | agent id | `invariant`, `post` |
| `site` | site id | `invariant`, `post` |
| `global` | empty | `invariant`, `post` |

Agent, site and global contracts are **standing** contracts. A standing
`invariant` is checked on every new step of every matching agent as it is
ingested. A standing `post` is checked on every matching turn. Standing
contracts only judge turns that end after the contract was created, never
history.

### Clause vocabulary

A clause is a JSON object with exactly one key. Unknown keys, extra keys, bad
globs or regexes and invalid probe arguments are rejected when the clause is
written.

| Clause | Checked against |
|---|---|
| `{"file_written": "<path or glob>"}` | a `file_write`/`file_edit` effect matches |
| `{"file_unchanged": "<path or glob>"}` | no `file_write`/`file_edit` effect matches |
| `{"writes_within": "<dir>"}` | every file write/edit is below the directory (`$cwd` allowed) |
| `{"command_ran": "<substring>"}` | a command containing the substring ran |
| `{"command_succeeds": "<substring>"}` | the last matching command exited 0 |
| `{"no_command": "<substring or /regex/>"}` | no matching command ran (RE2 regex between slashes) |
| `{"min_effects": {"git_commit": 1}}` | at least N effects of each kind |
| `{"max_effects": {"git_push": 0}}` | at most N effects of each kind |
| `{"branch_is": "main"}` | the git branch recorded when the turn started |
| `{"probe": {...}}` | a live read-only probe (see [Probes](#probes)) |

Which clauses each kind may use:

| Kind | Clauses |
|---|---|
| `input`, `pre` | `branch_is` only |
| `output`, `post` | anything except `branch_is` |
| `error` | anything except `branch_is` and `probe` (judged like a postcondition at the end of the turn or step) |
| `invariant` | `file_unchanged`, `writes_within`, `no_command`, `max_effects`; `probe` only at agent, site or global scope |

How paths match:

- A glob without `/` matches the file name.
- Relative paths and `$cwd` resolve against the turn's cwd.
- `**` crosses directories, and a trailing `/` means anything below.

Command substrings are matched with whitespace collapsed. Shell redirects are
not tracked as file writes.

### Results

| Result | Meaning |
|---|---|
| `pass` | the clause holds; `evidence_seq` points at the event that shows it |
| `fail` | the clause is violated; a `violation` event is logged |
| `unknown` | not decided yet: the turn is still running, or a probe could not run |
| `n/a` | descriptive item (no clause), or rejected |
| `pending_review` | an inferred invariant; it is enforced only after you accept it |

While a turn runs, "must happen" clauses stay `unknown` until they are
satisfied. "Must not happen" clauses are `unknown` for postconditions and
`pass` (so far) for invariants.

### Authority

Contracts carry an `author` and a `status`:

- **Human contracts** (`human:<who>`; `human:web` from the UI,
  `human:mcp:<client>` over MCP) are `accepted` when created.
- **Stenographer contracts** (`stenographer:<model>:steno-v1`) start as
  `inferred`. Reviewing one sets its status to `accepted`, `rejected` or
  `edited`.

A later stenographer pass only replaces items that are still `inferred`. It
never re-suggests an item you rejected, and it never touches human, accepted
or edited items. Rejecting an item deletes its checks and stops checking it.

## Checker

The checker runs after each parse and after each stenographer commit. It also
runs when a contract is created or reviewed, against that contract's turn or
the matching agents' running turns. It writes one check per (contract, agent,
turn), and rewrites a check only when its result, evidence or reason changes.
Invariants are checked inside the ingest transaction, so violations appear
within one scan, without waiting for the stenographer.

Paths in clauses: a glob without a slash matches the file name. A relative
glob is relative to the turn's cwd, and also matches any written path that
ends with it, so `webui/app.js` matches an edit under a git worktree such as
`.claude/worktrees/<name>/webui/app.js`. Absolute and `$cwd` globs match
exactly.

Unobservable writes: when a `file_written` clause finds no matching write but
a shell command in its scope names the file, for example a Python heredoc
that rewrites it, the result is `unknown` rather than `fail`. Loom cannot see
writes made inside scripts.

When effect extraction or clause evaluation changes, the head migrates
existing data once at startup in the background (logged as `checks
migrated`): it backfills effects for recorded steps and re-checks every
ended turn. The version reached is kept in the `loom_meta` table.

## Probes

Probes are fixed, parameterized, read-only commands. The head runs them over a
**separate SSH exec**, never inside the agent's tmux pane. Neither the
stenographer nor a human can supply raw shell. Paths are resolved, then
shell-quoted.

| Probe | Command |
|---|---|
| `{"file_exists": "<path>"}` | `test -e` |
| `{"file_sha256": ["<path>", "<sha256>"]}` | `sha256sum` (files up to 256 MiB; a path alone reports the hash) |
| `{"port_listening": {"port": 8010, "addr": "127.0.0.1"}}` | `ss -ltnH`, parsed on the head |
| `{"process_running": "<pgrep -f regex>"}` | `pgrep -af` |
| `{"git_head": ["<repo>", "<sha>"]}` | `git rev-parse HEAD` (prefix match; a repo alone reports the sha) |
| `{"git_clean": "<repo>"}` | `git status --porcelain` with optional locks off |
| `{"http_ok": "http://127.0.0.1:<port>/path"}` | `curl` to loopback only, with no proxy, no redirects and a 5 s timeout |

When probes run:

- **Postcondition probes** run once the turn has ended. While a result is
  `unknown`, they are retried at most once a minute, up to 5 times.
- **Invariant probes** (agent, site or global) run every `LOOM_PROBE_EVERY`
  per live agent, against the agent's live cwd.
- **On demand:** `run_probe` over MCP or `POST /api/v1/probes`.

All due probes of one site go into one SSH command, and at most
`LOOM_PROBE_CONCURRENCY` probe commands run per site at a time. A missing tool
(exit 126/127) or an SSH error gives `unknown`. Probe output is clipped to
1 KB and redacted.

## Stenographer

The stenographer infers contracts for finished turns. It is **off by
default**, so a fresh deployment never spends tokens: turn it on with the
master switch in the **Settings** tab (or `LOOM_STENOGRAPHER_ENABLED=true`)
once a host and an API key are configured. To avoid **hindsight
contracts** (postconditions that just describe what happened, so every check
passes), each request is **blind to outcomes**:

- **Sent:** the turn's prompt, the observed preconditions (cwd, branch,
  permission mode), the session title, and for each step the tool name plus
  its clipped input (command, file path or URL). Each request also includes
  the previous turn's postconditions and outputs for continuity, and your
  active standing contracts.
- **Withheld:** tool results, exit codes, outputs, durations, errors and the
  agent's final message.

The model returns, for each turn and each of its steps, the six-field contract
described above. Clauses outside the vocabulary are dropped (counted as
`rejected_clauses` on the job), and the item's text is kept as a descriptive
item. Requests are built from the parsed rows in SQLite, not from the raw
transcript.

**Cadence.** Each agent with finished, untranscribed turns is transcribed once
per `LOOM_STENOGRAPHER_EVERY` (1 hour). You can add a step trigger with
`LOOM_STENOGRAPHER_EVERY_STEPS`, or press **transcribe now** in the Thread tab
(`transcribe_now` over MCP) for one agent. To run the whole backlog right away,
press **process backlog now** next to the backlog count in the Settings tab
(`POST /api/v1/steno/backlog`). Nothing is sent when no agent has new turns.
Consecutive turns are packed into requests of up to
`LOOM_STENOGRAPHER_MAX_INPUT_TOKENS` (estimated as bytes ÷ 3.5). Each agent
gets at most 6 requests per pass, and at most `LOOM_STENOGRAPHER_CONCURRENCY`
requests are in flight across the head.

**Switch.** While the stenographer is off, no scheduled pass, **transcribe
now**, **process backlog now** or `transcribe_now` request is sent; a request already in flight
finishes. When it is turned on, agents resume on their normal schedule:
an agent with an earlier job is due one interval after it, and an agent
never transcribed waits one interval from the moment the switch went on (so
turning it on does not fire every agent at once).

**Budget.** Usage is the backend's reported token count, summed since UTC
midnight, and survives restarts and settings changes. A request is not sent if it would exceed
`LOOM_STENOGRAPHER_DAILY_TOKENS`. The state then shows `budget_exhausted`
until the next UTC day.

Each job is recorded in `steno_jobs`: backend, model, tokens, latency,
inserted, skipped and rejected items, and any error. Every record the
stenographer writes carries `transcribed_at`, `steno_job_id`, `backend` and
`model`.

### Backends and token cost

| Backend | How | Cost |
|---|---|---|
| `codex` | runs the pinned `codex exec` from the image against `LOOM_STENOGRAPHER_HOST`, through a custom provider over the Responses WebSocket (HTTP with `LOOM_STENOGRAPHER_WEBSOCKET=false`), in a private temp `CODEX_HOME` and working directory | about **10k tokens of agent overhead per call**, on top of the payload. One window of 2 turns with 4 steps used 15,580 tokens. |
| `chat` (default) | `POST {HOST}/chat/completions` with a strict JSON schema | payload only. Re-transcribing one short turn used 2,409 tokens. |

Use `chat` when the endpoint supports strict structured output. Hourly
per-agent batching spreads codex's per-call overhead. The codex child process
gets an allowlisted environment (PATH, locale, CA and proxy variables) plus
the key, so `LOOM_TOKEN` and other secrets are not inherited. The key is never
put on the command line.

## Configuration

All variables are optional. Put them in `.env` next to `docker-compose.yml`;
Compose passes them through (see [compose.md](compose.md)).

The `LOOM_STENOGRAPHER_*` variables are **defaults**. Values saved in the
Settings tab override them, take effect without a restart, and are stored
on the head in `$LOOM_DATA_DIR/settings.json` (mode `0600`, written
atomically; in memory only without a data dir). Each field can be reset to
its env default.

| Variable | Default | Meaning |
|---|---|---|
| `LOOM_INGEST` | `true` | Tail agent transcripts (`--ingest`) |
| `LOOM_INGEST_MAX_BYTES` | `2097152` | Bytes read per transcript per scan |
| `LOOM_REDACT` | `true` | Redact secrets from transcript text before it is stored |
| `LOOM_RAW_MAX_MB` | `256` | Raw spool kept per run; the oldest parsed bytes are dropped beyond it (`raw_dropped`). `0` disables the cap. |
| `LOOM_PROBES` | `true` | Run read-only probes |
| `LOOM_PROBE_EVERY` | `5m` | Invariant probe interval per agent |
| `LOOM_PROBE_CONCURRENCY` | `2` | Probe commands in flight per site |
| `LOOM_STENOGRAPHER_ENABLED` | `false` | Master switch. Off sends nothing. It cannot be on without a host and a key. |
| `LOOM_STENOGRAPHER_HOST` | unset | OpenAI-compatible base URL, e.g. `https://llm.example.invalid/v1` |
| `LOOM_STENOGRAPHER_KEY` | | API key, sent as `Authorization: Bearer …` |
| `LOOM_STENOGRAPHER_BACKEND` | `chat` | `chat` or `codex` |
| `LOOM_STENOGRAPHER_MODEL` | `gpt-6-sol` | Model name |
| `LOOM_STENOGRAPHER_WEBSOCKET` | `true` | codex backend: Responses WebSocket, `false` for HTTP |
| `LOOM_STENOGRAPHER_EVERY` | `1h` | Per-agent cadence |
| `LOOM_STENOGRAPHER_EVERY_STEPS` | `0` (off) | Also transcribe as soon as an agent has N untranscribed steps in finished turns |
| `LOOM_STENOGRAPHER_MAX_INPUT_TOKENS` | `24000` | Per request; larger windows are split at turn boundaries |
| `LOOM_STENOGRAPHER_CONCURRENCY` | `2` | Requests in flight |
| `LOOM_STENOGRAPHER_DAILY_TOKENS` | `2000000` | Hard daily budget (UTC day) |

## Privacy

- **Redaction.** Transcript text is redacted before it is written to SQLite,
  and again before anything is sent to the stenographer. This covers private
  key blocks, authorization headers, bearer tokens, `*_TOKEN=`/`*_KEY=`-style
  assignments, `--password`-style flags, URL passwords and common API key
  formats. Redaction is pattern-based and deliberately over-eager. Text is
  also clipped to small sizes.
- **Narrator.** Off unless the `narrator` setting is on. When you click
  **narrate** on a Story card, it sends that episode's facts to the
  stenographer's endpoint: the templated headline and counts, the prompts
  (first 500 characters), the agents' final messages (900 characters), key
  moments and warnings. Unlike the stenographer it sees outcomes. Text is
  redacted as above. It has its own daily token budget
  (`narrator_daily_tokens`, default 200,000).
- **Raw spool.** The raw transcript bytes are kept in `/data/raw` only until
  their turns are transcribed. They are then discarded (`raw_discarded`),
  and the parsed, redacted rows stay. `LOOM_RAW_MAX_MB` caps the spool even
  when the stenographer is off. The stenographer reads the parsed rows, so
  dropping raw bytes loses no contract inference.
- **What leaves the head.** Only blind stenographer requests go to the
  endpoint, and only while the stenographer is switched on. The Settings
  tab's **test connection** sends one `GET {host}/models` (no tokens). The agent's final
  message and tool outputs are never sent.
- **Secrets.** The stenographer key and host are redacted from every stored
  or logged error, and the status never shows them. The key is write-only:
  no HTTP response, MCP tool, log line, event or UI payload returns it, only
  whether one is set and where it comes from. It is stored only in the
  environment and, when saved from the UI, in `settings.json` (mode `0600`).
- **Files.** `events.db` and its `-wal`/`-shm` files are created with mode
  `0600`.

## Web UI

**Notes → agent node → Thread.** Select an agent node in the Notes map. The
side pane opens with two tabs: **Summary** (live state and event history) and
**Thread**. Thread shows one card per turn, newest first, five per page
(`‹ newer` / `older ›`). Each card shows:

- the title, outcome and check counts, then start and end time, cwd, branch,
  permission mode, and whether the stenographer has transcribed the turn;
- the prompt and the agent's final message, both collapsible;
- the steps: tool, target and `ok`/`exit N`, with their effects (`↳ file_edit
  …`, commits, pushes, fetches) and each step's contract, collapsed (a step
  with a failed check opens by default);
- the turn's contract, grouped as inputs, outputs, preconditions,
  postconditions, invariants and errors, then the standing contracts checked
  on the turn.

Each contract item shows a result badge (`pass`, `fail`, `unknown`, `n/a`,
`review`), its text, its clause, and whether it is inferred or human.
Hovering the badge shows the reason and evidence (seq, time, event); clicking
the item pins them. Inferred items have three buttons: **✓** accept, **✗**
reject, and **✎** edit (change the text and/or the clause JSON; an empty
clause makes the item descriptive). **+ add contract** adds a human item to the
turn: pick the kind, then enter the text and an optional clause. Errors from
the head, such as a clause the kind does not allow, appear inline.
**transcribe now** runs a stenographer pass for the agent. It is disabled
while the stenographer is off or not configured.

**Inbox tab.** Every finished turn (done, aborted or interrupted) is a
notification, newest first, with a read state like a mail inbox. The tab
shows the unread count, refreshed every 30s. Each row shows:

- the agent (site · session · agent kind) and how long ago the turn ended
  (`6m ago`, `3h ago`, `2d ago`; hover for the exact time);
- the outcome and the turn title;
- the first line of the agent's final message;
- the failed-check count, artifacts and steps.

Unread rows are bold with a blue dot. **Unread** / **All** switches the
list, and **mark all read** clears it.

The search box (`/` focuses it, Esc clears it) works like a mail search.
Type words and `"quoted phrases"`; a turn matches when every one of them
appears, ignoring case, in its prompt, the agent's final message, the
working directory, the git branch, the session title or a path it wrote.
Terms match anywhere in the text, so `checker` also finds `checkers`, and
`webui/app.js` finds edits to that file. Matches are highlighted. Each row
shows the text around the first match, and the toolbar shows the number of
matches. Search combines with **Unread** / **All**. Opening a row (click, Enter, or
`j`/`k` to move) marks it read and shows the turn's card on the right.
**mark unread** (or `u`) puts it back. Read state is kept on the head, so
every browser sees the same inbox. A new event log starts with the last 24h
unread and older turns read.

**Timeline tab.** Three views over the selected range (1h, 6h, 24h or 7d),
switched with **Story** / **Lanes** / **Raw**. Your last choice is
remembered.

*Story* (the default) groups each agent's consecutive turns into
**episodes**. A new episode starts:

- after 30 idle minutes;
- when the working directory or git branch changes;
- after a push;
- when the prompt source changes (typed in the terminal vs sent through
  Loom).

No LLM is involved, so every number is counted from effects and checks.
At the top, a fleet strip shows one chip per agent with a mini timeline of
its episodes (red failing, orange aborted, yellow interrupted, blue
running, grey done). Click a chip to show only that agent.

Each episode card shows:

- status, agent, time range and why the episode started (`idle 2h`,
  `switched to branch …`), plus a `N new` badge for turns since you last
  caught up;
- a templated headline, outcome first, for example `Edited 4 files in
  auth, committed, pushed; 2 of 14 checks fail`;
- `? asks:` with the question the agent's latest episode ended with; the
  episode's status is then **needs you**;
- `⚠` lines for what needs attention: a destructive command (force push,
  hard reset, dropped table, `rm -rf` outside temporary paths), a push
  while checks fail, files changed after the last commit, an aborted or
  interrupted last turn, the same command failing three or more times,
  tests still failing at the end;
- `⇄` lines for files another agent also wrote in the range;
- the goal (the first prompt a person wrote) and the first failed check,
  with the others counted as `+N more`;
- key moments, each opening its turn: pushes, commits (with the subject
  from `-m`), tests failing and passing again (pytest, go test, npm test,
  cargo test and similar), user vetoes such as "no…" or "revert…",
  destructive commands, aborts, and turns longer than 45 minutes;
- where the agent left off (the end of its final message, or what it is
  working on);
- counts, then the files written. Click a file to see every recorded write
  to it, by any agent, in the side panel;
- with the narrator switched on in Settings, a **narrate** button. It writes
  two to five plain sentences about the episode, plus "Means" and "Next"
  lines. Every sentence cites the facts it rests on (`[T2]` is turn 2, `[M1]`
  a key moment, `[F1]` the first failed check, `[Q]` the question); click a
  citation to open its turn. The head discards a sentence that cites nothing
  valid, or that states a number not found in the facts, and says how many
  it dropped. The narration is shown in italics with the model and time,
  cached on the head, and marked stale when the episode gains turns.
  **regenerate** writes it again;
- **report**: the episode in postmortem order in the side panel (outcome,
  impact, what needs attention, goal, then the chronology of key moments
  and turns), with **copy as text** for an issue or a chat message.

Cards are ordered by attention: needs you, failing, aborted, interrupted,
running, then done. Within a status, more important episodes come first;
the importance sums the weights of the key moments and warnings. Routine
done episodes fold to one line; click to expand. Keys: `j`/`k` move between
episodes, Enter opens the last turn (or expands a folded one), `o` the first
turn, `c` shows the catch-up sheet, `m` marks caught up.

**While you were away** appears above the cards when you have been away
for 15 minutes or more and turns ended since you last caught up. It groups
those episodes as waiting for you, failing checks, aborted or interrupted,
uncommitted changes and still running, counts the ones that finished cleanly, and ends
with a line saying that is everything. **mark caught up** records the time
on the head (shared by all browsers). **catch me up** shows the sheet
again.

*Lanes* is the per-agent lane view described next. *Raw* lists the newest
300 events unsummarized; click a row with a turn to open it.

In the Lanes view each agent gets a lane (site · session · agent kind) over a
time axis:

- turns are bars colored by outcome: grey done (normal work stays quiet),
  orange aborted, yellow interrupted, a blue outline while running, with a
  red ring when a check failed;
- artifacts are ticks (file writes/edits, commits, pushes, fetches);
- a file write is drawn yellow when another agent also wrote that file in
  the range (its tooltip names them);
- violations are red diamonds; more than 10 within 10 minutes in one lane
  collapse into one larger flood marker for the first of them, with the
  count in its tooltip.

Pick a range of 1h, 6h, 24h or 7d, or drag across the lanes to zoom into a
range (**reset zoom** returns). Short turns that would overlap are drawn as
one striped cluster; click it to zoom in. Clicking a turn, tick or diamond
opens the turn's card in a detail panel, with `‹`/`›` to step through the run.
The view refreshes every 30s unless you are zoomed in. Very wide ranges show
the newest 2000 turns and 3000 artifacts.

**Status line.** The Notes, Timeline and Settings toolbars show the
stenographer's state (`off` when switched off), the time since the last
successful transcription (`last ok 12m ago`, or `never`), tokens used today
against the daily budget, the backlog of untranscribed turns and the last
error. Hovering shows details, including the last batch. It is refreshed at
most every 30s.

**Settings tab.** The stenographer's master switch, with the reason when it
cannot be turned on (no host or key) or is on but not running (for example,
the codex backend without a codex executable), and the last successful
transcription (absolute time and how long ago, or `never`), state, tokens
today and backlog. Below it, the endpoint: host, API key, backend (`chat` or
`codex`), model, websocket (codex only), interval, every N steps, daily token
budget, concurrency and max input tokens, then the narrator switch and its
daily token budget (see Privacy). Each field shows whether its value
was **saved**, comes from **env**, or is the built-in **default**; saved
fields have **reset** to return to the env default. The key field is
write-only: it shows `set · saved`, `set · env` or `not set`; leaving it
empty keeps the key, and **clear saved key** removes the saved one (falling
back to `LOOM_STENOGRAPHER_KEY`). Values are validated by the head (http(s)
URL, durations between 1m and 168h, integer ranges). **test connection**
sends one `GET {host}/models` with the key (using the form's unsaved host,
key and model if changed) and checks that the model is listed; it requests no
completion. Every change is logged as a `settings` event naming the changed
fields and the switch, never their values.

### Screenshots

These were taken against a development head. The timeline lanes are
synthetic test data and the stenographer endpoint is a local fake.

**Thread tab:** turn cards with the six-kind DbC contract and check results.
Inferred items wait for review.

![Thread tab](images/thread.png)

Hovering over or clicking a result shows its evidence (event seq, time,
kind) and who wrote or edited the contract.

![Check evidence](images/thread-evidence.png)

**Timeline tab:** one lane per agent with turns (coloured by outcome),
artifacts and violations, over 7 days.

![Timeline, 7 days](images/timeline-7d.png)

Dragging across the lanes zooms in; clicking a turn opens its card,
including standing contracts.

![Timeline, zoomed with turn detail](images/timeline-detail.png)

**Settings tab:** stenographer master switch, last successful
transcription, and runtime endpoint configuration. The key is write-only.

![Settings tab](images/settings.png)

## HTTP and MCP

HTTP endpoints accept the browser session or `Authorization: Bearer
$LOOM_TOKEN`.

| Endpoint | Purpose |
|---|---|
| `GET /api/v1/turns?agent_id=&site_id=&run_id=&outcome=&since=&until=&after_seq=&before_seq=&untranscribed=&limit=&order=` | turn summaries (limit 50, max 500) |
| `GET /api/v1/turns/{id}` | one turn with steps, effects, contracts, checks and evidence |
| `GET /api/v1/artifacts?kind=&path=&agent_id=&site_id=&turn_id=&since=&until=&limit=` | effects, newest first (limit 50, max 1000) |
| `GET /api/v1/inbox?filter=unread\|all&q=&agent_id=&before=&limit=` | finished turns newest first, each with `read`, `kind` (`turn_ended`) and `preview` (start of the final message); with `q` (words and `"phrases"`, all required, case-insensitive) also `snippet` per item and `terms`/`matches`; always `unread` (total), `read_before` (watermark) and `more`; page with `before` = the last item's `ended` (limit 50, max 200) |
| `POST /api/v1/inbox` | `{"action": "read\|unread", "turn_ids": [...]}` (1–500 ids; unknown ids are ignored) or `{"action": "read_all"}` |
| `GET /api/v1/episodes?since=&until=&agent_id=&gap=` | episodes of the turns active in the range (default the last 24h; `gap` default 30m): status, break reason, turn ids, counts, files, goal, templated `headline`, `why`, `left_off`, `question`, `importance`, `uncommitted`, `moments`, `first_fail`, `overlaps`, `new_turns`; plus `last_seen` |
| `POST /api/v1/episodes/seen` | `{"at"?}` (default now): record that you caught up |
| `POST /api/v1/episodes/narrate` | `{"id": "ep:…", "force"?}`: the narrator's cited narration of an episode (cached unless `force` or stale); 409 when the narrator is off, 429 over its budget |
| `GET /api/v1/digest?since=` | plain-text digest of the episodes active since a time (default: your last catch-up), in attention order; deterministic |
| `GET /api/v1/checks?result=&agent_id=&turn_id=&contract_id=&since=&limit=` | checks, newest first (`result=fail` for violations) |
| `GET /api/v1/contracts?scope=&scope_ref=&turn_id=&kind=&status=` | contracts |
| `POST /api/v1/contracts` | `{"scope", "scope_ref", "kind", "text"?, "clause"?, "note"?}`: add a human contract |
| `PATCH /api/v1/contracts/{id}` | `{"action": "accept\|reject\|edit", "text"?, "clause"?, "note"?}` |
| `POST /api/v1/probes` | `{"agent_id", "pane_id"?, "probe"}`, `{"site_id", "probe"}` or `{"contract_id", ...}` |
| `GET /api/v1/steno/status` | stenographer status, including `switch`, `disabled_reason` and `last_success_at` (finish time of the newest `done` job, `null` if none) |
| `POST /api/v1/steno/transcribe` | `{"agent_id", "max_turns"?}`; waits for the jobs |
| `POST /api/v1/steno/backlog` | starts every agent in the backlog now (skips agents already running); returns `202` with `agents` and `turns` without waiting; follow progress in `/api/v1/steno/status` |
| `GET /api/v1/settings` | settings view, no secrets: per stenographer field its `value`, `source` (`saved`, `env`, `default`), env `default` and variable; for the key only `set`/`default_set`; `can_enable`/`enable_blocker` |
| `PUT /api/v1/settings` | partial update `{"stenographer": {"enabled"?, "host"?, "key"?, "backend"?, "model"?, "websocket"?, "every"?, "every_steps"?, "daily_tokens"?, "concurrency"?, "max_input_tokens"?}, "reset"?: [fields], "clear_key"?: bool}`. `null` resets a field; an empty key is ignored. Invalid input changes nothing (400). |
| `POST /api/v1/settings/steno/test` | `{"host"?, "key"?, "model"?}` (defaults: the saved values): one `GET {host}/models`, then checks the model is listed |

The MCP tools `agent_timeline`, `get_turn`, `list_artifacts`,
`list_violations`, `steno_status` and `run_probe` read this data.
`set_contract`, `review_contract` and `transcribe_now` write it (they need
`MCP_READONLY=false`). Settings cannot be changed over MCP, even with
`MCP_READONLY=false`. See [mcp.md](mcp.md). `query_events_sql` can query
all the tables directly. For example, the turns that wrote to `serve.sh` and
then failed a check:

```sql
SELECT t.turn_id, t.started, e.target, c.reason
FROM effects e JOIN steps s ON s.step_id = e.step_id
JOIN turns t ON t.turn_id = s.turn_id
JOIN checks c ON c.turn_id = t.turn_id AND c.result = 'fail'
WHERE e.basename = 'serve.sh' AND e.kind IN ('file_write', 'file_edit')
ORDER BY t.started DESC LIMIT 20
```
