#!/usr/bin/env bash
# pipeline.sh — the whole road, from a commit to the production lane.
#
#   deploy/pipeline.sh [--promote] [--version VERSION] [--bundle PATH] [--lane staging]
#
#   0. check the release commit is covered by the forge CI — the gate that
#      makes a release "full CI green" rather than "a bundle built" (see
#      deploy/ci-verdict.sh);
#   1. build a release bundle from the current commit (or take --bundle);
#   2. deploy it to the staging lane;
#   3. run the integration suite against staging — a formal release's gate;
#   4. only with --promote, and only if the gate passed, replace production
#      with the same bundle.
#
# The version names the release: a formal release (vX.Y.Z) or an RC (vX.Y.Z-rcN).
# An RC allows the strict layers (fault injection, the git-master/prev matrix,
# the race detector) to fail on the forge — the pipeline that publishes the
# checkpoint treats them as advisory. A formal release requires them green.
# The integration suite is required for both: it is not one of the strict layers.
#
# Without --promote the run stops after the gate, which is the normal way to
# look at a release: the staging lane keeps it, production is untouched, and a
# later `deploy/promote.sh` re-checks the gate and finishes the job.
set -euo pipefail

# shellcheck source=deploy/lib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"

promote=0
version=""
bundle=""
lane="staging"
while [ $# -gt 0 ]; do
  case "$1" in
    --promote) promote=1; shift ;;
    --version) version="${2:-}"; shift 2 ;;
    --bundle) bundle="${2:-}"; shift 2 ;;
    --lane) lane="${2:-}"; shift 2 ;;
    -h|--help) sed -n '2,20p' "${BASH_SOURCE[0]}"; exit 0 ;;
    *) die "unknown argument: $1" ;;
  esac
done

[ "$lane" = "staging" ] || warn "the gate is meant for the staging lane; deploying $lane directly"

# The release mode comes from the version string: a -rc suffix is an RC.
mode="formal"
if [[ "$version" == *-rc* ]]; then
  mode="rc"
fi

# --- step 0: the CI evidence ----------------------------------------------
# The checkpoint of the branch the release is cut from names the release
# commit only when the forge pipeline ran the full gate for it. A formal
# release is refused if it lags; the same evidence gates an RC, whose strict
# layers are advisory by design.
if [ -z "$version" ]; then
  version="$(release_version "$(cd "$DEPLOY_DIR/.." && pwd)" "")"
fi
log "step 0: check the release commit is covered by the forge CI ($version)"
"$DEPLOY_DIR/ci-verdict.sh" "$version" main

if [ -z "$bundle" ]; then
  log "step 1/3: building the release ($mode)"
  bundle="$(RELEASE_VERSION="$version" "$DEPLOY_DIR/build-release.sh")"
  bundle="$(printf '%s\n' "$bundle" | tail -1)"
else
  log "step 1/3: using the bundle at $bundle ($mode)"
fi
[ -s "$bundle" ] || die "no bundle at $bundle"
version="$(basename "$bundle")"; version="${version%.tar.gz}"; version="${version#git-ai-release-}"

log "step 2/3: deploying $version to the $lane lane"
"$DEPLOY_DIR/deploy-lane.sh" "$lane" "$bundle"

log "step 3/3: running the integration suite on the $lane lane"
"$DEPLOY_DIR/integration-test.sh" "$lane" "$version"

if [ "$mode" = "rc" ]; then
  warn "$version is a release candidate: the strict CI layers may be green "
  warn "at the checkpoint, but the release is cut as an RC."
fi

if [ "$promote" = "1" ]; then
  if [ "$mode" = "rc" ]; then
    warn "promoting an RC to production — the formal release gate is not the evidence for this"
  fi
  log "the gate passed; promoting $version to the production lane"
  "$DEPLOY_DIR/promote.sh" "$version"
  log "done: production runs $version"
else
  log "the gate passed on the $lane lane; production is untouched"
  log "promote with: deploy/promote.sh $version"
fi
