# Graft quickstart

This walks through a single-machine setup: one standalone Gitaly, two agents
with different policy rules, a `graft-cache` daemon in front of it, and the
`graft` CLI as an agent workspace. It takes about ten minutes by hand.

Every request must be authenticated: the server refuses anonymous callers.
Each agent is an SSH key pair and signs every request with its private key, so
the policy decides on the agent that signed and one agent cannot act as the
other. The shared token of `[auth]` is for operators only. Read
[LIMITATIONS.md](LIMITATIONS.md), Security limitations, before you give a key
to anything you do not control.

[`examples/graft/quickstart.sh`](../../examples/graft/quickstart.sh) runs the
same steps non-interactively, under one work directory, and is the fastest way
to see Graft work. The steps below explain what the script does.

## 1. Build the binaries

From a checkout of this repository, with the Gitaly build dependencies
installed (see "Installation" in the Gitaly part of the [README](../../README.md)):

```shell
make build
mkdir -p /var/lib/graft/bin
cp _build/bin/gitaly _build/bin/gitaly-hooks _build/bin/gitaly-ssh /var/lib/graft/bin/
cp _build/bin/graft _build/bin/graft-cache /usr/local/bin/
```

`make build` compiles the bundled Git and embeds it, with `gitaly-hooks` and
`gitaly-ssh`, into the `gitaly` binary. A plain `go build ./cmd/gitaly` does not
build them and fails on a fresh checkout. The example configuration sets
`bin_dir` to `/var/lib/graft/bin`.

## 2. Create the configuration

```shell
mkdir -p /var/lib/graft/repos /var/lib/graft/run /etc/graft/tokens
cp examples/graft/config.toml /etc/graft/config.toml
```

The example defines two agents, `planner` and `builder`, a storage at
`/var/lib/graft/repos`, and a policy. `planner` may land on `main`. Everybody
else may not, and every branch is open to all callers. See
[CONFIGURATION.md](CONFIGURATION.md) for every key.

Create the SSH key pair of each agent. The private key stays with the agent
(here under `/etc/graft/tokens` for the walkthrough), and the public key is
what the configuration references through `public_key_file`:

```shell
for agent in planner builder; do
  ssh-keygen -q -t ed25519 -N '' -C "graft-$agent" -f "/etc/graft/tokens/$agent"
done
```

The server reads the public keys at startup, so restart it after a key change.
An agent authenticates by signing every request; there is no agent token.

## 3. Start Gitaly in standalone mode

```shell
/var/lib/graft/bin/gitaly serve /etc/graft/config.toml
```

With `[graft] standalone = true`, Gitaly needs no GitLab URL or secret. Every
access check is answered from the policy.

## 4. Create a repository

Creating a repository is an operator action: it needs the shared token of the
`[auth]` section, and an agent-signed request is refused. `--initial-commit` gives the
repository a first commit (a `README.md`) on its default branch, `main`,
because a clone needs an existing branch:

```shell
GRAFT_ADDRESS=unix:/var/lib/graft/run/gitaly.sock \
GRAFT_TOKEN=change-me-shared-token \
GRAFT_USER=planner \
GRAFT_AUTHOR="planner <planner@example.com>" \
graft repo create demo.git --initial-commit --branch feature/demo
```

The initial commit passes the policy like any write, as the user of
`GRAFT_USER`: here `planner`, who may write `main`. `--branch feature/demo`
also creates `feature/demo` at the initial commit, which the builder lands on
below. The command converges on the state it asks for: if it fails part way,
run it again, and it does only what is left (`graft repo create -h` has the
rules).

## 5. Start the cache daemon

`graft-cache` sits between clients and Gitaly. Run one daemon per node:

```shell
graft-cache \
  --listen unix:/var/lib/graft/run/cache.sock \
  --upstream unix:/var/lib/graft/run/gitaly.sock \
  --tier daemon \
  --max-bytes 1073741824 \
  --metrics-addr 127.0.0.1:9236 \
  --token change-me-shared-token
```

The daemon keeps objects in memory only. It needs a token of its own to cache
reads made by a signed agent: a signature covers the caller's request, so the
tier cannot reuse it for the upstream requests it makes itself. Without
`--token`, such reads are forwarded uncached. With `--token` set, every client
that can reach the socket without credentials acts with that token, so keep the
socket private (see [ARCHITECTURE.md](ARCHITECTURE.md), Trust boundaries). For a regional tier that also stores
objects on disk, run another `graft-cache --tier cache --disk-dir /var/lib/graft/cache`
whose `--upstream` is the Gitaly socket, and point the daemon's `--upstream` at
it. Tiers chain: a daemon may point at a cache tier, which points at Gitaly.

Clients connect to the daemon's socket. Gitaly's own socket is for the cache
tier and administrative tools.

## 6. Clone and commit as the planner

The CLI reads its settings from the environment. `GRAFT_AGENT_KEY` is the path
of the agent's private key; every request is signed with it. Set `GRAFT_USER` to
the same agent name: it names the temporary branches of commits
(`graft/<user>/...`). The server uses the agent name of the key as the user ID of
every request whatever `GRAFT_USER` says, and the policy decides on the agent
that signed. The user ID is used verbatim in the branch name when it is a valid
reference name component, so a policy can grant
`refs/heads/graft/<agent>/**` to each agent. Other names, such as names with
spaces, become a lowercase slug of letters, digits and dashes.

```shell
export GRAFT_ADDRESS=unix:/var/lib/graft/run/cache.sock
export GRAFT_STORAGE=default
export GRAFT_AGENT_KEY=/etc/graft/tokens/planner
export GRAFT_USER=planner
export GRAFT_AUTHOR="planner <planner@example.com>"

graft clone "$GRAFT_ADDRESS" demo.git ./demo --branch main
cd ./demo
printf 'hello graft\n' > README.md
graft commit -m "Add README" --land main
```

`graft commit` writes the commit on a temporary branch,
`refs/heads/graft/<user>/<random>`. `--land main` then lands it on `main` with
`UserLand`. Without `--land`, the commit stays on the temporary branch, and
`graft land` lands it later.

## 7. Land a feature as the builder

The builder may not write to `main`, but it may write to any other branch:

```shell
export GRAFT_AGENT_KEY=/etc/graft/tokens/builder
export GRAFT_USER=builder
export GRAFT_AUTHOR="builder <builder@example.com>"

printf 'feature\n' > feature.txt
graft commit -m "Add feature" --land feature/demo    # allowed
printf 'nope\n' >> README.md
graft commit -m "Denied change" --land main          # refused by the policy
```

The refusal names the rule that decided it, for example `policy denies "builder"
to update "refs/heads/main" (rule 2)`. The commit stays on the builder's
temporary branch, and the land is pending. `graft land --abort` drops the
pending commit and keeps the local changes. `graft revert README.md` takes the
server's version.

## 8. Read history and follow the log

```shell
graft status
graft log                  # changeset log: sequence, reference, OIDs, operation, actor, time
graft blame README.md      # who last changed each line
graft history README.md    # commits that changed the file
graft cat main:README.md   # a file at a revision
graft watch               # follow new changesets until interrupted
```

The log lists every reference update the server accepted, including the
temporary branches. A land appears as `land` next to the `commit_files` and
`delete_branch` entries of its temporary branch. Each entry names the actor.

## 9. Sparse workspaces

Materialize only part of a large tree:

```shell
graft sparse docs/ src/api/
graft update               # moves the base to the branch tip; refuses if local changes touch updated files
```

## 10. Check the cache

With `--metrics-addr` set, the daemon serves its statistics as JSON:

```shell
curl -s http://127.0.0.1:9236/stats
```

`object_hits` grows when a read is served from memory. A second clone of the
same tip is a typical example.

## 11. Scratches

Most work is not a project: an agent writes a small tool — a few scripts — or
an HTML report, saves it, and is done. A **scratch** is that: a temporary
workspace with a bare UUID name — never a .git name — and a short
life (doc/graft/PLAN17.md). A scratch is not a repository: it has no mirror
requirement and none of the attributes of a formal repository. An agent
creates one and works in it like a temporary library, exports it when it is
done; an operator publishes it to the object store or promotes it to a
formal repository; and the sweep of the job layer archives it once it
expires, never directly deleting it.

```shell
# An agent creates a scratch and lands a change on it.
graft scratch create --ttl 24h          # <uuid>, with an initial commit
graft clone ADDR <uuid> workdir
# ... write tool.sh ...
graft commit -C workdir -m "Add tool" --land main

# The operator packages it, publishes it and promotes it.
graft scratch export <uuid> -o tool.tar
graft scratch publish <uuid>          # key: artifacts/<uuid>/<commit>.tar
graft scratch promote <uuid>          # formal: takes the mirror policy, wired to CI
```

`create`, `list` and `export` are on the agent allowlist; `publish` and
`promote` are operator actions. The published archive is served by the
observer at the key it returns, and an expired scratch is archived by
`graft scratch sweep` (the `graft-scratch-sweep` job).

The whole loop — two agents collaborating on one scratch, an HTML report as its
content, the export, the publish, the observer serving the archive over HTTP, the
promote (wired to CI: the pipeline file landed), and the sweep of a short-lived scratch — runs end to end in one
self-contained script, `examples/graft/scratch-report.sh`. It starts a standalone Gitaly with the storage
core, two named agents and the observer, walks the lifecycle and fails nonzero when
any step is wrong; nothing outside the work directory is written.

## Next steps

- [ARCHITECTURE.md](ARCHITECTURE.md) explains how the pieces interact.
- [CONFIGURATION.md](CONFIGURATION.md) lists the `[graft]` keys and the CLI settings.
- [LIMITATIONS.md](LIMITATIONS.md) lists what is not done yet.

## Testing a project

Graft runs none of a project's tests. A project keeps its own suites and tells
Graft two things: the command that runs them, and the commit that command was
run on (the checkpoint). A suite attaches to the place whose question it
answers:

| Suite | Where it runs | What it decides |
|---|---|---|
| unit (seconds, no service) | the workspace of the agent before it asks for a land; again in the CI, on the result | the change is right |
| integration (a database, containers, minutes) | the CI, on the commit the dry run named | the change is right once it is on the branch |
| end to end, slow or flaky | `graft-verify` after the land, or a nightly job | a broken tip is found and reverted, rather than blocking every queue entry |

The queue of one change is six commands, and the checkpoint is the only trust
anchor of the policy:

```
make test-unit                          # 1. cheap, local
graft land --dry-run --timestamp "$T"   # 2. the commit the land would produce
graft clone ADDR REPO DIR --at "$M"     # 3. its whole tree, no branch
(cd DIR && make test)                   # 4. both suites, on that tree
(cd DIR && graft green set --branch main --commit "$M" \
      --suite unit --suite integration)                    # 5. the checkpoint
graft gate check --branch main --result "$M"  #    the status check
graft land --timestamp "$T" --expect "$M"   # 6. land exactly the commit that was tested
```

The checkpoint is published in the workspace the suites ran on, because it
certifies the tree that was tested: a sparse or changed workspace certifies a
tree the suites never saw, and a branch that asks for the whole tree
(`require_full_tree`) refuses the land.

`--suite` says which suites ran on that tree, and a branch whose rule names
the suites a change needs (`require_suites = ["unit", "integration"]`) refuses
a land whose checkpoint certifies only some of them: the unit suite alone
never carries the land.

`--expect` holds the land to the commit the suites ran on: the server refuses
to write another one, so a branch that moved while the suites ran takes
nothing, and the queue computes the result again on the tip the branch holds.

A refusal carries a code, so that the queue branches on it and not on the
message: `graft gate check --json` prints it, and `graft land` prints the
code of a refusal it got. `stale_result` means the result is computed again,
`not_verified` means the checkpoint has to be published first, `no_review`
means the change waits for a reviewer.

[BRANCHES.md](BRANCHES.md#where-a-projects-tests-belong) says what each suite
decides, [VERIFY.md](VERIFY.md) says how the post-merge verifier runs one, and
[MIRROR.md](MIRROR.md) says how to publish the landed branches to another Git
host — one command, any HTTPS or SSH URL — while git-ai remains the authority,
and [UPGRADE.md](UPGRADE.md) says how a client moves itself to a release with
one command.
[`examples/graft/standard-project`](../../examples/graft/standard-project) is a
project with a unit suite and an integration suite, the queue that lands it and
the rules that keep `main` the ref of the CI. `run.sh` there runs the whole
loop against a real server in a temporary directory.
