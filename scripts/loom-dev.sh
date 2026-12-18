#!/usr/bin/env bash

# Rebuild and restart Loom when development inputs change. This intentionally
# uses only tools available on the base image (bash, find, sha256sum, and Go),
# so the development loop does not depend on a globally installed watcher.
set -Eeuo pipefail

repo_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
runtime_dir=${LOOM_DEV_RUNTIME_DIR:-"$repo_dir/.loom-dev"}
binary="$runtime_dir/loom"
log_file=${LOOM_DEV_LOG:-"$runtime_dir/loom.log"}
config_path=${LOOM_CONFIG:-./hosts.yaml}
listen_addr=${LOOM_LISTEN:-0.0.0.0:4567}
watch_interval=${LOOM_WATCH_INTERVAL:-1}
child_pid=

usage() {
	cat <<'EOF'
Usage: scripts/loom-dev.sh [--config PATH] [--listen ADDRESS]

Environment overrides:
  LOOM_CONFIG          default: ./hosts.yaml
  LOOM_LISTEN          default: 0.0.0.0:4567
  LOOM_WATCH_INTERVAL  default: 1 second
EOF
}

while (($#)); do
	case "$1" in

		--config)
			(($# >= 2)) || { echo "--config requires a path" >&2; exit 2; }
			config_path=$2
			shift 2
			;;
		--listen)
			(($# >= 2)) || { echo "--listen requires an address" >&2; exit 2; }
			listen_addr=$2
			shift 2
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			echo "unknown argument: $1" >&2
			usage >&2
			exit 2
			;;
	esac
done

cd -- "$repo_dir"
mkdir -p -- "$runtime_dir"
exec > >(tee -a "$log_file") 2>&1

snapshot() {
	find . \
		-path './.git' -prune -o \
		-path './.beads' -prune -o \
		-path './.codegraph' -prune -o \
		-path './.loom-dev' -prune -o \
		-path './.loom-dev' -prune -o \
		-type f \( \
			-name '*.go' -o \
			-name 'go.mod' -o \
			-name 'go.sum' -o \
			-name '.env' -o \
			-name '.env.example' -o \
			-name 'hosts.yaml' -o \
			-name '*.sh' -o \
			-path './internal/server/static/*' \
		\) -print0 | sort -z | xargs -0 sha256sum
}

stop_child() {
	if [[ -z "$child_pid" ]] || ! kill -0 "$child_pid" 2>/dev/null; then
		child_pid=
		return
	fi
	echo "stopping Loom (pid $child_pid)" >&2
	kill -TERM "$child_pid" 2>/dev/null || true
	for _ in {1..50}; do
		kill -0 "$child_pid" 2>/dev/null || break
		sleep 0.1
	done
	if kill -0 "$child_pid" 2>/dev/null; then
		kill -KILL "$child_pid" 2>/dev/null || true
	fi
	wait "$child_pid" 2>/dev/null || true
	child_pid=
}

build() {
	local next="$runtime_dir/loom.next.$$"
	echo "building Loom" >&2
	if ! /usr/local/go/bin/go build -o "$next" ./cmd/loom; then
		rm -f -- "$next"
		echo "build failed; keeping the current process" >&2
		return 1
	fi
	mv -f -- "$next" "$binary"
}

start_child() {
	"$binary" --config "$config_path" --listen "$listen_addr" &
	child_pid=$!
	echo "Loom started (pid $child_pid); edit a watched file to rebuild and restart" >&2
}

restart_child() {
	if build; then
		stop_child
		start_child
	fi
}

cleanup() {
	stop_child
}
trap cleanup EXIT INT TERM

build || exit 1
start_child
last_snapshot=$(snapshot)

while :; do
	sleep "$watch_interval"
	if [[ -z "$child_pid" ]] || ! kill -0 "$child_pid" 2>/dev/null; then
		wait "$child_pid" 2>/dev/null || true
		child_pid=
		echo "Loom exited; restarting" >&2
		restart_child
		last_snapshot=$(snapshot)
		continue
	fi
	current_snapshot=$(snapshot)
	if [[ "$current_snapshot" != "$last_snapshot" ]]; then
		last_snapshot=$current_snapshot
		echo "watched files changed; restarting Loom" >&2
		restart_child
	fi
done
