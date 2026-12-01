#!/usr/bin/env bash
# search-compare-container.sh — the search comparison in a throwaway container.
#
# The comparison runs inside a container with:
#   - the repository mount read-only  (nothing is written to the checkout),
#   - the work directory mount read-write (everything the run writes),
#   - the image's git, jq and curl (the host's git configuration never leaks),
#   - no graft installation of its own (the binaries are copied from
#     _build/bin into the work directory).
#
# The base image ships no ripgrep, which the local arm needs; the host's
# ripgrep (a static binary) is mounted read-only into the container at
# /usr/local/bin/rg, so the local arm runs the same rg the host would use.
#
# Usage: examples/graft/search-compare-container.sh [WORK-DIR] [--files N] [--lines N]
#                                                   [--iterations N] [--context N] [--image IMAGE]
# WORK-DIR defaults to a fresh temporary directory, kept after the run.
# --image overrides the base image (default: localhost/laya-eval-ubuntu:24.04).
#
# Requires: the binaries built in _build/bin (make build), podman, and the
# image (localhost/laya-eval-ubuntu:24.04 — ubuntu 24.04 with git, jq and
# curl). Nothing else from the host is used except the static ripgrep binary.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="${1:-$(mktemp -d)}"
if [ $# -gt 0 ]; then shift; fi

image="localhost/laya-eval-ubuntu:24.04"
args=()
while [ $# -gt 0 ]; do
  case "$1" in
    --image) image="$2"; shift 2 ;;
    *) args+=("$1"); shift ;;
  esac
done

if [ -z "$(podman images -q "$image" 2>/dev/null)" ]; then
  echo "search-compare-container: image $image not found" >&2
  echo "search-compare-container: build it first (see the docs)" >&2
  exit 1
fi

# The base image ships no ripgrep; the local arm needs it. The host's rg is
# mounted read-only, and only a static binary is accepted: a dynamically
# linked host binary would not run inside the container, and letting the run
# start would make the comparison silently meaningless.
rg_path="$(command -v rg || true)"
if [ -z "$rg_path" ]; then
  echo "search-compare-container: ripgrep not found on the host; the search comparison needs it" >&2
  exit 1
fi
if ! file "$rg_path" | rg -q 'static'; then
  echo "search-compare-container: host rg at $rg_path is not static; refusing to mount a binary that may not run in the container" >&2
  exit 1
fi

# A dirty work directory would silently carry stale sockets, repositories
# and clones into the run — refuse it rather than compare the wrong thing.
if [ -d "$work" ] && [ -n "$(ls -A "$work" 2>/dev/null)" ]; then
  echo "search-compare-container: work directory $work is not empty; pass a fresh one" >&2
  exit 2
fi

echo "search-compare-container: image $image, work directory $work (created if absent)"
mkdir -p "$work"

mounts=(
  -v "$repo_root:/repo:ro"
  -v "$work:/work"
  -v "$rg_path:/usr/local/bin/rg:ro"
)

# The repository is mounted read-only; only the work directory is writable.
run_exit=0
podman run --rm --network=none \
  "${mounts[@]}" \
  "$image" \
  bash /repo/examples/graft/search-compare.sh /work "${args[@]}" || run_exit=$?

# The work directory printed by the runner is the container mount; the host
# path is the real one.
echo "search-compare-container: host work directory: $work (the container printed /work)"
exit $run_exit
