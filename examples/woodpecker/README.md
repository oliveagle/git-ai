# Woodpecker CI with graft

Woodpecker watches a forge; graft is the source of truth. This directory is the
glue: a pipeline image that carries the `graft` CLI, and the pipeline that runs
in it. The two directions of the integration are separate and either one is
useful alone.

```
        agent / graft CLI / CI                     Woodpecker
                 |                                     |
                 | land (compare-and-swap)             | pipeline
                 v                                     v
   +-----------------------------+   mirror push   +-------------+
   | graft (gitaly, standalone)  | ---------------> |    Gitea    |
   | storage core: PG + S3       |  (a landed      |  (mirror)   |
   |                             |   branch)       +------+------+
   +-----------------------------+                        | webhook
                 ^                                        v
                 |  graft clone --at $CI_COMMIT_SHA   +---------+
                 +------------------------------------ | build   |
                 |  graft green set (the checkpoint)   +---------+
```

* **graft → CI.** A landed branch is published to the forge by the mirror
  worker ([MIRROR.md](../../doc/graft/MIRROR.md)); the push to the mirror is
  what starts the pipeline. The mirror holds the same commit ids, so
  `$CI_COMMIT_SHA` names a commit graft knows.
* **CI → graft.** The pipeline materializes the build's commit *from graft*
  (`graft clone --at`), tests that tree, and publishes the result as the
  branch's verification checkpoint (`graft green set`). A branch whose rule
  sets `require_verified` takes no land until the checkpoint covers it
  ([BRANCHES.md](../../doc/graft/BRANCHES.md)).

## Files

| File | What it is |
|---|---|
| `Dockerfile` | pipeline image: `alpine` + a statically linked `graft` |
| `build.sh` | builds the CLI from a commit of this repository and the image, tagged `graft-ci:<commit>` |
| `woodpecker.yaml` | the pipeline: clone from graft, check, publish the checkpoint |

```shell
./build.sh v0.7.0-48-g6201788       # the commit the server runs
docker run --rm graft-ci:latest graft version
```

Build the CLI with `CGO_ENABLED=0` so a musl image can run it — the release
binary is dynamically linked and needs glibc 2.38, which is why the server
itself runs in `ubuntu:24.04`. Building from the same commit as the server
keeps client and server on one protocol version.

The build stamps `internal/version.version`, so the pipeline can log the client
version that talked to the server (`▶  graft version` → `v0.7.0-48-g6201788`).
Handy when client and server drift: storage-core writes need one version on
both sides.

## The token in the pipeline


The pipeline never carries the token in YAML. The agent mounts it read-only
into every step, and the step sources it:

```yaml
# agent (compose): WOODPECKER_BACKEND_DOCKER_VOLUMES
WOODPECKER_BACKEND_DOCKER_VOLUMES: "/home/oliveagle/opt/git-ai/tokens/shared:/run/graft/token:ro"
```

```yaml
# step
commands:
  - export GRAFT_TOKEN="$(cat "$GRAFT_TOKEN_FILE")"
```

The mount hands out the **shared** token, which is an operator credential: any
pipeline on that runner can create repositories and delete references. A
deployment that runs pipelines from more than one repository should give CI its
own identity instead — a `[[graft.agent]]` in the server configuration with its
own `token_file`, mounted in place of the shared one, plus a `[[graft.policy]]`
that scopes what it may write:

```toml
[[graft.agent]]
name = "woodpecker-ci"
token_file = "/home/oliveagle/opt/git-ai/tokens/woodpecker-ci"
```

The agent section is read at startup, so that change is a restart, not a
`SIGUSR1`.

Two things to know when you switch:

1. **The token file must exist on the runner host, not on the server host.**
   The server reads it at startup; the agent mounts it from its own file
   system. If the path is missing there, Docker creates a *directory* at the
   container path, and the step fails with

   ```
   cat: read error: Is a directory
   graft clone: ... rpc error: code = Unauthenticated desc = authentication required
   ```

   Provision the value on the runner out of band (`dotvault`, OpenBao, or the
   same install step that copies `tokens/shared`), then point the mount at it.
2. **Only one of the two identities is in use at a time.** oleNas01 has the
   `woodpecker-ci` agent configured since 2026-11-23, but its token lives on
   the NAS only, so the runner still mounts `tokens/shared`; the demo below ran
   with the shared token. Flip the mount when the file is provisioned, and add
   a `[[graft.policy]]` that limits `woodpecker-ci` to the repositories it owns.

## Deployed on oleNas01 (2026-11-23)

| Piece | Where |
|---|---|
| lockstep server (prod lane) | `git-ai-gitaly`, gitaly `0.0.0.0:8075`, cache `0.0.0.0:8076` |
| CI reachable address | `tcp://192.168.2.190:8076` (LAN), `tcp://10.126.126.6:8076` (VPN) |
| Woodpecker server | `woodpecker-server`, `10.126.126.6:8000`, gRPC `10.126.126.6:9002` |
| Woodpecker agent | `woodpecker-runner` on oleworkstation01, docker backend |
| demo repository | graft `woodpecker-smoke.git`, mirrored to `oliveagle/woodpecker-smoke` |
| CI image | `graft-ci:6201788` on the runner host |
| server config | `~/opt/git-ai/config.toml`: `[[graft.agent]] woodpecker-ci` (token file on the NAS) and `[[graft.branch]] ci-gate require_verified` |
| demo state | `main` green at `3e306adec079`; `ci-gate` is the gated branch used to show the refusal |

`8076` was **not** open on oleNas01 until 2026-11-23: `INPUT` jumps to the
`SYY-INPUT` chain, which ends in `REJECT`, and the graft ports had no rule
before the jump. Any rule appended to the end of `INPUT` is dead code. Open a
port by inserting *before* the jump:

```shell
pos=$(iptables -L INPUT -n --line-numbers | awk '/SYY-INPUT/{print $1; exit}')
iptables -I INPUT "$pos" -s 192.168.0.0/16 -p tcp --dport 8076 -j ACCEPT
iptables -I INPUT "$((pos+1))" -s 10.126.0.0/16 -p tcp --dport 8076 -j ACCEPT
iptables-save > /etc/iptables/rules.v4
```

## Wiring a promoted scratch

`graft scratch promote` wires CI at the same time it flips the scratch to a
formal repository: it lands a `.woodpecker.yaml` on the branch HEAD points to
— the same file as `woodpecker.yaml` above, with the server address and the
relative path of the repository substituted into it. The pipeline is
repo-carried config: the file is checked in, edited and owned by the
repository. An already-present `.woodpecker.yaml` is kept as-is.

The land goes through the same gates as any other push — the branch policy,
and a required mirror policy, which needs a mirror target registered before
the wiring can be landed. When the wiring is refused, the promote still flips
the kind and the CLI reports both facts; the operator lands the file by hand
once the policy allows. What the promote does *not* do is the rest of the
wiring below: no mirror target is created, no Woodpecker activation, no
branch rule. The promote hands the repository its pipeline file; the steps in
the next section wire the rest.

## Wiring a repository

1. Create the repository in graft — it needs a mirror target before it takes a
   push:

   ```shell
   graft repo create shop.git --initial-commit --default-branch main
   graft mirror queue add gitea-shop --repo shop.git \
     --url http://10.126.126.6:3100/oliveagle/shop \
     --branch main --token-env GITEA_TOKEN --username oliveagle --allow-insecure-http
   graft mirror queue add workstation-shop --repo shop.git \
     --url ssh://oliveagle@192.168.2.165/home/oliveagle/git-ai-backup/shop.git \
     --branch main --ssh-key ~/.ssh/id_ed25519 --known-hosts ~/.ssh/known_hosts
   ```

   A mirror whose branch holds commits graft does not know (a pre-existing
   forge repository) refuses the first land with `invalid commit`; publish the
   graft branch over it once with `--force` on the target.
2. Land `woodpecker.yaml` in the repository, adapted to it. A repository promoted from a scratch already has the file landed — see "Wiring a promoted scratch" above; adjust it to the deployment.
3. Enable the repository in Woodpecker (the webhook is created on activation);
   the first push from the mirror then runs the pipeline.
4. Make the result count: give the branch a rule, and reload the server with
   `SIGUSR1` (branch rules and the access policy are read again then).

   ```toml
   [[graft.branch]]
   name = "main"
   require_verified = true
   ```

   `graft gate check --branch main --repo shop.git --commit <oid>` answers what
   a land would do before it is attempted.

## What it looks like when it works

Pipeline steps of the demo (`oliveagle/woodpecker-smoke#5`):

```
clone        success      # from Gitea, to trigger the build
graft-clone  success      # graft clone --at 89e60a051383 ...
check        success
checkpoint   success      # graft green set --branch main --commit 89e60a0...
```

```
$ graft green show --branch main --repo woodpecker-smoke.git
the checkpoint of the branch main is 89e60a051383af32cfecbe0b085589695117acc2: the branch is green
the checkpoint certifies the whole tree of the commit 89e60a051383af32cfecbe0b085589695117acc2
```

With `ci-gate` under `require_verified`, before the checkpoint existed:

```
$ graft gate check --branch ci-gate --repo woodpecker-smoke.git --commit 89e60a0...
the change 89e60a0... may not land on ci-gate: the verification checkpoint of the
branch "ci-gate" does not cover its tip 050d27d...
```

after `graft green set --branch ci-gate --commit 050d27d...`:

```
$ graft gate check --branch ci-gate --repo woodpecker-smoke.git --commit 89e60a0...
the change 89e60a0... may land on ci-gate
```

## Alternatives

* `graft-verify` ([VERIFY.md](../../doc/graft/VERIFY.md)) runs the suite on the
  server side, moves the same checkpoint and can bisect and revert a breaking
  land. Use it when the tests can run next to the storage core and CI should
  not hold a credential; use Woodpecker when the suite needs the CI image,
  services or a matrix.
* `graft green set --suite` records one suite per reference, for a branch whose
  rule lists `require_suites` (unit *and* integration, say).
* A merge-queue branch uses `require_verified_result` instead: the CI asks what
  a land would produce, tests that commit, and publishes *it*.
