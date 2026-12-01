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
# The tree the checkpoint certifies is the tree the tests ran on: the command
# runs in the workspace the materialize step materialized, with the same
# commit ($CI_COMMIT_SHA), and green set refuses otherwise. The checkpoint is
# published for the branch the release is cut from — main for a tag.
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

branch="${CI_COMMIT_BRANCH:-main}"
export GRAFT_TOKEN="$(cat "$GRAFT_TOKEN_FILE")"

grafta="$(mktemp -d)/graft"
echo "ci-checkpoint: building the graft CLI from the tested tree"
CGO_ENABLED=0 go build -trimpath -o "$grafta" ./cmd/graft

args=()
for suite in $suites; do args+=(--suite "$suite"); done
echo "ci-checkpoint: publishing the checkpoint of $branch at $CI_COMMIT_SHA (suites: $suites)"
"$grafta" green set --branch "$branch" --commit "$CI_COMMIT_SHA" "${args[@]}"
