#!/usr/bin/env bash
# ci-tier.sh — the branch module of the forge CI: the mapping from a branch
# or a tag to a test-depth tier.
#
#   deploy/ci-tier.sh [BRANCH] [TAG]
#
# BRANCH defaults to the pipeline's $CI_COMMIT_BRANCH; TAG defaults to
# $CI_COMMIT_TAG. A release tag (a tag that looks like a version) selects a
# release tier; anything else selects the tier of its branch.
#
# The tiers, in the order the pipeline runs them:
#
#   fast   feature branches (anything not protected). The quick lane: a few
#          smoke tests and the vet/build, not the whole suite. The dev loop.
#   deep   pushes to protected branches: main, release/*, ci/*. The full suite.
#   rc     release candidates: a tag with a `-rc` in its name (vX.Y.Z-rcN).
#          The deep tier, plus the strict layers as an advisory signal:
#          they run and may fail, and the failure does not block.
#   strict formal releases: a tag without a `-rc` in its name. The deep tier
#          plus the strict layers, as a required gate.
#
# The protected branches are the branches whose lands are released: a change
# that lands on one of them is what a release cuts from. The default is
# deliberately narrow — a protected branch is cheap to add, and forgetting
# one only makes a branch wait less.
#
# Exit status 0 on a definite answer, 2 on an invalid invocation.
# The answer is printed on stdout and nothing else.
set -euo pipefail

branch="${1:-${CI_COMMIT_BRANCH:-}}"
tag="${2:-${CI_COMMIT_TAG:-}}"

# A tag is a release; the shape of its name picks the release tier.
if [ -n "$tag" ]; then
  case "$tag" in
    *-rc*) echo "rc" ;;
    *)     echo "strict" ;;
  esac
  exit 0
fi

case "$branch" in
  main|release/*|ci/*) echo "deep" ;;
  *)                   echo "fast" ;;
esac
