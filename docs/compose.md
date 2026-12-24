# Docker Compose deployment

Compose starts the Loom backend, which listens on port `4567`. The Notes
workspace is a Mind Elixir mind map served by Loom itself, so no separate
diagram service is needed.

## Start

Create the ignored environment file and set a private login token:

```bash
cp .env.example .env
openssl rand -hex 32
# Put the generated value after LOOM_TOKEN= in .env.
```

The Loom container needs the SSH private keys and known-hosts file used by
`hosts.yaml`. By default Compose mounts `$HOME/.ssh` from the host read-only
into `/mnt/ssh`, and the container entrypoint stages a `root`-owned copy with
strict permissions into `/root/.ssh`; set `LOOM_SSH_DIR` when the keys are
stored elsewhere. If the host uses an HTTPS proxy with a private CA, set
`LOOM_CA_CERT` to that certificate so the image build can download Alpine and
Go dependencies:

```bash
LOOM_SSH_DIR="$HOME/.ssh" \
LOOM_CA_CERT="/path/to/proxy-ca.crt" \
docker compose up --build
```

The CA is mounted only as a BuildKit secret and is not copied into the final
image. On hosts without a private proxy CA, omit `LOOM_CA_CERT`. If the proxy
re-signs traffic with more than one CA (for example a corporate CA plus a
"Squid SSL Bump" CA), put all of them in that one file.

## Notes chat (Codex)

The image bundles the Codex CLI (pinned in the `Dockerfile` by version and
checksum), which the Notes chat uses to edit the mind map. At runtime Compose:

- mounts the host Codex home (`LOOM_CODEX_HOME`, default `$HOME/.codex`)
  read-write at `/root/.codex`, so the container uses the same `config.toml`
  provider settings and `.env` as Codex on the host;
- passes `OPENAI_API_KEY` from the environment running `docker compose`;
- mounts the host trust store (`LOOM_CA_BUNDLE`, default
  `/etc/ssl/certs/ca-certificates.crt`) so HTTPS through an intercepting proxy
  is trusted;
- uses host networking, so a proxy that Codex reaches at `127.0.0.1` (such as
  a local cntlm) works the same inside the container. Loom therefore listens
  directly on host port `4567`.

If Codex is unavailable the chat falls back to simple local commands and shows
the Codex error under the reply.

Open `http://<loom-host>:4567/login` and enter `LOOM_TOKEN` from `.env`.
Open the Notes tab after login. The Notes graph is hosted on the head in the
`loom-data` volume (`/data/notes.json`), so every browser and MCP client sees
the same graph, and edits made elsewhere appear live. The head keeps live site
and agent nodes (with each agent's working directory) in sync; notes attached
to a session that disappears are kept and marked `offline`. Select an agent or
site node for its summary and event history (`/data/events.db`). Press Ctrl+F
to search topics, notes, tags, paths and the event log.

The head also serves an MCP endpoint at `/mcp`, read-only by default; see
[mcp.md](mcp.md).

## Uploading files to an agent

Drag one or more files from your desktop onto an agent (or a session or pane
in the tmux view) in the left sidebar. The row is highlighted while you hover;
the files go to that agent's current working directory, which the head takes
from its latest discovery scan (hover a row to see it). A line under the tree
shows progress and then, per file, the result; click it to dismiss.

The head streams the upload into a private temp directory (`mktemp`, mode
0700) and copies it to the site with `scp` over the same SSH key, known-hosts
file and connection-sharing socket as discovery, via a fresh `/tmp/loom-upload.*`
directory on the site. Then each file is created with noclobber in the agent's
directory. Both temp directories are always removed.

- An existing file is never overwritten; that file is reported as `exists`
  and the others are still copied.
- One upload is limited to 100 MB and 64 files. Names must be plain file
  names (no `/`, `\`, `.`, `..` or control characters). Folders are skipped.
- Each upload is recorded in the event log as kind `upload` (site, agent,
  cwd, file names, sizes and outcomes; never file contents).

| Endpoint | Purpose |
|---|---|
| `POST /api/v1/sites/{site}/upload?socket_id=&pane_id=` | multipart body with one or more `file` parts; copies them into the agent pane's cwd. Returns `results: [{name, size, status: uploaded\|exists\|error, error?}]` and `cwd`; `404` for an unknown pane, `409` when its cwd is not known yet, `413` over the size limit (nothing is copied), `502` when the copy to the site failed |

## Trajectories and the stenographer

By default the head also tails each agent's transcript over SSH (read-only;
sites need `python3`) into turns, steps and effects in `/data/events.db`,
checks contracts against them and runs read-only probes. Select an agent node
in the Notes tab and open its **Thread** tab, or open the **Timeline** tab, to
browse them.

The stenographer, which infers a design-by-contract record for each finished
turn with an LLM (blind to the turn's results), is **off by default**, so a
fresh deployment spends no tokens. Configure it in the UI's **Settings** tab:
enter the endpoint's host and API key, press **test connection** (one
`GET /models`, no tokens), save, and flip the master switch. Changes apply
without a restart and are kept in `/data/settings.json` (mode `0600`). The API
key is write-only: the UI only shows whether one is set.

`.env` can provide defaults, which saved settings override:

```bash
LOOM_STENOGRAPHER_HOST=https://llm.example.invalid/v1
LOOM_STENOGRAPHER_KEY=...
# chat (the default) is much cheaper; codex adds about 10k tokens per call.
LOOM_STENOGRAPHER_BACKEND=chat
# Start with the switch on (default false).
LOOM_STENOGRAPHER_ENABLED=true
```

Compose passes every `LOOM_INGEST*`, `LOOM_REDACT`, `LOOM_RAW_MAX_MB`,
`LOOM_PROBE*` and `LOOM_STENOGRAPHER_*` variable through; empty values keep
the defaults. The codex backend uses the Codex CLI already in the image with a
private, temporary Codex home, so it does not touch the Notes chat's
configuration. See [trajectories.md](trajectories.md) for every variable, the
token costs and what is stored or sent.

Stop the services with `Ctrl-C`, or run `docker compose down` from another
shell. The Compose file does not copy `.env` or SSH keys into the image.
