#!/usr/bin/env bash
# dev-compare-container.sh — the dev-compare comparison in a throwaway
# container.
#
# The whole comparison runs inside a container with:
#   - the repository mount read-only  (nothing is written to the checkout),
#   - the work directory mount read-write (everything the run writes),
#   - the image's git, jq, curl and bash (the host's git configuration never leaks),
#   - no graft installation of its own (the binaries are copied from
#     _build/bin into the work directory),
#   - no network (--network=none): nothing leaves the container
#     (no registries, no DNS, no connections out).
#
# This is the isolation mode of the comparison: same workload, same server,
# same container, and a clean filesystem boundary. The host never sees the
# clones, the config, the sockets or the tokens.
#
# Usage: examples/graft/dev-compare-container.sh [WORK-DIR] [--agents N] [--changes N]
#                                                [--conflict-rate F] [--mode M] [--seed N]
#                                                [--max-attempts N] [--require-identical] [--image IMAGE]
# WORK-DIR defaults to a fresh temporary directory, kept after the run.
# --image overrides the base image (default: localhost/laya-eval-ubuntu:24.04).
#
# Requires: the binaries built in _build/bin (make build), podman, and the
# image (localhost/laya-eval-ubuntu:24.04 — ubuntu 24.04 with git, jq and
# curl). Nothing else from the host is used.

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
  echo "dev-compare-container: image $image not found" >&2
  echo "dev-compare-container: build it first (see the docs)" >&2
  exit 1
fi

# A dirty work directory would silently carry stale sockets, repositories
# and clones into the run — refuse it rather than compare the wrong thing.
if [ -d "$work" ] && [ -n "$(ls -A "$work" 2>/dev/null)" ]; then
  echo "dev-compare-container: work directory $work is not empty; pass a fresh one" >&2
  exit 2
fi

echo "dev-compare-container: image $image, work directory $work (created if absent)"
mkdir -p "$work"

# The repository is mounted read-only; only the work directory is writable.
run_exit=0
podman run --rm --network=none \
  --volume "$repo_root:/repo:ro" \
  --volume "$work:/work" \
  "$image" \
  bash /repo/examples/graft/dev-compare.sh /work "${args[@]}" || run_exit=$?

# The work directory printed by the runner is the container mount; the host
# path is the real one.
echo "dev-compare-container: host work directory: $work (the container printed /work)"
exit $run_exit
