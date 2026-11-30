#!/usr/bin/env bash
# search-ladder: the local-vs-remote code-search comparison across a ladder of
# repository sizes, one throwaway work directory per size.
#
# The ladder is the size axis of the search comparison: the fixture is built
# at the size given, the comparison runs exactly as the single-size
# examples/graft/search-compare.sh runs it (local ripgrep on a clone against
# direct-to-Gitaly and the cache tier, cross-repo fan-out skipped), and a
# summary table per size is printed at the end: local rg, remote direct
# (median and cold pass), remote tier, the local / direct ratio, and the
# warm median of both remote arms — the median of the passes after the
# first, the steady state a repeated query pays.
#
# The default ladder covers the sizes the deployment cares about — 5k, 1w, 5w
# and 100w lines, with 50w and 10w as intermediates — so the whole range is
# exercised:
#
#   5k  1w  5w  10w  50w  100w
#   (5_000, 10_000, 50_000, 100_000, 500_000, 1_000_000 lines of the fixture)
#
# Each size runs its own fresh work directory (kept, for the evidence), so no
# stale sockets, repositories or clones bleed between steps. A size that fails
# stops the ladder — the failure is the answer.
#
# Usage: examples/graft/search-ladder.sh [WORKDIR] [--sizes N,N,...] [--iterations N] [--context N]
# Requires: _build/bin (make build), git, rg, jq, bash. Nothing is written
# outside the work directory.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work=""
sizes="5000,10000,50000,100000,500000,1000000"
iterations=5
context=3

while [ $# -gt 0 ]; do
  case "$1" in
    -h|--help) sed -n '2,30p' "${BASH_SOURCE[0]}"; exit 0 ;;
    --sizes) sizes="$2"; shift 2 ;;
    --iterations) iterations="$2"; shift 2 ;;
    --context) context="$2"; shift 2 ;;
    --*) echo "search-ladder: unknown argument: $1" >&2; exit 2 ;;
    *) [[ -z "$work" ]] && work="$1" || { echo "search-ladder: too many arguments: '$1'" >&2; exit 2; }; shift ;;
  esac
done
[ -z "$work" ] && work="$(mktemp -d)"

if [ -d "$work" ] && [ -n "$(ls -A "$work" 2>/dev/null)" ]; then
  echo "search-ladder: work directory $work is not empty; pass a fresh one" >&2
  exit 2
fi
mkdir -p "$work"

log() { printf '\n==> %s\n' "$*"; }

rows=()
IFS=',' read -ra size_list <<< "$sizes"
for size in "${size_list[@]}"; do
  if ! [[ "$size" =~ ^[0-9]+$ ]] || [ "$size" -lt 100 ]; then
    echo "search-ladder: --sizes: '$size' is not a positive integer (total lines of the fixture)" >&2
    exit 2
  fi
  log "size $size lines — generating the fixture, running the comparison"
  size_work="$work/size-$size"
  out="$(bash "$repo_root/examples/graft/search-compare.sh" "$size_work" --size "$size" \
    --skip-cross-repo --iterations "$iterations" --context "$context")"
  printf '%s\n' "$out"
  local_median=$(printf '%s\n' "$out" | rg -o 'local rg on the clone:.*median [0-9]+ ms' | rg -o '[0-9]+')
  direct_median=$(printf '%s\n' "$out" | rg -o 'remote direct to gitaly:.*median [0-9]+ ms' | rg -o '[0-9]+')
  tier_median=$(printf '%s\n' "$out" | rg -o 'remote via cache tier:.*median [0-9]+ ms' | rg -o '[0-9]+')
  ratio=$(printf '%s\n' "$out" | rg -o 'local / remote direct:.*x' | rg -o '[0-9.]+x' || true)
  cold=$(printf '%s\n' "$out" | rg -o 'remote direct to gitaly:.*cold pass [0-9]+ ms' | rg -o 'cold pass [0-9]+ ms' || true)

  direct_warm=$(jq -r '(.warm_median_duration // 0) / 1000000 | floor' "$size_work/direct.json")
  tier_warm=$(jq -r '(.warm_median_duration // 0) / 1000000 | floor' "$size_work/tier.json")
  rows+=("$size|$local_median|$direct_median|$tier_median|$ratio|$cold|$direct_warm|$tier_warm")
done

log "Ladder summary"
printf '%-10s %-12s %-14s %-14s %-12s %-12s %-14s %-14s\n' "size (lines)" "local rg" "remote direct" "remote tier" "local / direct" "cold direct" "warm direct" "warm tier"
for row in "${rows[@]}"; do
  IFS='|' read -r s lm dm tm ratio cold direct_warm tier_warm <<< "$row"
  printf '%-10s %-12s %-14s %-14s %-12s %-12s %-14s %-14s\n' "$s" "${lm:-n/a} ms" "${dm:-n/a} ms" "${tm:-n/a} ms" "${ratio:-n/a}" "${cold:-n/a}" "${direct_warm:-n/a} ms" "${tier_warm:-n/a} ms"
done

log "Done — work directory kept: $work"
