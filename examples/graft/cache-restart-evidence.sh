#!/usr/bin/env bash
# cache-restart-evidence: prove the cache tier survives a restart and preloads.
#
# The dev-compare comparison uses the daemon tier (memory only). This script
# proves the regional tier (--tier cache) is durable and preloadable:
#
#   Act 1 — the daemon tier refuses a disk directory at startup: a per-node
#           tier is memory only by design, and a disk directory there is
#           refused, not silently ignored.
#   Act 2 — warm the disk-tier cache with development reads, kill the process
#           on purpose (SIGKILL, no graceful flush), restart it on the same
#           disk directory, and re-read. After the restart the reads are
#           served by the on-disk store — /stats shows disk_hits equal to the
#           memory misses and zero upstream fetches.
#   Act 3 — snapshot the branch to a seed file, start a fresh tier with the
#           seed preloaded, and re-read. The tier serves every object from
#           the seed: object_misses is 0 and every seeded object is served at
#           the first read, with no upstream object fetch.
#
# Usage: examples/graft/cache-restart-evidence.sh [WORKDIR] [--agents N]
#                                                  [--changes N] [--iterations N]
# WORKDIR defaults to a fresh temporary directory, kept after the run. The
# work directory must not contain spaces.
#
# Requires: the binaries from _build/bin (make build), git, jq and curl.
# Nothing is written outside the work directory; the processes are torn down
# on exit.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="${1:-$(mktemp -d)}"
if [ $# -gt 0 ]; then shift; fi

agents=5
changes=3
iterations=5
while [ $# -gt 0 ]; do
  case "$1" in
    --agents) agents="$2"; shift 2 ;;
    --changes) changes="$2"; shift 2 ;;
    --iterations) iterations="$2"; shift 2 ;;
    -h|--help) sed -n '2,27p' "${BASH_SOURCE[0]}"; exit 0 ;;
    *) echo "cache-restart-evidence: unknown argument: $1" >&2; echo "usage: $0 [WORKDIR] [--agents N] [--changes N] [--iterations N]" >&2; exit 2 ;;
  esac
done

if [[ "$work" == *" "* ]]; then
  echo "cache-restart-evidence: the work directory must not contain spaces: $work" >&2
  exit 2
fi
for binary in gitaly graft graft-cache graft-bench; do
  if [ ! -x "$repo_root/_build/bin/$binary" ]; then
    echo "cache-restart-evidence: binary missing or not executable: $repo_root/_build/bin/$binary" >&2
    echo "cache-restart-evidence: run 'make build' in $repo_root first" >&2
    exit 1
  fi
done
for tool in git jq curl; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "cache-restart-evidence: required tool not found: $tool" >&2
    exit 1
  fi
done

log() { printf '\n==> %s\n' "$*"; }

shared_token="cache-restart-$(date +%s)-${RANDOM}${RANDOM}"
metrics_port=$(( 49300 + RANDOM % 800 ))

mkdir -p "$work/bin" "$work/repos" "$work/run" "$work/cache-disk"

log "Copying binaries into the work directory"
for binary in gitaly graft graft-cache graft-bench; do
  cp "$repo_root/_build/bin/$binary" "$work/bin/$binary"
done

cat > "$work/config.toml" <<EOF
# Graft cache-restart-evidence configuration: a standalone Gitaly.
bin_dir = "$work/bin"
socket_path = "$work/run/gitaly.sock"
runtime_dir = "$work/run"

[auth]
token = "$shared_token"

[[storage]]
name = "default"
path = "$work/repos"

[graft]
standalone = true
EOF

cleanup() {
  for pid in ${cache_pid:-} ${gitaly_pid:-}; do
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  done
}
trap cleanup EXIT

wait_for_socket() {
  local socket="$1"
  for _ in $(seq 100); do
    [ -S "$socket" ] && return 0
    sleep 0.1
  done
  echo "socket $socket did not appear" >&2
  return 1
}

# The daemon tier refuses a disk directory: it is memory only by design, and
# a disk directory there is refused at startup, not silently ignored. The
# refusal happens before any serving, so a bounded foreground run is enough.
log "Asserting the daemon tier refuses a disk directory"
daemon_out="$work/daemon-refusal.log"
if timeout 10 "$work/bin/graft-cache" --listen "unix:$work/run/daemon-refusal.sock" \
    --upstream "unix:$work/run/gitaly.sock" --tier daemon --disk-dir "$work/cache-disk" \
    --token "$shared_token" > "$daemon_out" 2>&1; then
  echo "cache-restart-evidence: the daemon tier started with a disk directory — it must refuse" >&2
  exit 1
fi
if ! grep -q "only supported by the cache tier" "$daemon_out"; then
  echo "cache-restart-evidence: the daemon tier did not refuse the disk directory with the expected reason" >&2
  cat "$daemon_out" >&2
  exit 1
fi
cat "$daemon_out" | sed 's/^/  /'

log "Starting the standalone Gitaly"
"$work/bin/gitaly" serve "$work/config.toml" >"$work/gitaly.log" 2>&1 &
gitaly_pid=$!
wait_for_socket "$work/run/gitaly.sock"

log "Landing a small workload through the API ($agents agents x $changes changes)"
GRAFT_ADDRESS="unix:$work/run/gitaly.sock" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
  "$work/bin/graft-bench" --address "unix:$work/run/gitaly.sock" --token "$shared_token" \
    --repo demo.git --branch bench --backend sdk --create-repo \
    --agents "$agents" --changes "$changes" --conflict-rate 0 --seed 1 \
    --format table > "$work/land.log" 2>&1
tail -25 "$work/land.log" | sed 's/^/  /'

branch=bench
repo=demo.git

start_tier() {
  "$work/bin/graft-cache" \
    --listen "unix:$work/run/cache.sock" \
    --upstream "unix:$work/run/gitaly.sock" \
    --tier cache \
    --disk-dir "$work/cache-disk" \
    --max-bytes 268435456 \
    --token "$shared_token" \
    --metrics-addr "127.0.0.1:$metrics_port" >"$work/cache.log" 2>&1 &
  cache_pid=$!
  wait_for_socket "$work/run/cache.sock"
}

stats() {
  local out
  for _ in $(seq 50); do
    out=$(curl -sfS -m 1 "http://127.0.0.1:$metrics_port/stats" 2>/dev/null) && { printf '%s' "$out"; return 0; }
    sleep 0.1
  done
  echo "(stats unreachable — the metrics server may not have bound)" >&2
  return 1
}

reads() {
  "$work/bin/graft-bench" reads \
    --address "unix:$work/run/cache.sock" \
    --token "$shared_token" \
    --repo "$repo" --branch "$branch" \
    --iterations "$iterations" --format json
}

log "Starting the disk-tier cache"
start_tier

log "Warming the tier (reads through the tier)"
reads > "$work/reads-warm.json"
jq -r '"  warm run: median \(.median_duration / 1000000 | floor) ms, objects \(.objects), bytes \(.bytes)"' "$work/reads-warm.json"
warm_stats=$(stats)
echo "  /stats after the warm run:"
echo "$warm_stats" | jq -r '"    object_hits: \(.object_hits)\n    object_misses: \(.object_misses)\n    disk_hits: \(.disk_hits)\n    hit_rate: \(.hit_rate)"'

log "Killing the cache tier (SIGKILL — no graceful flush)"
kill -9 "$cache_pid" 2>/dev/null || true
wait "$cache_pid" 2>/dev/null || true
cache_pid=""
sleep 0.5

log "Restarting the tier on the same disk directory"
start_tier

log "Re-reading through the restarted tier"
reads > "$work/reads-restarted.json"
jq -r '"  restarted run: median \(.median_duration / 1000000 | floor) ms, objects \(.objects), bytes \(.bytes)"' "$work/reads-restarted.json"
restarted_stats=$(stats)
echo "  /stats after the restart reads:"
echo "$restarted_stats" | jq -r '"    object_hits: \(.object_hits)\n    object_misses: \(.object_misses)\n    disk_hits: \(.disk_hits)\n    hit_rate: \(.hit_rate)\n    memory_entries: \(.memory_entries)"'

disk_hits=$(echo "$restarted_stats" | jq -r '.disk_hits')
object_misses=$(echo "$restarted_stats" | jq -r '.object_misses')
object_hits=$(echo "$restarted_stats" | jq -r '.object_hits')

# A disk hit is still a miss of the in-memory LRU, so object_misses counts
# both disk-served and upstream-served objects. The restart proof is that
# every memory miss was served by the on-disk store, i.e. disk_hits equals
# object_misses and every read after the restart came from disk.
if [ "$disk_hits" -gt 0 ] && [ "$disk_hits" = "$object_misses" ]; then
  echo "cache-restart-evidence: the tier survives a restart: $disk_hits object reads served from the on-disk store (every memory miss came from disk; zero upstream fetches)"
  restart_ok=1
else
  echo "cache-restart-evidence: FAILED — expected disk_hits == object_misses > 0 after the restart" >&2
  echo "  disk_hits: $disk_hits, object_misses: $object_misses, object_hits: $object_hits" >&2
  restart_ok=0
fi

log "Taking a seed file of the branch for the second act"
snapshot_out="$work/demo.seed"
snapshot_line="$("$work/bin/graft-cache" snapshot \
  --upstream "unix:$work/run/gitaly.sock" \
  --token "$shared_token" \
  --repo "$repo" --rev "$branch" \
  --out "$snapshot_out")"
echo "  $snapshot_line"
snapshot_objects=$(echo "$snapshot_line" | sed -n 's/^snapshot: \([0-9]*\) objects.*/\1/p')
if [ -z "$snapshot_objects" ]; then
  echo "cache-restart-evidence: could not parse the snapshot report: $snapshot_line" >&2
  restart_ok=0
fi

log "Killing the tier before the seed act"
kill -9 "$cache_pid" 2>/dev/null || true
wait "$cache_pid" 2>/dev/null || true
cache_pid=""
sleep 0.5

log "Starting the tier with the seed preloaded (memory only — no disk directory)"
"$work/bin/graft-cache" \
  --listen "unix:$work/run/cache.sock" \
  --upstream "unix:$work/run/gitaly.sock" \
  --tier cache \
  --max-bytes 268435456 \
  --token "$shared_token" \
  --metrics-addr "127.0.0.1:$metrics_port" \
  --seed "$snapshot_out" >"$work/cache-seed.log" 2>&1 &
cache_pid=$!
wait_for_socket "$work/run/cache.sock"

log "Re-reading through the seeded tier"
reads > "$work/reads-seeded.json"
jq -r '"  seeded run: median \(.median_duration / 1000000 | floor) ms, objects \(.objects), bytes \(.bytes)"' "$work/reads-seeded.json"
seeded_stats=$(stats)
echo "  /stats after the seeded reads:"
echo "$seeded_stats" | jq -r '"    seeded_objects: \(.seeded_objects)\n    object_hits: \(.object_hits)\n    object_misses: \(.object_misses)\n    seeded_bytes: \(.seeded_bytes)\n    seed_corrupt: \(.seed_corrupt)"'

seeded_objects=$(echo "$seeded_stats" | jq -r '.seeded_objects')
seed_object_misses=$(echo "$seeded_stats" | jq -r '.object_misses')

echo
if [ "$restart_ok" -eq 1 ] && [ -n "$snapshot_objects" ] && [ "$seeded_objects" = "$snapshot_objects" ] && [ "$seed_object_misses" = "0" ]; then
  echo "cache-restart-evidence: OK — the tier survives a restart (act 1) and preloads from a seed at start (act 2): every object is served from the seed, no upstream object fetches"
  exit 0
fi
echo "cache-restart-evidence: FAILED — restart act: $restart_ok, seeded_objects=$seeded_objects (expected $snapshot_objects), seeded object_misses=$seed_object_misses (expected 0)" >&2
exit 1
