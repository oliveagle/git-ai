#!/usr/bin/env bash
# deploy/ci-image/build.sh — build the CI image for the forge pipeline of
# git-ai itself.
#
# Usage:
#   ./deploy/ci-image/build.sh [REF] [TAG]
#   ./deploy/ci-image/build.sh v0.10.1
#
# The pipeline image (git-ai-ci:v1 — the tag .woodpecker.yaml references)
# carries what the staged context put into it:
#
#   - the graft CLI, statically linked, built from the REF named here
#     (rebuild the image whenever the graft CLI itself changes — the same
#     reasoning as examples/woodpecker/build.sh)
#   - the Go toolchain of this machine (staged from /usr/local/go; go.mod
#     names the version)
#   - postgresql-16 and the build toolchain of the bundled Git
#   - ole-utils-ci and gomut (the quality-gate tools), copied from the host
#   - a warm Go module cache, downloaded inside the image build
#   - the bundled Git builds (master, prev and mvcc) and the git-filter-repo
#     tool, compiled once at image build time — the pipeline never fetches
#     the sources or the tool at run time (deploy/ci-image/bake-git.sh)
#
# The image is built on the runner host (.woodpecker.yaml steps run on it);
# it is also tagged git-ai-ci:<commit> for a release to pin.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
ref="${1:-HEAD}"
tag="${2:-git-ai-ci:v1}"
commit="$(git -C "$repo" rev-parse --short "$ref")"
version="$(git -C "$repo" describe --tags --always --dirty 2>/dev/null || echo unknown)"

command -v docker >/dev/null || { echo "build.sh: docker is missing" >&2; exit 1; }

work="$(mktemp -d)"
cleanup() {
  git -C "$repo" worktree remove --force "$work/src" 2>/dev/null || true
  rm -rf "$work" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

git -C "$repo" worktree add -q --detach "$work/src" "$ref"
# The bundled Git, baked once: the image carries the sources, the meson
# build trees and the built binaries, so the pipeline never fetches at run
# time. The mvcc pin lives only on GitLab, so it is built by the Makefile
# rule that fetches it (deploy/ci-image/bake-git.sh).
bash "$here/bake-git.sh" "$work/src"
(cd "$work/src" && CGO_ENABLED=0 GOFLAGS=-mod=readonly go build \
  -trimpath -ldflags "-s -w -B gobuildid -X github.com/feder-cr/git-ai/internal/version.version=$version" \
  -o "$work/graft" ./cmd/graft)

for tool in ole-utils-ci gomut; do
  src="$(command -v "$tool" || true)"
  [ -n "$src" ] || { echo "build.sh: $tool is missing on the host" >&2; exit 1; }
  # Follow the symlink: the bake-in needs the resolved binary, not a link
  # to a host path.
  cp -L "$src" "$work/$tool"
done

mkdir -p "$work/context/bake/bin"
cp -a "$work/src/_build/deps" "$work/context/bake/deps"
cp -a "$work/src/_build/bin/gitaly-git-master" "$work/src/_build/bin/gitaly-git-prev" "$work/src/_build/bin/gitaly-git-mvcc" "$work/context/bake/bin/"
cp -a "$work/src/_build/bin/gitaly-git-http-backend-master" "$work/src/_build/bin/gitaly-git-http-backend-prev" "$work/src/_build/bin/gitaly-git-http-backend-mvcc" "$work/src/_build/bin/gitaly-git-remote-http-master" "$work/src/_build/bin/gitaly-git-remote-http-prev" "$work/src/_build/bin/gitaly-git-remote-http-mvcc" "$work/context/bake/bin/"
cp -a "$work/src/_build/bin/git-filter-repo" "$work/context/bake/bin/"

mkdir -p "$work/context/tools/graft-agents"
cp "$work/graft" "$work/context/graft"
cp -rL /usr/local/go "$work/context/go-dir"
cp "$work/ole-utils-ci" "$work/context/ole-utils-ci"
cp "$work/gomut" "$work/context/gomut"
cp "$repo/go.mod" "$repo/go.sum" "$work/context/"
cp "$repo/tools/graft-agents/go.mod" "$repo/tools/graft-agents/go.sum" "$work/context/tools/graft-agents/"
mkdir -p "$work/context/tools/gotestsum"
cp "$repo/tools/gotestsum/go.mod" "$repo/tools/gotestsum/go.sum" "$work/context/tools/gotestsum/"

docker build \
  -t "$tag" \
  -t "git-ai-ci:${commit}" \
  -f "$here/Dockerfile" \
  "$work/context"

printf 'built %s (graft %s, go %s)\n' "$tag" "$version" "$(go version | awk '{print $3}')"
