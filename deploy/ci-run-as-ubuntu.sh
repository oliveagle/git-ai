#!/usr/bin/env bash
# ci-run-as-ubuntu.sh — sourced by the lanes and the gate (deploy/ci-lane.sh,
# deploy/ci-gate.sh). When the invoking step starts as root, every command is
# re-run as the ubuntu user (uid 1000) of the CI image; otherwise the block
# does nothing and the file returns.
#
# The suite simulates failed writes by making directories read-only; a root
# process never obeys that, so the tests fail as root no matter how green the
# tree is. The image itself stays root — the deep lane starts postgres as
# root before calling the lane. The re-exec is idempotent: the non-root run
# returns without doing anything.
if [[ "$(id -u)" -eq 0 ]]; then
  command -v runuser >/dev/null || { echo "ci-run-as-ubuntu: runuser is missing — cannot re-run the step as ubuntu" >&2; exit 1; }
  mkdir -p /ci/gocache
  chown -R ubuntu:ubuntu "$PWD" 2>/dev/null || echo "ci-run-as-ubuntu: could not chown the workspace to ubuntu" >&2
  echo "ci-run-as-ubuntu: re-running the step as ubuntu (the tests fail writes via permission bits)"
  exec runuser -u ubuntu -- bash "$0" "$@"
fi
