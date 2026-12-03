#!/usr/bin/env bash
# ci-lane.sh — run one depth tier of the forge CI (see .woodpecker.yaml).
#
#   deploy/ci-lane.sh <fast|deep|strict>
#
# The tier of the push is computed by deploy/ci-tier.sh; a lane that does not
# match the computed tier prints a skip line and exits 0. The whole branch
# module lives in ci-tier.sh, the whole lane policy lives here, and the pipeline
# (.woodpecker.yaml) is thin glue over the two.
#
#   fast   the dev loop, on feature branches: build, vet and the quick smoke
#          tests — the storage core, the configuration, the storage service,
#          the CLI, the SDK and the storage end-to-end tests, plus graft-agents.
#   deep   the protected branches and releases: the whole suite, the conformance
#          harness alone with its own timeout, the storage packages on the
#          reftable reference backend and both graft-agents modes.
#   strict formal releases only: on top of deep, the fault-injection tests,
#          the compatibility matrix and the race detector over the storage
#          core. On a release-candidate tag (tier rc) the same set runs as an
#          advisory signal and never fails the push.
#
# The verification checkpoint is published in a step of its own, after a
# fully green pipeline (deploy/ci-checkpoint.sh) — a lane that passed without
# the checkpoint step does not certify anything.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

lane="${1:?usage: ci-lane.sh <fast|deep|strict>}"
case "$lane" in
  fast|deep|strict) ;;
  *) echo "ci-lane: unknown lane $lane" >&2; exit 2 ;;
esac

tier="$(deploy/ci-tier.sh)"

matches=false
case "$lane" in
  fast)   [[ "$tier" == "fast" ]] && matches=true ;;
  deep)   [[ "$tier" == "deep" || "$tier" == "rc" || "$tier" == "strict" ]] && matches=true ;;
  strict) [[ "$tier" == "strict" || "$tier" == "rc" ]] && matches=true ;;
esac
if [[ "$matches" != "true" ]]; then
  echo "ci-lane: tier '$tier' — the '$lane' lane does nothing"
  exit 0
fi
# Re-run as the ubuntu user of the image when the lane starts as root —
# the tests simulate failed writes via permission bits, which a root process
# never obeys. See deploy/ci-run-as-ubuntu.sh.
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/ci-run-as-ubuntu.sh"
echo "ci-lane: tier '$tier' — the '$lane' lane"

# Tests that compare the machine git against the server's bundled git, and
# that read reftable repositories, need the machine git at git 2.45 or newer.
# The distribution git is older, so the bundled build stands in for it
# (doc/graft/TESTING.md). The bundled binary is not installed where git would
# find its subcommands, so it runs with GIT_EXEC_PATH pointing at the directory
# that holds them — a stock git has to be invoked the way the machine would,
# and that is part of how it is invoked.
use_bundled_git() {
  local gitdir="$root/_build/deps/git-prev/build"
  if [ -x "$gitdir/git" ]; then
    export PATH="$gitdir:$PATH"
    export GIT_EXEC_PATH="$gitdir"
    echo "ci-lane: bundled git ($("$gitdir/git" --version)) in PATH"
  fi
}


# The Makefile honors the rerun policy of the GitHub workflows this pipeline
# replaces; export it so a re-run failure that passes again leaves the lane
# green, with its visibility kept.
export CI=true


cmd_fast() {
  make build
  go vet ./internal/graft/... ./internal/gitaly/service/storagecore/... ./internal/gitaly/config/... ./cmd/graft/... ./sdk/...
  make test-go TEST_PACKAGES='./internal/graft/corestore/... ./internal/gitaly/config ./internal/gitaly/service/storagecore ./cmd/graft ./sdk'
  make test-go TEST_PACKAGES='./internal/graft/e2e' TEST_OPTIONS='-count=1 -run ^TestStorage'
  go -C tools/graft-agents test ./...
}

cmd_deep() {
  use_bundled_git
  make build
  echo "ci-lane: the whole suite except conformance"
  make test-go TEST_PACKAGES="$(go list ./... | sed '/internal\/graft\/conformance$/d' | tr '\n' ' ')"
  echo "ci-lane: the conformance harness, alone with its own timeout"
  make test-go TEST_PACKAGES='./internal/graft/conformance' \
    TEST_OPTIONS="-count=1 -timeout=${CONFORMANCE_TEST_TIMEOUT:-30m}"
  echo "ci-lane: the storage packages on the reftable reference backend"
  make test-with-reftable TEST_PACKAGES="$(go list ./internal/git/... ./internal/gitaly/service/... ./internal/gitaly/storage/... | tr '\n' ' ')"
  echo "ci-lane: graft-agents, both build modes"
  go -C tools/graft-agents test ./...
  CGO_ENABLED=0 go -C tools/graft-agents test ./...
}

cmd_strict() {
  use_bundled_git
  echo "ci-lane: fault injection — chaos, storage crash, GC across nodes"
  make test-go TEST_PACKAGES='./internal/graft/e2e' \
    TEST_OPTIONS="-count=1 -p=1 -run 'TestChaos|TestStorageCrashInjection|TestStorageGCAcrossNodes'"
  echo "ci-lane: compatibility matrix — git master and previous builds"
  make test-with-git-master TEST_PACKAGES="$(go list ./internal/git/... ./internal/gitaly/service/... ./internal/gitaly/storage/... | tr '\n' ' ')"
  make test-with-git-prev TEST_PACKAGES="$(go list ./internal/git/... ./internal/gitaly/service/... ./internal/gitaly/storage/... | tr '\n' ' ')"
  echo "ci-lane: race detector over the storage core"
  make race-go TEST_PACKAGES="$(go list ./internal/git/... ./internal/gitaly/service/storagecore/... ./internal/graft/corestore/... | tr '\n' ' ')"
}

case "$lane" in
  fast)
    cmd_fast
    ;;
  deep)
    cmd_deep
    ;;
  strict)
    if ! cmd_strict; then
      if [[ "$tier" == "rc" ]]; then
        echo "ci-lane: ADVISORY: the strict set failed — the tier is 'rc', not blocking the push" >&2
      else
        echo "ci-lane: ERROR: the strict set failed (tier 'strict')" >&2
        exit 1
      fi
    fi
    ;;
esac

echo "ci-lane: the '$lane' lane passed"
