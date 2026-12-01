#!/bin/sh
# Build the CI image for a commit of this repository.
#
#   ./build.sh                       # HEAD
#   ./build.sh v0.7.0-48-g6201788    # the tag or commit the server runs
#
# The graft CLI is built CGO_ENABLED=0 so a scratch/alpine image can run it,
# and the image is tagged graft-ci:<commit>. The build needs no network beyond
# the Docker base image and the module cache.
set -eu

ref="${1:-HEAD}"
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work="${TMPDIR:-/tmp}/graft-ci-build.$$"
mkdir -p "$work"

cleanup() {
	git -C "$root" worktree remove --force "$work/src" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT INT TERM

git -C "$root" worktree add -q --detach "$work/src" "$ref"
version=$(git -C "$work/src" describe --tags --always)
commit=$(git -C "$work/src" rev-parse --short HEAD)

( cd "$work/src" && CGO_ENABLED=0 GOFLAGS=-mod=readonly go build \
	-trimpath -ldflags "-s -w -B gobuildid -X github.com/feder-cr/git-ai/internal/version.version=$version" -o "$here/graft" ./cmd/graft )

tag="graft-ci:$commit"
docker build -t "$tag" -t graft-ci:latest "$here"
printf 'built %s (graft %s)\n' "$tag" "$version"
