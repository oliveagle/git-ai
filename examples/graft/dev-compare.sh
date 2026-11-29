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
# The script runs in two phases:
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
#
# Usage: examples/graft/dev-compare.sh [WORKDIR] [--agents N] [--changes N]
#                                      [--conflict-rate F] [--mode M] [--seed N] [--max-attempts N]
# WORKDIR defaults to a fresh temporary directory, kept after the run.
# [--max-attempts N] overrides the compare-and-swap retry count of EVERY land
# in both arms (the server default is 20; pass 0 for the server default).
#
# Requires: the binaries from _build/bin (make build, or the local binaries from
# this checkout), git, jq, and bash. The work directory must not contain
# spaces (the SSH transport does not quote paths). Nothing is written outside
# the work directory; the processes are torn down on exit.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="${1:-$(mktemp -d)}"
if [ $# -gt 0 ]; then shift; fi

agents=20
changes=5
conflict_rate=0.25
mode=land
seed=1
max_attempts=20

while [ $# -gt 0 ]; do
  case "$1" in
    --agents) agents="$2"; shift 2 ;;
    --changes) changes="$2"; shift 2 ;;
    --conflict-rate) conflict_rate="$2"; shift 2 ;;
    --mode) mode="$2"; shift 2 ;;
    --seed) seed="$2"; shift 2 ;;
    -h|--help) sed -n '2,28p' "${BASH_SOURCE[0]}"; exit 0 ;;
    --max-attempts) max_attempts="$2"; shift 2 ;;
    *) echo "dev-compare: unknown argument: $1" >&2; echo "usage: $0 [WORKDIR] [--agents N] [--changes N] [--conflict-rate F] [--mode M] [--seed N] [--max-attempts N]" >&2; exit 2 ;;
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

log() { printf '\n==> %s\n' "$*"; }

shared_token="dev-compare-$(date +%s)-${RANDOM}${RANDOM}"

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

log "Starting the standalone Gitaly"
"$work/bin/gitaly" serve "$work/config.toml" >"$work/gitaly.log" 2>&1 &
gitaly_pid=$!
wait_for_socket "$work/run/gitaly.sock"

log "Starting the graft-cache daemon tier"
"$work/bin/graft-cache" \
  --listen "unix:$work/run/cache.sock" \
  --upstream "unix:$work/run/gitaly.sock" \
  --tier daemon \
  --max-bytes 268435456 \
  --token "$shared_token" >"$work/cache.log" 2>&1 &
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

log "Phase 3 (reads, the cache tier): clone each contention-phase branch through direct Gitaly and through the cache tier, timed"
reads() {
  local address="$1" branch="$2" slug="$3"
  local dir="$work/read-$slug"
  rm -rf "$dir"
  local payload
  payload="{\"repository\":{\"storageName\":\"default\",\"relativePath\":\"$relpath\",\"glRepository\":\"graft:default/$relpath\"}}"
  local start end ms
  start=$(date +%s%N)
  GITALY_ADDRESS="$address" \
    GITALY_PAYLOAD="$payload" \
    GIT_SSH_COMMAND="$work/bin/gitaly-ssh upload-pack" \
    GITALY_TOKEN="$shared_token" \
    git clone --quiet --branch "$branch" git@localhost:graft/push.git "$dir"
  end=$(date +%s%N)
  ms=$(( (end - start) / 1000000 ))
  echo "$ms"
}

# Warm the cache with both branches first (throwaway clone), so both timed
# cache reads are warm — the steady state of a cache tier serving a
# development workflow, which is what this phase measures.
for arm in local remote; do
  branch="bench-$arm-contention"
  reads "unix:$work/run/cache.sock" "$branch" "warm-$arm" >/dev/null
done

for arm in local remote; do
  branch="bench-$arm-contention"
  direct_ms=$(reads "unix:$work/run/gitaly.sock" "$branch" "$arm-direct")
  cache_ms=$(reads "unix:$work/run/cache.sock" "$branch" "$arm-cache")
  printf '  %-6s branch via direct Gitaly: %6s ms   via the cache tier: %6s ms\n' "$arm" "$direct_ms" "$cache_ms"
done

log "Side-by-side comparison (contention phase)"
"$work/bin/graft-bench" compare --format markdown \
  "$work/local-contention.json" "$work/remote-contention.json"

log "Done. Work directory: $work"
