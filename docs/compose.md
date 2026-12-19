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

## Serve Loom under a URL path

If a reverse proxy publishes Loom under `/loom`, set `LOOM_HTTP_ROOT=/loom`
in `.env` and run `docker compose up -d` to apply the setting. Use the same
path as the proxy mount, for example Tailscale Funnel's `--set-path=/loom`.
Open `https://<proxy-host>/loom` to sign in. The public health and MCP paths
are then `/loom/api/v1/health` and `/loom/mcp`.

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
