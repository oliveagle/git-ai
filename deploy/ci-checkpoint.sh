#!/usr/bin/env bash
# ci-checkpoint.sh — publish the verification checkpoint from the tested tree.
#
# The checkpoint is published in its own step, after a pipeline that passed
# every lane — the formal release's CI evidence (deploy/ci-verdict.sh reads
# it before it publishes a release). It is published only on release tiers:
#
#   tag vX.Y.Z            the checkpoint names the tag's commit and certifies
#                         the deep and the strict suites — the full formal gate
#   tag vX.Y.Z-rcN        the checkpoint names the tag's commit and certifies
#                         the deep suite (the strict set was advisory)
#
# A feature branch and a protected branch push publish no checkpoint: the
# forge pipeline carries those, and their verdicts live in the pipeline
# status. A release that has no green pipeline behind its commit publishes
# nothing, and the release gate refuses.
#
# The tree the checkpoint certifies is the tree of the commit the tests
# ran on: the pipeline materializes exactly that commit in a plain tree
# (the materialize step strips .graft, so no workspace remains to check),
# the lanes run in it, and this script builds the graft CLI from it. The
# checkpoint is published with the -repo flag, certifying the tree of the
# commit itself — the server-side tree of $CI_COMMIT_SHA, which is what the
# lanes tested. The checkpoint is published for the branch the release
# is cut from — main for a tag.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

tier="$(deploy/ci-tier.sh)"
case "$tier" in
  strict) suites="deep strict" ;;
  rc)     suites="deep" ;;
  *) echo "ci-checkpoint: tier '$tier' publishes no checkpoint"; exit 0 ;;
esac

[ -z "${CI_COMMIT_SHA:-}" ] && { echo "ci-checkpoint: no CI_COMMIT_SHA — not a pipeline run"; exit 0; }
[ -z "${GRAFT_TOKEN_FILE:-}" ] && { echo "ci-checkpoint: no GRAFT_TOKEN_FILE — not a pipeline run"; exit 0; }
[ -z "${GRAFT_REPO:-}" ] && { echo "ci-checkpoint: no GRAFT_REPO — not a pipeline run"; exit 0; }

branch="${CI_COMMIT_BRANCH:-main}"
export GRAFT_TOKEN="$(cat "$GRAFT_TOKEN_FILE")"

grafta="$(mktemp -d)/graft"
echo "ci-checkpoint: building the graft CLI from the tested tree"
CGO_ENABLED=0 go build -trimpath -o "$grafta" ./cmd/graft

args=()
for suite in $suites; do args+=(--suite "$suite"); done
echo "ci-checkpoint: publishing the checkpoint of $branch at $CI_COMMIT_SHA (suites: $suites)"
"$grafta" green set --repo "$GRAFT_REPO" --branch "$branch" --commit "$CI_COMMIT_SHA" "${args[@]}"
