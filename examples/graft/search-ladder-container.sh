#!/usr/bin/env bash
# search-ladder-container: the search ladder inside throwaway containers.
#
# Each step of the ladder is the comparison of examples/graft/search-compare.sh
# at one size, run in its own throwaway container with the same isolation as
# the single-size containerized comparison:
#   - the repository mount read-only  (nothing is written to the checkout),
#   - the work directory mount read-write (everything the run writes),
#   - the image's git, jq and curl (the host's git configuration never leaks),
#   - the host's static ripgrep mounted read-only into the container
#     (the base image ships none; only a static binary is accepted),
#   - no network (--network=none).
#
# Usage: examples/graft/search-ladder-container.sh [WORK-DIR] [--image IMAGE]
#                                                 [--sizes N,N,...] [--iterations N] [--context N]
#
# WORK-DIR defaults to a fresh temporary directory, kept after the run.
# --image overrides the base image (default: localhost/laya-eval-ubuntu:24.04).
# One container per size; a size that fails stops the run.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work=""
image="localhost/laya-eval-ubuntu:24.04"
sizes="5000,10000,50000,100000,500000,1000000"
iterations="5"
context="3"

while [ $# -gt 0 ]; do
  case "$1" in
    --image) image="$2"; shift 2 ;;
    --sizes) sizes="$2"; shift 2 ;;
    --iterations) iterations="$2"; shift 2 ;;
    --context) context="$2"; shift 2 ;;
    -h|--help) sed -n '2,30p' "${BASH_SOURCE[0]}"; exit 0 ;;
    --*) echo "search-ladder-container: unknown argument: $1" >&2; exit 2 ;;
    *) [[ -z "$work" ]] && work="$1" || { echo "search-ladder-container: too many arguments: '$1'" >&2; exit 2; }; shift ;;
  esac
done
[ -z "$work" ] && work="$(mktemp -d)"

if [ -z "$(podman images -q "$image" 2>/dev/null)" ]; then
  echo "search-ladder-container: image $image not found" >&2
  echo "search-ladder-container: build it first (see the docs)" >&2
  exit 1
fi

# The base image ships no ripgrep. The host's rg is mounted read-only, and
# only a static binary is accepted — a dynamically linked host binary would
# not run inside the container, and letting the run start would make the
# comparison silently meaningless.
rg_path="$(command -v rg || true)"
if [ -z "$rg_path" ]; then
  echo "search-ladder-container: ripgrep not found on the host; the search comparison needs it" >&2
  exit 1
fi
if ! file "$rg_path" | rg -q 'static'; then
  echo "search-ladder-container: host rg at $rg_path is not static; refusing to mount a binary that may not run in the container" >&2
  exit 1
fi

# A dirty work directory would silently carry stale output into the run.
if [ -d "$work" ] && [ -n "$(ls -A "$work" 2>/dev/null)" ]; then
  echo "search-ladder-container: work directory $work is not empty; pass a fresh one" >&2
  exit 2
fi
mkdir -p "$work"

log() { printf '\n==> %s\n' "$*"; }

IFS=',' read -ra size_list <<< "$sizes"
for size in "${size_list[@]}"; do
  if ! [[ "$size" =~ ^[0-9]+$ ]] || [ "$size" -lt 100 ]; then
    echo "search-ladder-container: --sizes: '$size' is not a positive integer (total lines of the fixture)" >&2
    exit 2
  fi
  log "size $size lines — container $image"
  size_work="$work/size-$size"
  mkdir -p "$size_work"

  run_exit=0
  podman run --rm --network=none \
    -v "$repo_root:/repo:ro" \
    -v "$size_work:/work" \
    -v "$rg_path:/usr/local/bin/rg:ro" \
    "$image" \
    bash /repo/examples/graft/search-compare.sh /work --size "$size" --skip-cross-repo \
      --iterations "$iterations" --context "$context" || run_exit=$?
  if [ "$run_exit" -ne 0 ]; then
    echo "search-ladder-container: size $size failed (exit $run_exit); stopping the ladder" >&2
    exit "$run_exit"
  fi
done

echo "search-ladder-container: done — work directory: $work"
