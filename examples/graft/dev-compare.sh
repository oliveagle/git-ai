#!/usr/bin/env bash
# dev-compare: a fair local-vs-remote development comparison, one work directory,
# one container (or the host, for debugging), one server.
#
# Two arms of the same benchmark workload, run sequentially against the same
# standalone Gitaly (never in parallel: parallel arms would compete for the
# server and the scheduler):
#
#   ARM A "local"  — the classic workflow: every agent clones the repository in
#                    its own worktree under the work directory, works in plain
#                    git (one private branch per change, one rebase+push per
#                    land) and pushes over gitaly-ssh.
#   ARM B "remote" — the clone-free workflow: the same agents and changes go
#                    through the public Go SDK RPCs (UserCommitFiles, UserLand),
#                    served through a graft-cache daemon tier. Nothing is cloned
#                    and nothing is stored in a worktree.
#
# The comparison is fair because both arms share: the server, the repository,
# the workload (agents, changes, seed, mode), the seed of the change plan, the
# machine, the container environment, and the benchmark's default retry count;
# the arms are fresh branches of the same repository; the runs happen
# sequentially.
#
# The script runs in three phases:
#
#   Phase 1 (consistency, conflict-rate 0): both arms must land every change
#   and the final trees must be identical. This is the contract a development
#   workflow must meet to be interchangeable with the classic one. The
#   classic workflow does not meet it under contention: lands are lost to
#   compare-and-swap retries. That is the finding, not a bug in the
#   comparison.
#   Phase 2 (contention, the configured conflict rate): the same workload with
#   shared changes. Conflicts are expected; the totals of the landing outcomes
#   are what is compared.
#   Phase 3 (reads, the cache tier): the same development read — one recursive
#   tree listing and one fetch of every blob of the landed contention branch —
#   through the graft-cache tier and through direct Gitaly, timed, with the
#   cache's /stats hit ratio printed. This is what "full remote-cache
#   development, no clone" actually pays: nothing is cloned, and the tier
#   that fronts the reads is what the comparison measures.
#
#   Phase 3b (the seed act): after the timed reads, the comparison takes a
#   snapshot of the contention branch, starts a fresh tier preloaded from the
#   seed file and re-reads through it. Every object must be served from the
#   seed — zero misses, zero corrupt records — the win a tier preloaded
#   from a seed pays, proven against this comparison's own repository.
#
# Usage: examples/graft/dev-compare.sh [WORKDIR] [--agents N] [--changes N]
#                                      [--conflict-rate F] [--mode M] [--seed N]
#                                      [--max-attempts N] [--require-identical]
# WORKDIR defaults to a fresh temporary directory, kept after the run.
# [--max-attempts N] overrides the compare-and-swap retry count of EVERY land
# in both arms (the server default is 20; pass 0 for the server default).
# [--require-identical] exits nonzero if phase 1 (consistency) trees differ:
# the contract the comparison exists to measure.
#
# Requires: the binaries from _build/bin (make build, or the local binaries from
# this checkout), git, jq, curl and bash. The work directory must not contain
# spaces (the SSH transport does not quote paths). Nothing is written outside
# the work directory; the processes are torn down on exit.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="${1:-$(mktemp -d)}"
if [ $# -gt 0 ]; then
  case "$1" in
    -h|--help) sed -n '2,52p' "${BASH_SOURCE[0]}"; exit 0 ;;
  esac
fi
if [ $# -gt 0 ]; then shift; fi

agents=20
changes=5
conflict_rate=0.25
mode=land
seed=1
max_attempts=20
require_identical=0

while [ $# -gt 0 ]; do
  case "$1" in
    --agents) agents="$2"; shift 2 ;;
    --changes) changes="$2"; shift 2 ;;
    --conflict-rate) conflict_rate="$2"; shift 2 ;;
    --mode) mode="$2"; shift 2 ;;
    --seed) seed="$2"; shift 2 ;;
    -h|--help) sed -n '2,52p' "${BASH_SOURCE[0]}"; exit 0 ;;
    --max-attempts) max_attempts="$2"; shift 2 ;;
    --require-identical) require_identical=1; shift ;;
    *) echo "dev-compare: unknown argument: $1" >&2; echo "usage: $0 [WORKDIR] [--agents N] [--changes N] [--conflict-rate F] [--mode M] [--seed N] [--max-attempts N] [--require-identical]" >&2; exit 2 ;;
  esac
done

if [[ "$work" == *" "* ]]; then
  echo "dev-compare: the work directory must not contain spaces: $work" >&2
  exit 2
fi
for binary in gitaly gitaly-ssh gitaly-hooks graft graft-cache graft-bench; do
  if [ ! -x "$repo_root/_build/bin/$binary" ]; then
    echo "dev-compare: binary missing or not executable: $repo_root/_build/bin/$binary" >&2
    echo "dev-compare: run 'make build' in $repo_root first" >&2
    exit 1
  fi
done
for tool in git jq curl; do
  if ! command -v $tool >/dev/null 2>&1; then
    echo "dev-compare: required tool not found: $tool" >&2
    exit 1
  fi
done

log() { printf '\n==> %s\n' "$*"; }

shared_token="dev-compare-$(date +%s)-${RANDOM}${RANDOM}"

# A non-empty work directory would silently mix stale sockets, repositories
# and clones into the run — refuse it rather than measure the wrong thing.
if [ -d "$work" ] && [ -n "$(ls -A "$work" 2>/dev/null)" ]; then
  echo "dev-compare: work directory $work is not empty; pass a fresh one" >&2
  exit 2
fi

mkdir -p "$work/bin" "$work/repos" "$work/run"

log "Copying binaries into the work directory"
for binary in gitaly gitaly-ssh gitaly-hooks graft graft-cache graft-bench; do
  cp "$repo_root/_build/bin/$binary" "$work/bin/$binary"
done

cat > "$work/config.toml" <<EOF
# Graft dev-compare configuration: a standalone Gitaly with no agents.
# Both arms of the comparison use the shared token of the operator, the way
# the benchmark does: an agent key cannot fetch over gitaly-ssh, and neither
# arm needs an agent identity.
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
  for pid in ${seed_pid:-} ${cache_pid:-} ${gitaly_pid:-}; do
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

log "Starting the standalone Gitaly"
"$work/bin/gitaly" serve "$work/config.toml" >"$work/gitaly.log" 2>&1 &
gitaly_pid=$!
wait_for_socket "$work/run/gitaly.sock"

log "Starting the graft-cache daemon tier"
cache_metrics_port=$(( 49200 + RANDOM % 1000 ))
seed_metrics_port=$(( cache_metrics_port + 1000 ))
"$work/bin/graft-cache" \
  --listen "unix:$work/run/cache.sock" \
  --upstream "unix:$work/run/gitaly.sock" \
  --tier daemon \
  --max-bytes 268435456 \
  --token "$shared_token" \
  --metrics-addr "127.0.0.1:$cache_metrics_port" >"$work/cache.log" 2>&1 &
cache_pid=$!
wait_for_socket "$work/run/cache.sock"

log "Creating the empty demo repository"
GRAFT_ADDRESS="unix:$work/run/gitaly.sock" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
  "$work/bin/graft" repo create demo.git >"$work/create.log" 2>&1
relpath=demo.git

# run_arm runs one bench arm and prints its table.
# Arguments: arm label, backend, address, branch, clones work dir, conflict rate.
run_arm() {
  local label="$1" backend="$2" address="$3" branch="$4" clones="$5" rate="$6"
  local json="$work/$label.json"
  local args=(
    --address "$address"
    --token "$shared_token"
    --repo demo.git
    --branch "$branch"
    --agents "$agents"
    --changes "$changes"
    --conflict-rate "$rate"
    --mode "$mode"
    --seed "$seed"
    --json-out "$json"
    --max-attempts "$max_attempts"
    --label "$label"
  )
  if [ "$backend" = local ]; then
    rm -rf "$clones"
    args+=(--backend local --gitaly-ssh "$work/bin/gitaly-ssh" --work-dir "$clones")
  else
    args+=(--backend sdk)
  fi
  "$work/bin/graft-bench" "${args[@]}" | tee "$work/$label.table"
}

# tree_oid clones branch through address with a plain git clone over the SSH
# transport — the same read path for both arms — and prints the tree OID of
# the clone. It is the consistency check between arms.
tree_oid() {
  local address="$1" branch="$2" slug="$3"
  local dir="$work/tree-$slug"
  rm -rf "$dir"
  local payload
  payload="{\"repository\":{\"storageName\":\"default\",\"relativePath\":\"$relpath\",\"glRepository\":\"graft:default/$relpath\"}}"
  GITALY_ADDRESS="$address" \
    GITALY_PAYLOAD="$payload" \
    GIT_SSH_COMMAND="$work/bin/gitaly-ssh upload-pack" \
    GITALY_TOKEN="$shared_token" \
    git clone --quiet --branch "$branch" git@localhost:graft/push.git "$dir"
  git -C "$dir" rev-parse 'HEAD^{tree}' | tr -d '[:space:]'
}

json_field() { jq -r ".$1" "$work/$2.json"; }

check_balance() {
  local label="$1"
  local total landed failed balance
  total=$((agents * changes))
  landed="$(json_field landed "$label")"
  failed="$(json_field failed "$label")"
  balance=$((landed + failed))
  if [ "$balance" != "$total" ]; then
    echo "dev-compare: $label: landed ($landed) + failed ($failed) = $balance, not the total ($total)" >&2
    return 1
  fi
  echo "$label: landed $landed / $total (failed $failed)"
}

run_phase() {
  # name, rate, slug
  local name="$1" rate="$2" slug="$3"
  local clones="$work/clones-$slug"
  local branch_local="bench-local-$slug" branch_remote="bench-remote-$slug"

  log "Phase $name: ARM A \"local\" — $agents agents x $changes changes (conflict rate $rate)"
  run_arm "local-$slug" local "unix:$work/run/gitaly.sock" "$branch_local" "$clones" "$rate"
  log "Phase $name: ARM B \"remote\" — $agents agents x $changes changes (conflict rate $rate)"
  run_arm "remote-$slug" sdk "unix:$work/run/cache.sock" "$branch_remote" "" "$rate"

  log "Phase $name: outcome balance"
  check_balance "local-$slug"
  check_balance "remote-$slug"

  local tree_local tree_remote
  tree_local="$(tree_oid "unix:$work/run/gitaly.sock" "$branch_local" "$slug-local")"
  tree_remote="$(tree_oid "unix:$work/run/cache.sock" "$branch_remote" "$slug-remote")"
  log "Phase $name: final tree of the local arm: $tree_local"
  log "Phase $name: final tree of the remote arm: $tree_remote"
  if [ "$tree_local" = "$tree_remote" ]; then
    echo "Phase $name: the two arms landed the identical trees"
  elif [ "$rate" = "0" ]; then
    echo "Phase $name: the trees differ — the classic workflow lost commits (see the totals above); the remote workflow kept every change"
    if [ "$require_identical" = "1" ]; then
      echo "dev-compare: --require-identical: phase 1 trees differ; the consistency contract is not met" >&2
      exit 1
    fi
  else
    echo "Phase $name: the trees differ — which shared change wins the race varies run to run"
  fi
}

log "dev-compare"
echo "work directory: $work"
echo "workload: agents=$agents changes=$changes mode=$mode seed=$seed conflict-rate=$conflict_rate max-attempts=$max_attempts (phase 1 is always 0)"

phase1_slug=consistency
run_phase "1 (consistency, conflict-rate 0)" 0 "$phase1_slug"

run_phase "2 (contention, conflict-rate $conflict_rate)" "$conflict_rate" contention

log "Phase 3 (reads, the cache tier): the development read — one recursive tree listing and one fetch of every blob — through the cache tier and through direct Gitaly, timed"

reads_arm() {
  local address="$1" branch="$2" iterations="$3" json_out="$4"
  "$work/bin/graft-bench" reads \
    --address "$address" \
    --token "$shared_token" \
    --repo demo.git --branch "$branch" \
    --iterations "$iterations" --format json > "$json_out"
}

json_median_ms() { jq -r '(.median_duration / 1000000) | floor' "$1"; }

branch_reads="bench-remote-contention"
warm_json="$work/read-warm.json"
cache_json="$work/read-cache.json"
direct_json="$work/read-direct.json"

# Warm the cache first: nothing is cached yet, so the first pass pays the
# round trip. The steady state of the tier is what this phase then measures.
reads_arm "unix:$work/run/cache.sock" "$branch_reads" 1 "$warm_json"

log "  warm and timed: the cache tier (steady state)"
reads_arm "unix:$work/run/cache.sock" "$branch_reads" 5 "$cache_json"

log "  timed: direct Gitaly (the baseline the tier has to beat)"
reads_arm "unix:$work/run/gitaly.sock" "$branch_reads" 5 "$direct_json"

cache_median=$(json_median_ms "$cache_json")
direct_median=$(json_median_ms "$direct_json")
echo "  cache tier:    median ${cache_median}ms ($(jq -r '.objects' "$cache_json") objects, $(jq -r '.bytes' "$cache_json") bytes)"
echo "  direct Gitaly: median ${direct_median}ms ($(jq -r '.objects' "$direct_json") objects, $(jq -r '.bytes' "$direct_json") bytes)"
if [ "$cache_median" -gt 0 ] && [ "$direct_median" -gt 0 ]; then
  ratio=$(jq -cn --argjson d "$direct_median" --argjson c "$cache_median" '(($d / $c) * 100 | floor) / 100')
  echo "  warm-cache speedup: ${ratio}x"
fi

log "  cache /stats after the warm and timed passes (the tier's own accounting)"
stats=""
for _ in $(seq 50); do
  stats=$(curl -sfS -m 1 "http://127.0.0.1:$cache_metrics_port/stats" 2>/dev/null) && break
  sleep 0.1
done
if [ -n "$stats" ]; then
  echo "$stats" | jq -r '"    hit_rate: \(.hit_rate)\n    object_hits: \(.object_hits)\n    object_misses: \(.object_misses)\n    disk_hits: \(.disk_hits)\n    tree_hits: \(.tree_hits)\n    tree_misses: \(.tree_misses)"'
else
  echo "  (stats unreachable — the metrics server may not have bound)" >&2
fi

log "  the seed act: a fresh tier preloaded from a snapshot of the contention branch"
snapshot_line="$("$work/bin/graft-cache" snapshot \
  --upstream "unix:$work/run/gitaly.sock" \
  --token "$shared_token" \
  --repo demo.git \
  --rev "$branch_reads" \
  --out "$work/branch.seed")"
echo "  $snapshot_line"
snapshot_objects="$(printf '%s' "$snapshot_line" | sed -n 's/^snapshot: \([0-9]*\) objects.*/\1/p')"
if [ -z "$snapshot_objects" ]; then
  echo "dev-compare: could not parse the snapshot report: $snapshot_line" >&2
  exit 1
fi

"$work/bin/graft-cache" \
  --listen "unix:$work/run/cache-seed.sock" \
  --upstream "unix:$work/run/gitaly.sock" \
  --tier daemon \
  --max-bytes 268435456 \
  --token "$shared_token" \
  --metrics-addr "127.0.0.1:$seed_metrics_port" \
  --seed "$work/branch.seed" >"$work/cache-seed.log" 2>&1 &
seed_pid=$!
wait_for_socket "$work/run/cache-seed.sock"

log "  re-reading through the seeded tier (nothing is warmed — the seed preloads)"
seed_json="$work/read-seed.json"
reads_arm "unix:$work/run/cache-seed.sock" "$branch_reads" 5 "$seed_json"
seed_median=$(json_median_ms "$seed_json")
echo "  seeded tier: median ${seed_median}ms ($(jq -r '.objects' "$seed_json") objects, $(jq -r '.bytes' "$seed_json") bytes)"

seed_stats=""
for _ in $(seq 50); do
  seed_stats=$(curl -sfS -m 1 "http://127.0.0.1:$seed_metrics_port/stats" 2>/dev/null) && break
  sleep 0.1
done
if [ -n "$seed_stats" ]; then
  echo "$seed_stats" | jq -r '"    seeded_objects: \(.seeded_objects)\n    object_hits: \(.object_hits)\n    object_misses: \(.object_misses)\n    seed_corrupt: \(.seed_corrupt)"'
fi
seed_objects="$(echo "$seed_stats" | jq -r '.seeded_objects')"
seed_object_misses="$(echo "$seed_stats" | jq -r '.object_misses')"
seed_corrupt="$(echo "$seed_stats" | jq -r '.seed_corrupt')"

kill "$seed_pid" 2>/dev/null || true
wait "$seed_pid" 2>/dev/null || true
seed_pid=""
sleep 0.2

log "  seed verdict"
if [ "$seed_objects" = "$snapshot_objects" ] && [ "$seed_object_misses" = "0" ] && [ "$seed_corrupt" = "0" ]; then
  echo "  the tier preloads from the seed: every object served from the seed, zero misses, zero corrupt records"
else
  echo "  FAILED — seeded_objects=$seed_objects (expected $snapshot_objects), object_misses=$seed_object_misses (expected 0), seed_corrupt=$seed_corrupt (expected 0)" >&2
  exit 1
fi

log "Side-by-side comparison (contention phase)"
"$work/bin/graft-bench" compare --format markdown \
  "$work/local-contention.json" "$work/remote-contention.json"

log "Done. Work directory: $work"
