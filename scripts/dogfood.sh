#!/usr/bin/env bash
# dogfood.sh - ciproxy builds and tests itself.
#
# Usage:
#   scripts/dogfood.sh
#
# Builds ciproxy from this working tree, starts an ephemeral hub and worker on a
# free loopback port under a temporary CIPROXY_HOME each, then runs the
# project's own jobs from .ciproxy.yaml on the current commit:
#
#   1. run fast     (gofmt, vet, test)
#   2. run cross    (the five-target build)
#   3. run fast     again: it must be a cache hit (reason "cached")
#
# It assumes no ciproxy state on the host: it never reads or writes ~/.ciproxy,
# never uses port 7878, and removes everything it made (processes and the
# temporary directories) on every exit path. The Go toolchain's own caches are
# the one shared thing. Needs bash, git and go on PATH.
#
# When the working tree is dirty the runs use --dirty (a snapshot of the tree);
# say so in the output. Exit 0 when every check passed, 1 otherwise.
#
# Portable on purpose: bash 3.2, BSD and GNU userland.

set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"

for tool in git go; do
  command -v "$tool" >/dev/null 2>&1 || { echo "dogfood: $tool not found on PATH" >&2; exit 2; }
done

# Nothing from the host's ciproxy setup may leak in: the temporary homes decide.
unset CIPROXY_HOME CIPROXY_HUB_URL CIPROXY_TOKEN

tmp=$(mktemp -d "${TMPDIR:-/tmp}/ciproxy-dogfood.XXXXXX")
hub_home=$tmp/hub
worker_home=$tmp/worker
bin=$tmp/bin/ciproxy
hub_pid=
worker_pid=
failed=0

# stop_daemon PID: ask for a graceful exit (the worker cancels its jobs), then
# kill after 20 seconds.
stop_daemon() {
  local pid=$1 i
  [ -n "$pid" ] || return 0
  kill -TERM "$pid" 2>/dev/null || return 0
  for i in $(seq 1 100); do
    kill -0 "$pid" 2>/dev/null || { wait "$pid" 2>/dev/null || true; return 0; }
    sleep 0.2
  done
  kill -KILL "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
}

cleanup() {
  local status=$?
  trap - EXIT INT TERM
  if [ "$status" -ne 0 ]; then
    local f
    for f in hub worker; do
      if [ -f "$tmp/$f.log" ]; then
        echo "--- tail of the $f log" >&2
        tail -n 30 "$tmp/$f.log" >&2 || true
      fi
    done
  fi
  # The worker first: it may still be running a job against the hub.
  stop_daemon "$worker_pid"
  stop_daemon "$hub_pid"
  rm -rf "$tmp"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

say() { echo "== $*"; }

say "building ciproxy from $root"
mkdir -p "$tmp/bin"
CGO_ENABLED=0 go build -trimpath -o "$bin" ./cmd/ciproxy

say "writing the ephemeral config homes under $tmp"
CIPROXY_HOME=$hub_home "$bin" init --local >/dev/null

# Listen on port 0: the kernel picks a free port, so nothing collides with a
# hub on 7878 and there is no pick-then-bind race. The hub prints the address.
if ! grep -q 'listen: 127.0.0.1:7878' "$hub_home/config.yaml"; then
  echo "dogfood: init --local no longer writes 'listen: 127.0.0.1:7878'; update this script" >&2
  exit 1
fi
sed -e 's/listen: 127.0.0.1:7878/listen: 127.0.0.1:0/' "$hub_home/config.yaml" >"$hub_home/config.yaml.new"
mv "$hub_home/config.yaml.new" "$hub_home/config.yaml"
chmod 600 "$hub_home/config.yaml"

say "starting the hub"
CIPROXY_HOME=$hub_home "$bin" hub >"$tmp/hub.log" 2>&1 &
hub_pid=$!

addr=
for _ in $(seq 1 150); do
  kill -0 "$hub_pid" 2>/dev/null || { echo "dogfood: the hub exited at start" >&2; exit 1; }
  addr=$(sed -n 's/^ciproxy hub listening on //p' "$tmp/hub.log" | head -n 1)
  [ -z "$addr" ] || break
  sleep 0.2
done
[ -n "$addr" ] || { echo "dogfood: the hub did not print its address in 30s" >&2; exit 1; }
hub_url=http://$addr

# /healthz needs no token. curl is not assumed: bash's own /dev/tcp asks.
ready=0
for _ in $(seq 1 150); do
  kill -0 "$hub_pid" 2>/dev/null || { echo "dogfood: the hub exited at start" >&2; exit 1; }
  if { exec 3<>"/dev/tcp/${addr%:*}/${addr##*:}"; } 2>/dev/null; then
    printf 'GET /healthz HTTP/1.0\r\nHost: %s\r\n\r\n' "$addr" >&3
    if head -n 1 <&3 | grep -q ' 200'; then ready=1; fi
    exec 3<&- 3>&-
    [ "$ready" -eq 1 ] && break
  fi
  sleep 0.2
done
[ "$ready" -eq 1 ] || { echo "dogfood: $hub_url/healthz did not answer 200 in 30s" >&2; exit 1; }
echo "hub up at $hub_url"

# The worker has its own home: the hub URL, the worker token and its load limits.
# The defaults (stop accepting work below 2048 MB free memory) keep a shared
# machine usable, but on a small VM or container the worker would never accept
# the run and it would sit pending. This worker only runs this script's two
# jobs, so it takes work whatever the load.
mkdir -p "$worker_home/secrets"
chmod 700 "$worker_home/secrets"
cp "$hub_home/secrets/worker.token" "$worker_home/secrets/worker.token"
chmod 600 "$worker_home/secrets/worker.token"
printf 'worker:\n  {id: local, hub: "%s", token: "file:secrets/worker.token", slots: 1, max_cpu: 1, min_free_mem_mb: 1}\n' "$hub_url" >"$worker_home/config.yaml"
chmod 600 "$worker_home/config.yaml"

say "starting the worker"
CIPROXY_HOME=$worker_home "$bin" worker >"$tmp/worker.log" 2>&1 &
worker_pid=$!
for _ in $(seq 1 150); do
  kill -0 "$worker_pid" 2>/dev/null || { echo "dogfood: the worker exited at start" >&2; exit 1; }
  grep -q 'syncing with' "$tmp/worker.log" && break
  sleep 0.2
done
grep -q 'syncing with' "$tmp/worker.log" || { echo "dogfood: the worker did not start in 30s" >&2; exit 1; }

# Clients read the hub's home (its client token) and dial the discovered URL.
export CIPROXY_HOME=$hub_home CIPROXY_HUB_URL=$hub_url

dirty=
if [ -n "$(git status --porcelain=v1 --untracked-files=normal)" ]; then
  dirty=--dirty
  say "the working tree is dirty: running a snapshot of it (--dirty), not the commit"
else
  say "running commit $(git rev-parse --short HEAD)"
fi

# run_job NAME OUTFILE: one `ciproxy run`; logs stream to stderr, the final JSON
# object goes to OUTFILE. Sets $code.
run_job() {
  local job=$1 out=$2
  code=0
  # ${dirty:+...} keeps an empty value from becoming an empty argument.
  "$bin" run "$job" --json ${dirty:+"$dirty"} >"$out" || code=$?
}

say "ciproxy run fast"
run_job fast "$tmp/fast1.json"
echo "run fast: exit $code"
[ "$code" -eq 0 ] || failed=1

say "ciproxy run cross"
run_job cross "$tmp/cross.json"
echo "run cross: exit $code"
[ "$code" -eq 0 ] || failed=1

say "ciproxy run fast, again: it must be cached"
run_job fast "$tmp/fast2.json"
echo "run fast (second): exit $code"
[ "$code" -eq 0 ] || failed=1
if grep -Eq '"reason":[[:space:]]*"cached"' "$tmp/fast2.json"; then
  echo "second fast: cached"
else
  echo "second fast: NOT cached; final object:" >&2
  cat "$tmp/fast2.json" >&2
  failed=1
fi

if [ "$failed" -eq 0 ]; then
  say "dogfood passed"
else
  say "dogfood FAILED"
fi
exit "$failed"
