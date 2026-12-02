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
  # The Go build cache lives at /ci/gocache — inside the pipeline's per-run
  # workspace volume, where the image's chmod-777 /ci/gocache does not
  # survive (a volume shadows the baked one). mkdir here as root gives a
  # 755 dir owned by root; ubuntu could not create hex entries in it and
  # the step died on `go` before the build started. Permissions and ownership
  # must be (re)established here, not left to the baked image.
  mkdir -p /ci/gocache
  chmod 777 /ci/gocache
  chown -R ubuntu:ubuntu "$PWD" 2>/dev/null || echo "ci-run-as-ubuntu: could not chown the workspace to ubuntu" >&2
  echo "ci-run-as-ubuntu: re-running the step as ubuntu (the tests fail writes via permission bits)"
  exec runuser -u ubuntu -- bash "$0" "$@"
fi
