# Docker Compose deployment

Compose starts the Loom backend and a self-hosted diagrams.net instance
together. The backend listens on port `4567`; diagrams.net listens on port
`8080` for the Notes workspace.

## Start

Create the ignored environment file and set a private login token:

```bash
cp .env.example .env
openssl rand -hex 32
# Put the generated value after LOOM_TOKEN= in .env.
```

The Loom container needs the SSH private keys and known-hosts file used by
`hosts.yaml`. By default Compose mounts `$HOME/.ssh` from the host into `/root/.ssh` in
the container; set `LOOM_SSH_DIR` when the keys are stored elsewhere:

```bash
LOOM_SSH_DIR="$HOME/.ssh" docker compose up --build
```

Open `http://<loom-host>:4567/login` and enter `LOOM_TOKEN` from `.env`.
Open the Notes tab after login; its embedded editor uses the Compose-published
diagrams.net service at port `8080`.

Stop the services with `Ctrl-C`, or run `docker compose down` from another
shell. The Compose file does not copy `.env` or SSH keys into the image.
