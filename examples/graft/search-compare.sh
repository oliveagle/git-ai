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
# The fixture is a bare working tree of 100 files (or --files) x LINES lines,
# built by a fast awk generator: the first ten files carry three needles each
# (the first three lines), so every fixture has exactly 30 matches and the
# needle shape is identical at every size. Use --size N for the ladder form —
# N total lines, 100 files per repository, lines = ceil(N/100) — or
# --files/--lines to override the shape exactly.
#
# Usage: examples/graft/search-compare.sh [WORKDIR] [--size N] [--files N] [--lines N]
#                                          [--iterations N] [--context N] [--skip-cross-repo]
#
# Requires: the binaries from _build/bin (make build), git, rg, jq and bash.
# Nothing is written outside the work directory.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

files=60
lines=150
size=""
iterations=5
context=3
skip_cross_repo=false
work=""

while [ $# -gt 0 ]; do
  case "$1" in
    -h|--help) sed -n '2,40p' "${BASH_SOURCE[0]}"; exit 0 ;;
    --size) size="$2"; shift 2 ;;
    --files) files="$2"; shift 2 ;;
    --lines) lines="$2"; shift 2 ;;
    --iterations) iterations="$2"; shift 2 ;;
    --context) context="$2"; shift 2 ;;
    --skip-cross-repo) skip_cross_repo=true; shift ;;
    --*) echo "search-compare: unknown argument: $1" >&2; exit 2 ;;
    *) [[ -z "$work" ]] && work="$1" || { echo "search-compare: too many arguments: '$1'" >&2; exit 2; }; shift ;;
  esac
done

if [ -n "$size" ]; then
  if ! [[ "$size" =~ ^[0-9]+$ ]] || [ "$size" -lt 100 ]; then
    echo "search-compare: --size must be a positive integer (total lines of the fixture)" >&2
    exit 2
  fi
  # The ladder form: 100 files, lines = ceil(size / 100).
  files=100
  lines=$(( (size + 99) / 100 ))
fi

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

# gen_fixture DIR FILES LINES NEEDLE
# Build DIR as a git repository of FILES files of LINES lines. The first ten
# files carry three needles each (lines 1, 2, 3): 30 matches in the first
# ten files of every fixture, identical shape at every size. awk writes the
# files in one pass — a bash printf loop is too slow for a 1M-line fixture.
gen_fixture() {
  local dir="$1" f="$2" l="$3" needle="$4"
  mkdir -p "$dir"
  (
    cd "$dir"
    git init --quiet --initial-branch main .
    local filler="$(printf 'x%.0s' {1..70})"
    for i in $(seq 1 "$f"); do
      out="src-$i.txt"
      if [ "$i" -le 10 ]; then
        awk -v n="$l" -v needle="$needle" -v filler="$filler" '
          BEGIN {
            for (j = 1; j <= n; j++) {
              if (j == 1 || j == 2 || j == 3) printf "line %05d: %s %s\n", j, needle, filler
              else printf "line %05d: %s\n", j, filler
            }
          }' > "$out"
      else
        awk -v n="$l" -v filler="$filler" '
          BEGIN {
            for (j = 1; j <= n; j++) printf "line %05d: %s\n", j, filler
          }' > "$out"
      fi
    done
    git config user.name "search-compare"
    git config user.email "search-compare@localhost"
    git add '*.txt'
    git commit --quiet --no-gpg-sign -m "search-compare fixture"
  )
}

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

needle=searchme
log "Building the fixture in a bare working tree ($files files x $lines lines)"
fixture_dir="$work/fixture"
gen_fixture "$fixture_dir" "$files" "$lines" "$needle"
cd "$fixture_dir"

log "Pushing the fixture to graft"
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
# two repositories' worth of work per pass. Skipped with --skip-cross-repo
# (the ladder runs a single repository — the fan-out is measured separately).
cross_direct_median=0; cross_direct_cold=0; cross_tier_median=0; cross_tier_cold=0
cross_direct_matches=0; cross_tier_matches=0
cross_direct_cache=0; cross_tier_cache=0; cross_tier_first=0; cross_direct_first=0

if [ "$skip_cross_repo" = false ]; then
  log "Creating the second repository and building its fixture"
  GRAFT_ADDRESS="unix:$work/run/gitaly.sock" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
    "$work/bin/graft" repo create demo-b.git >"$work/create-b.log" 2>&1

  fixture_b="$work/fixture-b"
  gen_fixture "$fixture_b" "$files" "$lines" "$needle"
  cd "$fixture_b"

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
  cross_tier_matches=$(jq -r '.matches' "$work/cross-tier.json")
  cross_tier_cold=$(jq -r '.passes[0].duration / 1000000 | floor' "$work/warm-cross-tier.json")

  cross_direct_cache=$(jq -r '.cache_hits // 0' "$work/cross-direct.json")
  cross_tier_cache=$(jq -r '.cache_hits // 0' "$work/cross-tier.json")
  cross_direct_first=$(jq -r '[.passes[] | (.first_match_duration // 0)] | map(select(. > 0)) | if length == 0 then "n/a" else sort | .[length/2|floor] / 1000000 | floor | tostring end' "$work/cross-direct.json")
  cross_tier_first=$(jq -r '[.passes[] | (.first_match_duration // 0)] | map(select(. > 0)) | if length == 0 then "n/a" else sort | .[length/2|floor] / 1000000 | floor | tostring end' "$work/cross-tier.json")
fi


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

if [ "$skip_cross_repo" = false ]; then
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
fi

direct_cache=$(jq -r '.cache_hits // 0' "$work/direct.json")
tier_cache=$(jq -r '.cache_hits // 0' "$work/tier.json")
direct_first=$(jq -r '[.passes[] | (.first_match_duration // 0)] | map(select(. > 0)) | if length == 0 then "n/a" else sort | .[length/2|floor] / 1000000 | floor | tostring end' "$work/direct.json")
tier_first=$(jq -r '[.passes[] | (.first_match_duration // 0)] | map(select(. > 0)) | if length == 0 then "n/a" else sort | .[length/2|floor] / 1000000 | floor | tostring end' "$work/tier.json")
if [ "$skip_cross_repo" = false ]; then
  echo "  first match (median):  direct ${direct_first} ms, tier ${tier_first} ms, cross-repo direct ${cross_direct_first} ms, cross-repo tier ${cross_tier_first} ms"
  echo "  cache hits (last pass): direct ${direct_cache}/1, tier ${tier_cache}/1, cross-repo direct ${cross_direct_cache}/2, cross-repo tier ${cross_tier_cache}/2"
else
  echo "  first match (median):  direct ${direct_first} ms, tier ${tier_first} ms"
  echo "  cache hits (last pass): direct ${direct_cache}/1, tier ${tier_cache}/1"
fi

log "Done — work directory kept: $work"
