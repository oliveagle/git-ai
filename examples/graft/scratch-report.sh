#!/usr/bin/env bash
# scratch-report: an agent develops an HTML report in a scratch, publishes it to
# the artifact store, and it is served by the observer — the full scratch
# lifecycle of doc/graft/PLAN17.md with a report as its content.
#
#   Act 1 — two agents, two SSH keys. The "writer" creates the scratch
#           (a bare UUID name — never a .git name — a short life, no mirror
#           requirement) and writes the report into it, landing on main. The "reviewer" lands
#           on the same scratch — multiple agents collaborating on one scratch.
#   Act 2 — the operator lists the scratch, exports the tar archive of the
#           branch, publishes the archive to the object store (the artifact
#           store of the deployment), and gets the key and the commit.
#   Act 3 — the observer serves the published artifact over HTTP: the key the
#           publish returned is a URL of the observer (/artifacts/<scratch>/
#           <commit>.tar). The script downloads it and checks it is byte
#           identical to the exported tar.
#   Act 4 — the operator promotes the scratch: it leaves the scratch listing
#           and takes the attributes of a formal repository, and is wired
#           to CI: the pipeline file is landed on the branch HEAD points to,
#           so the promoted repository carries its own CI config.
#   Act 5 — the sweep: a short-lived scratch (ttl 2s) expires, and the
#           operator sweeps it: it is archived through the archive lifecycle
#           (never deleted directly) and leaves the scratch listing. The
#           short life of a scratch, closed.
#
# Usage: examples/graft/scratch-report.sh [WORKDIR]
# WORKDIR defaults to a fresh temporary directory, kept after the run. The work
# directory must not contain spaces.
#
# Requires: the binaries from _build/bin (make build), git, jq, curl, ssh-keygen.
# Nothing is written outside the work directory; the processes are torn down
# on exit.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="${1:-$(mktemp -d)}"
if [ $# -gt 0 ]; then shift; fi

for binary in gitaly graft graft-observer; do
  if [ ! -x "$repo_root/_build/bin/$binary" ]; then
    echo "scratch-report: binary missing or not executable: $repo_root/_build/bin/$binary" >&2
    echo "scratch-report: run 'make build' in $repo_root first" >&2
    exit 1
  fi
done
for tool in git jq curl ssh-keygen tar; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "scratch-report: required tool not found: $tool" >&2
    exit 1
  fi
done

log() { printf '\n==> %s\n' "$*"; }

mkdir -p "$work/bin" "$work/repos" "$work/run" "$work/tokens" "$work/objects"

for binary in gitaly graft graft-observer; do
  cp "$repo_root/_build/bin/$binary" "$work/bin/$binary"
done

# Two agents, each with an SSH key pair. The public key is what the server
# holds; the private key signs every request of the agent.
log "Writing agent SSH keys"
for agent in writer reviewer; do
  ssh-keygen -q -t ed25519 -N '' -C "graft-$agent" -f "$work/tokens/$agent"
done

shared_token="scratch-report-$(date +%s)-${RANDOM}${RANDOM}"
port=$(( 8800 + RANDOM % 400 ))

log "Writing the configuration (standalone + storage core + two agents)"
cat > "$work/config.toml" <<EOF
bin_dir = "$work/bin"
socket_path = "$work/run/gitaly.sock"
runtime_dir = "$work/run"

[auth]
token = "$shared_token"

[[storage]]
name = "default"
path = "$work/repos"

[graft]
standalone = true

[graft.storage]
mode = "authoritative"
database = "sqlite:///$work/meta.db"
bucket = "file://$work/objects"
node_id = "node-a"

[[graft.agent]]
name = "writer"
public_key_file = "$work/tokens/writer.pub"

[[graft.agent]]
name = "reviewer"
public_key_file = "$work/tokens/reviewer.pub"

# Either agent may land on any branch of the scratch. The operator may land
# everywhere too: the promote lands the pipeline file on the branch HEAD
# points to. Any other actor is refused: an unmatched update is denied by
# the policy.
[[graft.policy]]
actor = "shared"
refs = ["refs/heads/**"]
allow = true

[[graft.policy]]
actor = "writer"
refs = ["refs/heads/**"]
allow = true

[[graft.policy]]
actor = "reviewer"
refs = ["refs/heads/**"]
allow = true
EOF

cleanup() {
  for pid in ${observer_pid:-} ${gitaly_pid:-}; do
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  done
}
trap cleanup EXIT

wait_for_socket() {
  local socket="$1"
  for _ in $(seq 100); do
    [ -S "$socket" ] && return 0
    sleep 0.1
  done
  echo "socket $socket did not appear" >&2
  return 1
}

log "Starting the standalone Gitaly"
"$work/bin/gitaly" serve "$work/config.toml" >"$work/gitaly.log" 2>&1 &
gitaly_pid=$!
if ! wait_for_socket "$work/run/gitaly.sock"; then
  echo "scratch-report: gitaly did not start — its log is:" >&2
  cat "$work/gitaly.log" >&2
  exit 1
fi

export GRAFT_ADDRESS="unix:$work/run/gitaly.sock"
export GRAFT_STORAGE=default

# as_agent runs a command signed with the SSH key of one agent, with the
# identity of that agent.
as_agent() {
  local agent="$1"; shift
  GRAFT_AGENT_KEY="$work/tokens/$agent" \
    GRAFT_USER="$agent" \
    GRAFT_AUTHOR="$agent <$agent@example.com>" \
    "$@"
}

log "writer: creating the scratch"
create_out="$(as_agent writer "$work/bin/graft" scratch create --ttl 1h --json)"
scratch="$(printf '%s' "$create_out" | jq -r .scratch)"
initial="$(printf '%s' "$create_out" | jq -r .initial_commit)"
[ -n "$scratch" ] && [ "$scratch" != "null" ] && [ -n "$initial" ] && [ "$initial" != "null" ] || {
  echo "scratch-report: the scratch was not created: $create_out" >&2; exit 1;
}
echo "  scratch $scratch  initial commit $initial"

log "writer: developing the HTML report in the scratch"
writer_dir="$work/writer-clone"
as_agent writer "$work/bin/graft" clone "$GRAFT_ADDRESS" "$scratch" "$writer_dir" --branch main
cat > "$writer_dir/report.html" <<EOF
<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Scratch report — an HTML report from a temporary workspace</title>
<style>
  body { font-family: system-ui, sans-serif; max-width: 46rem; margin: 2rem auto; padding: 0 1rem; line-height: 1.6; color: #1a1a1a; }
  h1 { font-size: 1.4rem; }
  code { background: #eee; padding: 0.1em 0.3em; border-radius: 3px; }
  table { border-collapse: collapse; width: 100%; margin: 1rem 0; }
  th, td { border: 1px solid #ddd; padding: 0.4rem 0.6rem; text-align: left; }
  th { background: #f6f6f6; }
</style>
</head>
<body>
<h1>HTML report from a scratch</h1>
<p>This report was developed by agent <code>writer</code> in a
<strong>scratch</strong> — a temporary workspace of <code>git-ai</code>, not a
formal repository: a bare UUID name — never a .git name — a short life,
no mirror requirement.</p>
<table>
  <tr><th>field</th><th>value</th></tr>
  <tr><td>scratch</td><td><code>$scratch</code></td></tr>
  <tr><td>agents</td><td><code>writer</code>, <code>reviewer</code></td></tr>
  <tr><td>branch</td><td><code>main</code></td></tr>
  <tr><td>status</td><td>to be published to the artifact store and served by the observer</td></tr>
</table>
<p>The scratch is published to the object store of the storage core and served
by the observer at <code>/artifacts/$scratch/&lt;commit&gt;.tar</code>.</p>
</body>
</html>
EOF
(
  cd "$writer_dir"
  as_agent writer "$work/bin/graft" commit -m "Add the HTML report" --land main
)

log "reviewer: collaborating on the same scratch"
reviewer_dir="$work/reviewer-clone"
as_agent reviewer "$work/bin/graft" clone "$GRAFT_ADDRESS" "$scratch" "$reviewer_dir" --branch main
printf '# Review appendix\n\n- writer committed report.html and landed it on main\n- reviewer audited the scratch and appended this note\n- published to the artifact store, served by the observer\n' > "$reviewer_dir/appendix.txt"
(
  cd "$reviewer_dir"
  as_agent reviewer "$work/bin/graft" commit -m "Append the review appendix" --land main
)

log "operator: listing the scratch and exporting the tar archive"
list_out="$(GRAFT_ADDRESS="$GRAFT_ADDRESS" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" "$work/bin/graft" scratch list --json)"
printf '%s' "$list_out" | jq -r '.scratches[] | select(.scratch == "'"$scratch"'")' | sed 's/^/  /'
printf '%s' "$list_out" | jq -e --arg s "$scratch" '.scratches[] | select(.scratch == $s) | .expires_at' >/dev/null \
  || { echo "scratch-report: the scratch is not listed" >&2; exit 1; }

tar_path="$work/report.tar"
GRAFT_ADDRESS="$GRAFT_ADDRESS" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
  "$work/bin/graft" scratch export "$scratch" -o "$tar_path"
tar -tf "$tar_path" | sed 's/^/  /'
for file in report.html appendix.txt; do
  tar -xOf "$tar_path" "$file" >/dev/null 2>&1 \
    || { echo "scratch-report: the archive does not contain $file" >&2; exit 1; }
done
echo "  the archive contains report.html and appendix.txt"

log "operator: publishing the archive to the artifact store"
pub_out="$(GRAFT_ADDRESS="$GRAFT_ADDRESS" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
  "$work/bin/graft" scratch publish "$scratch" --json)"
key="$(printf '%s' "$pub_out" | jq -r .key)"
commit="$(printf '%s' "$pub_out" | jq -r .commit)"
[ -n "$key" ] && [ -n "$commit" ] && [ "$key" != "null" ] && [ "$commit" != "null" ] || {
  echo "scratch-report: publish failed: $pub_out" >&2; exit 1;
}
expected_key="artifacts/$scratch/$commit.tar"
[ "$key" = "$expected_key" ] || {
  echo "scratch-report: unexpected key: $key (expected $expected_key)" >&2; exit 1;
}
echo "  key $key"

log "Starting the observer (the virtual site that serves the artifacts)"
"$work/bin/graft-observer" \
  --database "sqlite:///$work/meta.db" \
  --bucket "file://$work/objects" \
  --listen "127.0.0.1:$port" \
  --poll-interval 2s >"$work/observer.log" 2>&1 &
observer_pid=$!

health=""
for _ in $(seq 100); do
  if health="$(curl -sfS -m 2 "http://127.0.0.1:$port/api/artifacts" 2>/dev/null)"; then
    break
  fi
  sleep 0.1
done
[ -n "$health" ] || { echo "scratch-report: the observer did not answer" >&2; cat "$work/observer.log" >&2; exit 1; }

log "Checking the published artifact over HTTP"
printf '%s' "$health" | jq -r '.artifacts[] | select(.key == "'"$key"'") | .key' | sed 's/^/  /'
printf '%s' "$health" | jq -e --arg k "$key" '.artifacts[] | select(.key == $k)' >/dev/null \
  || { echo "scratch-report: the artifact is not listed by the observer" >&2; exit 1; }

served_path="$work/served.tar"
curl -sfS -m 10 "http://127.0.0.1:$port/$key" -o "$served_path" \
  || { echo "scratch-report: the artifact could not be served" >&2; exit 1; }
served_sha="$(sha256sum "$served_path" | cut -d' ' -f1)"
export_sha="$(sha256sum "$tar_path" | cut -d' ' -f1)"
[ "$served_sha" = "$export_sha" ] || {
  echo "scratch-report: served tar differs from the export tar" >&2
  echo "  served: $served_sha" >&2
  echo "  export: $export_sha" >&2
  exit 1;
}
echo "  served artifact is byte identical to the export tar (sha256 $served_sha)"

log "operator: promoting the scratch to a formal repository — and wiring CI"
promote_out="$(GRAFT_ADDRESS="$GRAFT_ADDRESS" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" GRAFT_USER=shared \
  "$work/bin/graft" scratch promote "$scratch" --json)"
printf '%s' "$promote_out" | jq -e --arg s "$scratch" '.scratch == $s and .promoted == "true" and (.pipeline_commit | length > 0)' >/dev/null \
  || { echo "scratch-report: the promote did not wire CI: $promote_out" >&2; exit 1; }
pipeline_commit="$(printf '%s' "$promote_out" | jq -r .pipeline_commit)"
echo "  wired CI: .woodpecker.yaml at $pipeline_commit"
list_after="$(GRAFT_ADDRESS="$GRAFT_ADDRESS" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" "$work/bin/graft" scratch list --json)"
printf '%s' "$list_after" | jq -e --arg s "$scratch" '[.scratches[] | select(.scratch == $s)] | length == 0' >/dev/null \
  || { echo "scratch-report: the scratch is still listed after the promote" >&2; exit 1; }

promote_export="$work/promoted.tar"
GRAFT_ADDRESS="$GRAFT_ADDRESS" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
  "$work/bin/graft" scratch export "$scratch" -o "$promote_export"
tar -tf "$promote_export" | rg "\.woodpecker\.yaml" >/dev/null \
  || { echo "scratch-report: the promoted repository does not carry .woodpecker.yaml" >&2; exit 1; }
echo "  the archive of the promoted repository carries .woodpecker.yaml"

log "operator: the short life — a short-lived scratch expires and is swept"
short_out="$(as_agent writer "$work/bin/graft" scratch create --ttl 2s --json)"
short_scratch="$(printf '%s' "$short_out" | jq -r .scratch)"
short_expires="$(printf '%s' "$short_out" | jq -r .expires_at)"
[ -n "$short_scratch" ] && [ "$short_scratch" != "null" ] && [ -n "$short_expires" ] && [ "$short_expires" != "null" ] || {
  echo "scratch-report: the short-lived scratch was not created: $short_out" >&2; exit 1;
}
echo "  short-lived scratch $short_scratch (ttl 2s)"
short_expiry_epoch="$(printf '%s' "$short_out" | jq -r '.expires_at | fromdateiso8601')"
while [ "$(date +%s)" -lt "$short_expiry_epoch" ]; do sleep 0.2; done
sleep 0.5

sweep_out="$(GRAFT_ADDRESS="$GRAFT_ADDRESS" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" \
  "$work/bin/graft" scratch sweep --json)"
sweep_scratches="$(printf '%s' "$sweep_out" | jq -r '.scratches')"
sweep_expired="$(printf '%s' "$sweep_out" | jq -r '.expired')"
sweep_archived="$(printf '%s' "$sweep_out" | jq -r '.archived')"
printf '%s' "$sweep_out" | jq -r '.tasks[] | select(.scratch == "'"$short_scratch"'") | .status' | sed 's/^/  sweep task status: /'
[ "$sweep_scratches" = "1" ] && [ "$sweep_expired" = "1" ] && [ "$sweep_archived" = "1" ] || {
  echo "scratch-report: the sweep did not archive the expired scratch: $sweep_out" >&2; exit 1;
}

list_after_sweep="$(GRAFT_ADDRESS="$GRAFT_ADDRESS" GRAFT_STORAGE=default GRAFT_TOKEN="$shared_token" "$work/bin/graft" scratch list --json)"
printf '%s' "$list_after_sweep" | jq -e --arg s "$short_scratch" '[.scratches[] | select(.scratch == $s)] | length == 0' >/dev/null \
  || { echo "scratch-report: the short-lived scratch is still listed after the sweep" >&2; exit 1; }
echo "  swept: the short-lived scratch left the listing, archived through the archive lifecycle"

log "Done — the full scratch lifecycle with a report"
echo "  scratch:   $scratch"
echo "  agents:    writer (report), reviewer (appendix)"
echo "  commit:    $commit"
echo "  archive:   $tar_path ($(stat -c%s "$tar_path") bytes, sha256 $export_sha)"
echo "  key:       $key"
echo "  served at: http://127.0.0.1:$port/$key"
echo "  promoted:  yes (the listing is empty)"
echo "  CI wired:  .woodpecker.yaml at $pipeline_commit"
echo "  swept:     yes (the short-lived scratch expired and was archived)"
echo
echo "scratch-report: OK — the HTML report was developed in a scratch, exported, published,"
echo "                  served by the observer (byte identical), promoted to a formal repository"
echo "                  (wired to CI: .woodpecker.yaml), and a short-lived scratch was swept"
