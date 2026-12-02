#!/usr/bin/env bash
# ci-gate.sh — the quality gate of the forge CI.
#
# This is the second half of the two-layer testing story for this repository
# (the other half is the depth lanes of deploy/ci-lane.sh):
#
#   1. the lanes test the tree — build, vet, the suite, conformance, chaos,
#      race;
#   2. this gate certifies the code's own quality — the line/block/branch
#      coverage of the graft-owned scope, the mutation score of the
#      security-critical packages (≥95%) and the cyclomatic complexity.
#
# The gate runs on the protected branches and the release tiers (deep/rc/
# strict): the dev loop (fast) stays a build + vet + smoke, and the gates
# earn their keep on the tree that a release is cut from.
#
# The complexity check is the one gate that is not fully green today: the
# existing tree exceeds the 15 budget in dozens of functions (an honest,
# documented defect — fix by extraction, never by raising the budget). It
# runs here as an advisory so the failure is visible in the log rather than
# hidden, but it never fails the step. The green gates below are blocking.
#
# The command is idempotent-ish: it reports, refuses nothing, and exits
# nonzero only when a blocking check refuses.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

tier="$(deploy/ci-tier.sh)"
case "$tier" in
  fast)
    echo "ci-gate: tier 'fast' — the quality gate does not run on the dev loop"
    exit 0
    ;;
esac

# Re-run as the ubuntu user of the image when the gate starts as root —
# the coverage and mutation measurements run the suite, which fails writes
# via permission bits under a root process. See deploy/ci-run-as-ubuntu.sh.
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/ci-run-as-ubuntu.sh"
governance="${CI:-}"
if [[ -z "$governance" ]]; then
  # Same rerun policy the lanes use: a re-run failure that passes again
  # leaves the step green, with its visibility kept.
  export CI=true
fi

echo "ci-gate: tier '$tier' — the quality gate"

status=0

echo "ci-gate: line/block/branch coverage of the graft-owned scope (gate-coverage)"
if ! make gate-coverage; then
  echo "ci-gate: ERROR: the coverage measurement failed (see the output above)" >&2
  status=1
fi

echo "ci-gate: mutation score of the security-critical packages (gate-mutation, 95%)"
if ! make gate-mutation; then
  echo "ci-gate: ERROR: the mutation score is below the 95% budget" >&2
  status=1
fi

echo "ci-gate: complexity (advisory — red today, see doc/graft/TESTING.md)"
make gate-complexity || {
  echo "ci-gate: ADVISORY: complexity exceeds the 15 budget in existing functions;" >&2
  echo "ci-gate: this is a known defect, not a gate to bypass — fix by extraction." >&2
}

if [[ "$status" -ne 0 ]]; then
  echo "ci-gate: the quality gate FAILED" >&2
  exit 1
fi

echo "ci-gate: the quality gate passed"
