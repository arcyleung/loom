# Development loop

Run the repository-local watcher from the Loom directory:

```bash
scripts/loom-dev.sh
```

It builds the Go service, starts it on `0.0.0.0:4567`, and prints a fresh
login token. Changes to Go files, `hosts.yaml`, `go.mod`, `go.sum`, shell
scripts, or files under `static/` trigger a rebuild and restart. Each restart
prints a new token because tokens are generated at process startup.

The watcher keeps a failed build's current process running, so an incomplete
edit does not take the service down. Use `Ctrl-C` to stop both the watcher and
the Loom child process.

Options:

```bash
scripts/loom-dev.sh --config ./hosts.yaml --listen 0.0.0.0:4567
```

`LOOM_WATCH_INTERVAL` controls the polling interval in seconds; the default is
one second. `LOOM_DEV_RUNTIME_DIR` changes where the temporary binary is
written.
