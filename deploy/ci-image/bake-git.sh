#!/usr/bin/env bash
# deploy/ci-image/bake-git.sh — build the bundled Git builds (master, prev
# and mvcc) into $<tree>/_build, so the pipeline never fetches the source
# at run time.
#
# Usage:
#   bake-git.sh <tree-root>
# The bake carries:
#   _build/deps/git-master/  the source tree and the meson build tree
#   _build/deps/git-prev/    the same, for the default build
#   _build/deps/git-mvcc/    the same, for the mvcc build
#   _build/deps/*.version    the marker file the Makefile compares against
#                            (its content is the pinned revision and the
#                            meson options, with the shell-quoted prefix
#                            stripped — the same content the Makefile's
#                            own recipe writes)
#   _build/bin/gitaly-git-*  the nine built binaries
#   _build/bin/git-filter-repo  the one-file git-filter-repo tool (a
#                            prepare-tests prerequisite), with its marker
#                            old so make never re-fetches at run time
#
# The master and prev pins come from GitHub tarballs (the default make
# chain fetches them from GitLab, which this network cannot reach). The
# mvcc pin lives only on GitLab, so the mvcc source is fetched and built
# with the Makefile's own rule chain.
#
# BAKE_SOURCE: a tree that already holds a validated bake (a previous
# prototype or a handoff). When set, the bake is copied from there instead
# of being rebuilt — the fresh fetch needs GitHub/GitLab, which this network
# cannot reach. The copied layout is identical to the fresh path.
set -euo pipefail

root="${1:?usage: bake-git.sh <tree-root>}"
deps="$root/_build/deps"
bin="$root/_build/bin"

if [ -n "${BAKE_SOURCE:-}" ]; then
  src="$BAKE_SOURCE"
  src_deps="$src/_build/deps"
  src_bin="$src/_build/bin"
  [ -d "$src_deps" ] || { echo "bake-git: BAKE_SOURCE=$src has no _build/deps" >&2; exit 1; }
  [ -d "$src_bin" ] || { echo "bake-git: BAKE_SOURCE=$src has no _build/bin" >&2; exit 1; }
  count="$(find "$src_bin" -maxdepth 1 -name 'gitaly-git-*' -type f | wc -l)"
  [ "$count" -ge 9 ] || { echo "bake-git: BAKE_SOURCE=$src has only $count gitaly-git-* binaries (need at least 9)" >&2; exit 1; }
  [ -f "$src_bin/git-filter-repo" ] || { echo "bake-git: BAKE_SOURCE=$src has no git-filter-repo — the pipeline would fetch it at run time" >&2; exit 1; }
  fr_version="$(sed -n 's/^GIT_FILTER_REPO_VERSION[[:space:]]*?=[[:space:]]*//p' "$root/Makefile" | head -1)"
  [ -n "$fr_version" ] || { echo "bake-git: cannot read GIT_FILTER_REPO_VERSION from the Makefile" >&2; exit 1; }
  mkdir -p "$deps"
  cp -a "$src_deps/." "$deps/"
  mkdir -p "$bin"
  find "$src_bin" -maxdepth 1 -name 'gitaly-git-*' -type f -print -exec cp -a {} "$bin/" \;
  cp -a "$src_bin/git-filter-repo" "$bin/git-filter-repo"
  marker="$deps/git-filter-repo.version"
  printf '%s' "$fr_version" > "$marker"
  touch -d '2020-01-01 00:00:00' "$marker"
  printf 'bake-git: reused the validated bake at %s\n  master: %s\n  prev:   %s\n  mvcc:   %s\n' \
    "$src" \
    "$("$bin/gitaly-git-master" --version)" \
    "$("$bin/gitaly-git-prev" --version)" \
    "$("$bin/gitaly-git-mvcc" --version)"
  exit 0
fi

master_sha="$(sed -n 's/^GIT_VERSION_MASTER[[:space:]]*?=[[:space:]]*//p' "$root/Makefile" | head -1)"
prev_sha="$(sed -n 's/^GIT_VERSION_PREV[[:space:]]*?=[[:space:]]*//p' "$root/Makefile" | head -1)"
[ -n "$master_sha" ] || { echo "bake-git: cannot read GIT_VERSION_MASTER from the Makefile" >&2; exit 1; }
[ -n "$prev_sha" ] || { echo "bake-git: cannot read GIT_VERSION_PREV from the Makefile" >&2; exit 1; }

# The marker-file content the Makefile's .version rule computes: revision
# plus the meson options with the shell-quoted prefix stripped. The file
# is intentionally left old (touched to 2020) so make sees the marker as
# older than the trees and never re-runs the fetch.
opts='-Dprefix=/usr/local -Dbuildtype=debugoptimized -Dcurl=enabled -Dexpat=disabled -Dgettext=disabled -Dgitweb=disabled -Diconv=enabled -Dpcre2=enabled -Dperl=disabled -Dpython=disabled -Drust=disabled -Dtests=false -Dwrap_mode=nofallback -Dsha1_unsafe_backend=openssl'

for tool in make meson ninja git curl; do
  command -v "$tool" >/dev/null || { echo "bake-git: $tool is missing" >&2; exit 1; }
done

for pair in master:"$master_sha" prev:"$prev_sha"; do
  name="${pair%%:*}"; sha="${pair#*:}"
  dir="$deps/git-$name"
  # Drop any previous git metadata before the tarball lands on it.
  if [ -d "$dir/.git" ]; then
    find "$dir/.git" -type f -print -delete
    find "$dir/.git" -depth -type d -empty -print -delete
  fi
  mkdir -p "$dir"
  ok=0
  for attempt in 1 2 3 4 5 6; do
    if curl -sSL --connect-timeout 30 --max-time 600 -o "$deps/git-$name.tar.gz" "https://github.com/git/git/archive/$sha.tar.gz"; then ok=1; break
    fi
    echo "bake-git: attempt $attempt failed — retrying in 20s" >&2
    sleep 20
  done
  [ "$ok" -eq 1 ] || { echo "bake-git: could not download the $name tarball — the network's github.com is unreachable" >&2; exit 1; }
  tar -xzf "$deps/git-$name.tar.gz" -C "$dir" --strip-components=1
  rm -f "$deps/git-$name.tar.gz"
  printf '%s' "$sha $opts" > "$deps/git-$name.version"
  touch -d '2020-01-01 00:00:00' "$deps/git-$name.version"
done

# The mvcc source lives only on GitLab: fetch it with the Makefile's own
# rule chain (git init + fetch + checkout + bake), which rewrites the
# marker file itself with the same content.
mkdir -p "$deps/git-mvcc"
( cd "$root" && make build-bundled-git-mvcc > "$deps/.mvcc-build.log" 2>&1 ) || {
  echo "bake-git: the mvcc build failed — see $deps/.mvcc-build.log" >&2
  exit 1
}

# Build the bake with make's own chain — the master and prev trees are
# skipped (the bake made everything up to date), the mvcc tree is built.
( cd "$root" && make build-bundled-git > "$deps/.bake-build.log" 2>&1 ) || {
  echo "bake-git: make build-bundled-git failed — see $deps/.bake-build.log" >&2
  exit 1
}
# git-filter-repo: the Makefile target (a prepare-tests prerequisite) fetches
# the upstream script, which the pipeline cannot do at run time. Bake it the
# way the Makefile would, then leave the marker old so make never re-fetches.
( cd "$root" && make git-filter-repo > "$deps/.git-filter-repo-build.log" 2>&1 ) || {
  echo "bake-git: could not bake git-filter-repo — the network's github.com is unreachable" >&2
  exit 1
}
touch -d '2020-01-01 00:00:00' "$deps/git-filter-repo.version"

# Drop the Go binaries that the pipeline re-creates: the bake carries the
# embedded git binaries only.
find "$bin" -maxdepth 1 -type f ! -name 'gitaly-git-*' ! -name 'git-filter-repo' -print -delete

bin_count="$(find "$bin" -name 'gitaly-git-*' -print | wc -l)"
[ "$bin_count" -ge 9 ] || { echo "bake-git: expected 9 gitaly-git-* binaries, found $bin_count" >&2; exit 1; }

printf 'bake-git: %s\n  master: %s\n  prev:   %s\n  mvcc:   %s\n' \
  "$root" \
  "$("$bin/gitaly-git-master" --version)" \
  "$("$bin/gitaly-git-prev" --version)" \
  "$("$bin/gitaly-git-mvcc" --version)"
