#!/usr/bin/env bash
# ci-verdict.sh — the release gate's CI evidence.
#
#   deploy/ci-verdict.sh <tag-or-commit> [branch]
#   deploy/ci-verdict.sh v0.10.1
#   deploy/ci-verdict.sh 337f11a657ac86a41b50ae4fcb12b07fa265e55c main
#
# The pipeline publishes the verification checkpoint only after a fully green
# pipeline, so a green verdict is the release's evidence that the release
# commit passed the forge CI. This script asks the server whether the
# checkpoint of the branch the release is cut from names the release commit,
# and refuses otherwise. It fails closed: no address, no checkpoint, or a
# checkpoint that names another commit — the release does not proceed.
#
# The tier is not re-derived here: a formal release is gated by the tag
# pipeline (the strict lane, required), and an RC release by the same
# checkpoint (the strict lane advisory). What this script reads is the same
# evidence either way: the last checkpoint of the branch.
#
# Exit status 0 on a green verdict, 1 on any refusal.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"

ref="${1:?usage: deploy/ci-verdict.sh <tag-or-commit> [branch]}"
branch="${2:-main}"
repo="${GRAFT_REPO:-git-ai.git}"

# Shell credentials: a deploy on this host inherits the operator's graft
# settings; the cli.env is sourced when it is present and the shell has no
# address of its own (mirrors what the deploy/pipeline.sh flow expects).
if [[ -z "${GRAFT_ADDRESS:-}" ]] && [[ -f "$HOME/opt/git-ai/cli.env" ]]; then
  # shellcheck source=/dev/null
  source "$HOME/opt/git-ai/cli.env"
fi
: "${GRAFT_ADDRESS:?ci-verdict: no graft address — source ~/opt/git-ai/cli.env or set GRAFT_ADDRESS}"

commit="$(git -C "$root" rev-parse --verify "$ref^{commit}" 2>/dev/null)" || {
  echo "ci-verdict: $ref is not a commit of this repository" >&2
  exit 1
}

# shellcheck disable=SC2155
json="$(graft green show --branch "$branch" --repo "$repo" --json 2>&1)" || {
  echo "ci-verdict: cannot read the checkpoint of $branch: $json" >&2
  exit 1
}
checkpoint="$(jq -r '.checkpoint // empty' <<<"$json")"
tip="$(jq -r '.tip // empty' <<<"$json")"
suites="$(jq -r '[.suites[]?.suite] | join(", ")' <<<"$json" 2>/dev/null || true)"

if [[ -z "$checkpoint" ]]; then
  echo "ci-verdict: the branch $branch has no published checkpoint" >&2
  echo "ci-verdict: no pipeline has been green for a release commit of $branch" >&2
  exit 1
fi

if [[ "$checkpoint" != "$commit" ]]; then
  echo "ci-verdict: the checkpoint of $branch names $checkpoint, not the release $ref ($commit)" >&2
  echo "ci-verdict: cut the tag and wait for its pipeline to be green (or publish a fresh checkpoint)" >&2
  exit 1
fi

echo "ci-verdict: the checkpoint of $branch names $commit (suites: ${suites:-none reported})"
echo "ci-verdict: the release commit is covered by the forge CI"
