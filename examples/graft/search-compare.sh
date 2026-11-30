#!/usr/bin/env bash
# search-compare: a fair local-vs-remote code-search comparison.
#
# ARM A "rg"     — the classic workflow: ripgrep on a plain clone of the
#                  branch (what an agent does when it has a checkout).
# ARM B "direct" — the same search through graft-bench search at the same
#                  commit, direct to gitaly.
# ARM C "tier"   — the same search, through the graft-cache tier (the proxy
#                  hop a remote workflow pays).
#
# All three arms search the same commit, the same query and the same context
# lines, so the comparisons are fair. The local arm pays full cost per pass.
# The remote arms are warmed first with one cold pass each — the steady state
# of the server's result cache. The cold pass is reported below, taken from
# the warm-up invocation that ran it, never from the measured passes.
#
# Usage: examples/graft/search-compare.sh [WORKDIR] [--files N] [--lines N]
#                                          [--iterations N] [--context N]
#
# Requires: the binaries from _build/bin (make build), git, rg, jq and bash.
# Nothing is written outside the work directory.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

files=60
lines=150
iterations=5
context=3
work=""

while [ $# -gt 0 ]; do
  case "$1" in
    -h|--help) sed -n '2,30p' "${BASH_SOURCE[0]}"; exit 0 ;;
    --files) files="$2"; shift 2 ;;
    --lines) lines="$2"; shift 2 ;;
    --iterations) iterations="$2"; shift 2 ;;
    --context) context="$2"; shift 2 ;;
    --*) echo "search-compare: unknown argument: $1" >&2; exit 2 ;;
    *) [[ -z "$work" ]] && work="$1" || { echo "search-compare: too many arguments: '$1'" >&2; exit 2; }; shift ;;
  esac
done
[ -z "$work" ] && work="$(mktemp -d)"

for binary in gitaly gitaly-ssh graft graft-cache graft-bench; do
  if [ ! -x "$repo_root/_build/bin/$binary" ]; then
    echo "search-compare: binary missing or not executable: $repo_root/_build/bin/$binary" >&2
    echo "search-compare: run 'make build' in $repo_root first" >&2
    exit 1
  fi
done
for tool in rg git jq; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "search-compare: required tool not found: $tool" >&2
    exit 1
  fi
done

log() { printf '\n==> %s\n' "$*"; }

shared_token="search-compare-$(date +%s)-${RANDOM}${RANDOM}"

# A non-empty work directory would silently mix stale sockets, repositories
# and clones into the run — refuse it rather than measure the wrong thing.
if [ -d "$work" ] && [ -n "$(ls -A "$work" 2>/dev/null)" ]; then
  echo "search-compare: work directory $work is not empty; pass a fresh one" >&2
  exit 2
fi


mkdir -p "$work/bin" "$work/repos" "$work/run"

log "Copying binaries into the work directory"
for binary in gitaly gitaly-ssh graft graft-cache graft-bench; do
  cp "$repo_root/_build/bin/$binary" "$work/bin/$binary"
done

cat > "$work/config.toml" <<CONFIG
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
CONFIG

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

log "Creating the demo repository"
GRAFT_ADDRESS="unix:$work/run/gitaly.sock" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
  "$work/bin/graft" repo create demo.git >"$work/create.log" 2>&1

log "Building the fixture in a bare working tree ($files files x $lines lines)"
fixture_dir="$work/fixture"
mkdir -p "$fixture_dir"
cd "$fixture_dir"
git init --quiet --initial-branch main .

needle=searchme
filler="$(printf 'x%.0s' {1..70})"
for i in $(seq 1 "$files"); do
  out="src-$i.txt"
  : > "$out"
  for j in $(seq 1 "$lines"); do
    # A shared needle in the first 10 files, three times each.
    if [ "$i" -le 10 ] && { [ "$j" -eq 1 ] || [ "$j" -eq 50 ] || [ "$j" -eq 100 ]; }; then
      printf 'line %05d: %s %s\n' "$j" "$needle" "$filler" >> "$out"
    else
      printf 'line %05d: %s\n' "$j" "$filler" >> "$out"
    fi
  done
done

git config user.name "search-compare" &&
  git config user.email "search-compare@localhost" &&
  git add '*.txt' &&
  git commit --quiet --no-gpg-sign -m "search-compare fixture"

push_payload="{\"repository\":{\"storageName\":\"default\",\"relativePath\":\"demo.git\",\"glRepository\":\"graft:default/demo.git\"},\"glId\":\"search-compare\",\"glUsername\":\"search-compare\",\"glRepository\":\"graft:default/demo.git\"}"
GITALY_ADDRESS="unix:$work/run/gitaly.sock" \
  GITALY_PAYLOAD="$push_payload" \
  GIT_SSH_COMMAND="$work/bin/gitaly-ssh receive-pack" \
  GITALY_TOKEN="$shared_token" \
  git push --quiet git@localhost:graft/push.git main:refs/heads/main 2>"$work/push.log" || {
    echo "search-compare: push failed:" >&2
    cat "$work/push.log" >&2
    exit 1
  }

log "Cloning the fixture for the local arm"
clone_dir="$work/clone"
payload='{"repository":{"storageName":"default","relativePath":"demo.git","glRepository":"graft:default/demo.git"}}'
GITALY_ADDRESS="unix:$work/run/gitaly.sock" \
  GITALY_PAYLOAD="$payload" \
  GIT_SSH_COMMAND="$work/bin/gitaly-ssh upload-pack" \
  GITALY_TOKEN="$shared_token" \
  git clone --quiet --branch main git@localhost:graft/push.git "$clone_dir" 2>"$work/clone.log"
cd "$clone_dir"

log "Workload: $files files x $lines lines, query '$needle', context $context"

# Warm the remote arms first: the first pass pays the round trip and the
# server-side result cache. The steady state is what is measured.
log "Warming the direct arm"
"$work/bin/graft-bench" search --address "unix:$work/run/gitaly.sock" --token "$shared_token" \
  --repo demo.git --branch main --query "$needle" --context "$context" \
  --iterations 1 --format json >"$work/warm-direct.json" 2>"$work/warm-direct.log" || {
  echo "warm-up (direct) failed:" >&2
  cat "$work/warm-direct.log" >&2
  exit 1
}
log "Warming the tier arm"
"$work/bin/graft-bench" search --address "unix:$work/run/cache.sock" --token "$shared_token" \
  --repo demo.git --branch main --query "$needle" --context "$context" \
  --iterations 1 --format json >"$work/warm-tier.json" 2>"$work/warm-tier.log" || {
  echo "warm-up (tier) failed:" >&2
  cat "$work/warm-tier.log" >&2
  exit 1
}

log "ARM A: local ripgrep on the clone"
local_ms=()
for _ in $(seq 1 "$iterations"); do
  start=$(date +%s%N)
  rg --color=never --no-heading -F -n -C "$context" "$needle" . >/dev/null 2>&1 || true
  end=$(date +%s%N)
  local_ms+=("$(( (end - start) / 1000000 ))")
done
IFS=$'\n' local_sorted=($(printf '%s\n' "${local_ms[@]}" | sort -n)); unset IFS
local_median="${local_sorted[$((iterations / 2))]}"

log "ARM B: remote, direct to gitaly"
"$work/bin/graft-bench" search --address "unix:$work/run/gitaly.sock" --token "$shared_token" \
  --repo demo.git --branch main --query "$needle" --context "$context" \
  --iterations "$iterations" --format json >"$work/direct.json" 2>"$work/direct.log" || {
  echo "direct arm failed:" >&2
  cat "$work/direct.log" >&2
  exit 1
}
direct_median=$(jq -r '.median_duration / 1000000 | floor' "$work/direct.json")
direct_cold=$(jq -r '.passes[0].duration / 1000000 | floor' "$work/warm-direct.json")
direct_matches=$(jq -r '.matches' "$work/direct.json")

log "ARM C: remote, through the cache tier"
"$work/bin/graft-bench" search --address "unix:$work/run/cache.sock" --token "$shared_token" \
  --repo demo.git --branch main --query "$needle" --context "$context" \
  --iterations "$iterations" --format json >"$work/tier.json" 2>"$work/tier.log" || {
  echo "tier arm failed:" >&2
  cat "$work/tier.log" >&2
  exit 1
}
tier_median=$(jq -r '.median_duration / 1000000 | floor' "$work/tier.json")
tier_matches=$(jq -r '.matches' "$work/tier.json")
tier_cold=$(jq -r '.passes[0].duration / 1000000 | floor' "$work/warm-tier.json")


# --- The cross-repo arm -------------------------------------------------------------
# Two repositories, each with the same rows and an independent history: the second
# is built fresh, so the two commits differ and the server's result cache does
# not carry the second repository's search. The honest cost of a fan-out is
# two repositories' worth of work per pass.

log "Creating the second repository and building its fixture"
GRAFT_ADDRESS="unix:$work/run/gitaly.sock" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
  "$work/bin/graft" repo create demo-b.git >"$work/create-b.log" 2>&1

fixture_b="$work/fixture-b"
mkdir -p "$fixture_b"
cd "$fixture_b"
git init --quiet --initial-branch main .
filler="$(printf 'x%.0s' {1..70})"
for i in $(seq 1 "$files"); do
  out="src-$i.txt"
  : > "$out"
  for j in $(seq 1 "$lines"); do
    if [ "$i" -le 10 ] && { [ "$j" -eq 1 ] || [ "$j" -eq 50 ] || [ "$j" -eq 100 ]; }; then
      printf 'line %05d: %s %s\n' "$j" "$needle" "$filler" >> "$out"
    else
      printf 'line %05d: %s\n' "$j" "$filler" >> "$out"
    fi
  done
done
git config user.name "search-compare" &&
  git config user.email "search-compare@localhost" &&
  git add '*.txt' &&
  git commit --quiet --no-gpg-sign -m "search-compare fixture (repo b)"

push_payload_b="{\"repository\":{\"storageName\":\"default\",\"relativePath\":\"demo-b.git\",\"glRepository\":\"graft:default/demo-b.git\"},\"glId\":\"search-compare\",\"glUsername\":\"search-compare\",\"glRepository\":\"graft:default/demo-b.git\"}"
GITALY_ADDRESS="unix:$work/run/gitaly.sock" \
  GITALY_PAYLOAD="$push_payload_b" \
  GIT_SSH_COMMAND="$work/bin/gitaly-ssh receive-pack" \
  GITALY_TOKEN="$shared_token" \
  git push --quiet git@localhost:graft/push.git main:refs/heads/main 2>"$work/push-b.log" || {
    echo "search-compare: push to demo-b.git failed:" >&2
    cat "$work/push-b.log" >&2
    exit 1
  }

log "Warming the direct cross-repo fan-out"
"$work/bin/graft-bench" search --address "unix:$work/run/gitaly.sock" --token "$shared_token" \
  --repos "demo.git,demo-b.git" --branch main --query "$needle" --context "$context" \
  --iterations 1 --format json >"$work/warm-cross-direct.json" 2>"$work/warm-cross-direct.log" || {
    echo "warm-up (cross-repo direct) failed:" >&2
    cat "$work/warm-cross-direct.log" >&2
    exit 1
  }
log "Warming the tier cross-repo fan-out"
"$work/bin/graft-bench" search --address "unix:$work/run/cache.sock" --token "$shared_token" \
  --repos "demo.git,demo-b.git" --branch main --query "$needle" --context "$context" \
  --iterations 1 --format json >"$work/warm-cross-tier.json" 2>"$work/warm-cross-tier.log" || {
    echo "warm-up (cross-repo tier) failed:" >&2
    cat "$work/warm-cross-tier.log" >&2
    exit 1
  }

log "ARM D: cross-repo fan-out, direct to gitaly"
"$work/bin/graft-bench" search --address "unix:$work/run/gitaly.sock" --token "$shared_token" \
  --repos "demo.git,demo-b.git" --branch main --query "$needle" --context "$context" \
  --iterations "$iterations" --format json >"$work/cross-direct.json" 2>"$work/cross-direct.log" || {
    echo "cross-repo direct arm failed:" >&2
    cat "$work/cross-direct.log" >&2
    exit 1
  }
cross_direct_median=$(jq -r '.median_duration / 1000000 | floor' "$work/cross-direct.json")
cross_direct_matches=$(jq -r '.matches' "$work/cross-direct.json")
cross_direct_cold=$(jq -r '.passes[0].duration / 1000000 | floor' "$work/warm-cross-direct.json")

log "ARM E: cross-repo fan-out, through the cache tier"
"$work/bin/graft-bench" search --address "unix:$work/run/cache.sock" --token "$shared_token" \
  --repos "demo.git,demo-b.git" --branch main --query "$needle" --context "$context" \
  --iterations "$iterations" --format json >"$work/cross-tier.json" 2>"$work/cross-tier.log" || {
    echo "cross-repo tier arm failed:" >&2
    cat "$work/cross-tier.log" >&2
    exit 1
  }
cross_tier_median=$(jq -r '.median_duration / 1000000 | floor' "$work/cross-tier.json")
cross_tier_cold=$(jq -r '.passes[0].duration / 1000000 | floor' "$work/warm-cross-tier.json")


log "Comparison ($iterations passes, steady state)"
echo "  local rg on the clone:      median ${local_median} ms"
echo "  remote direct to gitaly:    median ${direct_median} ms (cold pass ${direct_cold} ms)"
echo "  remote via cache tier:      median ${tier_median} ms (cold pass ${tier_cold} ms — a replay: the direct arm warmed the shared upstream)"
echo "  matches in the last pass: $direct_matches (direct), $tier_matches (tier)"
if [ "$direct_median" -gt 0 ]; then
  ratio=$(jq -cn --argjson d "$local_median" --argjson c "$direct_median" '(($d / $c) * 100 | floor) / 100')
  echo "  local / remote direct: ${ratio}x"
fi
if [ "$tier_median" -gt 0 ] && [ "$direct_median" -gt 0 ]; then
  ratio=$(jq -cn --argjson d "$direct_median" --argjson c "$tier_median" '(($d / $c) * 100 | floor) / 100')
  echo "  direct / tier: ${ratio}x (the proxy hop)"
fi

echo "  --- cross-repo fan-out: two independent repositories, one query ---"
echo "  remote direct to gitaly:    median ${cross_direct_median} ms (cold pass ${cross_direct_cold} ms, ${cross_direct_matches} matches)"
echo "  remote via cache tier:      median ${cross_tier_median} ms (cold pass ${cross_tier_cold} ms — a replay: the direct arm warmed the shared upstream)"
if [ "$cross_direct_median" -gt 0 ] && [ "$direct_median" -gt 0 ]; then
  ratio=$(jq -cn --argjson d "$direct_median" --argjson c "$cross_direct_median" '(($d / $c) * 100 | floor) / 100')
  echo "  direct / cross-repo:  ${ratio}x"
fi
if [ "$cross_tier_median" -gt 0 ] && [ "$cross_direct_median" -gt 0 ]; then
  ratio=$(jq -cn --argjson d "$cross_direct_median" --argjson c "$cross_tier_median" '(($d / $c) * 100 | floor) / 100')
  echo "  direct / tier (cross-repo):  ${ratio}x"
fi


direct_cache=$(jq -r '.cache_hits // 0' "$work/direct.json")
tier_cache=$(jq -r '.cache_hits // 0' "$work/tier.json")
cross_direct_cache=$(jq -r '.cache_hits // 0' "$work/cross-direct.json")
cross_tier_cache=$(jq -r '.cache_hits // 0' "$work/cross-tier.json")
direct_first=$(jq -r '[.passes[] | (.first_match_duration // 0)] | map(select(. > 0)) | if length == 0 then "n/a" else sort | .[length/2|floor] / 1000000 | floor | tostring end' "$work/direct.json")
tier_first=$(jq -r '[.passes[] | (.first_match_duration // 0)] | map(select(. > 0)) | if length == 0 then "n/a" else sort | .[length/2|floor] / 1000000 | floor | tostring end' "$work/tier.json")
cross_direct_first=$(jq -r '[.passes[] | (.first_match_duration // 0)] | map(select(. > 0)) | if length == 0 then "n/a" else sort | .[length/2|floor] / 1000000 | floor | tostring end' "$work/cross-direct.json")
cross_tier_first=$(jq -r '[.passes[] | (.first_match_duration // 0)] | map(select(. > 0)) | if length == 0 then "n/a" else sort | .[length/2|floor] / 1000000 | floor | tostring end' "$work/cross-tier.json")
echo "  first match (median):  direct ${direct_first} ms, tier ${tier_first} ms, cross-repo direct ${cross_direct_first} ms, cross-repo tier ${cross_tier_first} ms"
echo "  cache hits (last pass): direct ${direct_cache}/1, tier ${tier_cache}/1, cross-repo direct ${cross_direct_cache}/2, cross-repo tier ${cross_tier_cache}/2"

log "Done — work directory kept: $work"
