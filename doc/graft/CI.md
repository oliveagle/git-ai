# CI on the forge (Woodpecker)

The forge CI is the forge's own pipeline, carried by the repository itself
(`.woodpecker.yaml`) and triggered by the mirror push to the Gitea forge —
the same trigger the promoted-scratch demos in
[examples/woodpecker/README.md](../../examples/woodpecker/README.md) use. The
pipeline covers git-ai (the server, the clients and the tools), not a
repository graft develops.

The point of the file is not an exact copy of the stale GitHub workflows
(.github/workflows/ci.yml is historical — GitHub is unreachable from this
network and the repo must not be pushed there). It is the same idea —
quick on feature branches, full on protected branches and releases — now
with a graduated test depth and a formal-release gate.

## The depth tiers

The tier is computed by `deploy/ci-tier.sh` — the branch module of the CI.
It is the single source of truth: the pipeline (via `.woodpecker.yaml`), the
release gate (via `deploy/pipeline.sh`) and everything else read it. It is
deliberately small and testable:

```shell
deploy/ci-tier.sh main          # deep
deploy/ci-tier.sh feat/foo     # fast
deploy/ci-tier.sh "" v0.11.0     # strict (formal)
deploy/ci-tier.sh "" v0.11.0-rc1 # rc
```

| Tier | Selected by | Runs | Blocks the push on failure |
| --- | --- | --- | --- |
| fast | feature branches (anything not protected) | the quick lane: build, vet and the smoke tests — storage core, config, CLI, SDK, storage e2e and graft-agents | yes (it is a lane) |
| deep | `main`, `release/*`, `ci/*` pushes | the full suite, the conformance harness alone with its own timeout, the storage packages on the reftable reference backend and both graft-agents modes | yes |
| rc | tags with `-rc` (e.g. `v0.11.0-rc1`) | deep, plus the strict layers as an advisory signal | the deep part blocks; the strict part never does |
| strict | tags without `-rc` (e.g. `v0.10.1`) | deep, plus the strict layers | yes — strict is required |

The fast lane is the dev loop: it stays small and green so it can be used
every push on a feature branch. The deep lane is the full gate that formal
releases depend on; running it on every protected branch push is the
environment where defects are caught before they reach a release.

The strict layers — the "extremely strict" tests of an RC — are:

- **fault injection**: chaos (`TestChaos*`), storage crash
  injection (`TestStorageCrashInjection`) and GC across nodes
  (`TestStorageGCAcrossNodes`)
- **the compatibility matrix**: `make test-with-git-master` and
  `make test-with-git-prev` over the storage scope
- **the race detector**: `make race-go` over git, the storage core and
  corestore

On an RC tag they run as an advisory signal: a failure is reported and
logged, never propagated. On a formal tag the same set is required — the
pipeline fails on it, and the checkpoint is never published.

**Known exclusions.** Two compatibility variants are red today and are not
part of the gate until fixed: `test-with-sha256` (SHA-256 server-side repos
against sha1 client-side repos) and `test-with-praefect` (topology setup
failure). See TESTING.md. Load/benchmarks are likewise not run in CI —
`make bench` clones the whole gitlab.com/gitlab-org/gitlab.git mirror,
which is not a CI concern. The Windows client build from the old GitHub
workflow is also out of scope here (the runner is a linux docker backend).

## The pipeline

`.woodpecker.yaml` runs six steps on every push:

1. **materialize** — clones the commit from graft into the workspace
   (`graft clone ... --at $CI_COMMIT_SHA`) into a subdirectory (`graft-src`) —
   the forge has already checked the repository out into $CI_WORKSPACE and
   `graft clone` refuses a non-empty directory. CI verifies what graft landed,
   not what the mirror happened to carry. (For a tag, the mirror and graft
   hold the same commit.) The materialize step then strips the workspace
   metadata (`.graft`), so the lanes test the plain tree of the commit — the
   tests assert what a plain clone of the commit does, and a workspace left
   in the tree would feed the ambient address and repository from its state
   to every command that is supposed to refuse on its own. The lanes also
   run in a clean environment (no `GRAFT_ADDRESS`, no `GRAFT_REPO`, no
   `GRAFT_TOKEN_FILE`) — the tests clear it themselves and expect the
   refusal. Only the materialize step (graft clone) and the checkpoint step
   (green set) carry the graft credentials.
2. **fast-lane** — `deploy/ci-lane.sh fast` (skips unless the tier is fast)
3. **deep-lane** — `deploy/ci-lane.sh deep` (skips unless the tier is deep,
   rc or strict)
4. **quality-gate** — `deploy/ci-gate.sh` (skips unless the tier is
   deep, rc or strict). The coverage and mutation gates of the repository's
   own code, on the tree that a release is cut from.
5. **strict-lane** — `deploy/ci-lane.sh strict` (skips unless the tier is
   rc or strict)
6. **checkpoint** — `deploy/ci-checkpoint.sh` (skips unless the tier is rc
   or strict). Publishes the verification checkpoint.

The lanes are self-gating shell steps — a tier that does not match prints
a skip line and exits 0, so the pipeline stays green and readable. Locally
(on a checkout, without a pipeline) the same commands run with the same
behavior; `make ci-fast` / `make ci-deep` / `make ci-strict` / `make ci-gate` are the same
entry points.

The **checkpoint** step only publishes for the release tiers:

- RC — certifies the deep suite, names the tag's commit.
- formal — certifies deep and strict, names the tag's commit.

Branch pushes publish no checkpoint: their verdicts live in the pipeline
status, and the release path must not accept a checkpoint that an ordinary
branch push published.

The checkpoint is published from the plain tree the lanes ran on, with the
same commit (`$CI_COMMIT_SHA`) the materialize step used — via
`graft green set --repo <repo>` (deploy/ci-checkpoint.sh), not from a
workspace. The workspace whole-tree check greenWholeTree does not run in
the CI path, so the checkpoint certifies the tree of the commit itself —
the server-side tree of `$CI_COMMIT_SHA`, which is what the lanes tested.


### The quality gate

The `quality-gate` step is the verification layer of this repository's own
code — the tree that a release is cut from. It runs on the protected
branches and the release tiers only (the dev loop stays build + vet +
smoke), and it is the last thing before the checkpoint publishes.

- `make gate-coverage` — the statement, block and branch coverage of the
  graft-owned scope (internal/graft, cmd/graft*, sdk, server/auth), via
  `tools/coverage/measure.sh`. Blocking on a test failure; the numbers
  print.
- `make gate-mutation` — the mutation score of the security-critical
  packages (agentkey, agentrefs, identity, lifecycle), required >= 95%,
  via `tools/coverage/gomut-gate.sh`. Blocking; green today.
- `make gate-complexity` — cyclomatic complexity, budget 15 — **advisory
  today**: dozens of functions in the main module and in tools/graft-agents
  exceed the budget. The step logs the violations and never fails on them;
  the defect is fixed by extraction, not by raising the budget.

The image carries the quality-gate tools (`ole-utils-ci`, `gomut`), so the
gate step needs no runtime download. The gate is not repo-wide by design:
the fast lane (a feature branch) skips it deliberately — a dev push is
judged by build + vet + smoke, and the release is judged by the gate.

### The image (deploy/ci-image/)

The pipeline image `git-ai-ci:v1` is built by `deploy/ci-image/build.sh`
(rebuild whenever the graft CLI changes, or whenever the image is removed
from the host). It carries:

- the graft CLI, statically linked, built from the named ref
- ole-utils-ci and gomut (the quality-gate tools), copied from the host
- rg and jq — the two host tools the gates shell out to (rg for
  tools/coverage/measure.sh, jq for tools/coverage/gomut-gate.sh), so the
  gate step does not fail on a missing binary
- the Go proxy the network reaches (goproxy.cn) — the default proxy is
  unreachable from the runner
- the Go toolchain of the host (staged from /usr/local/go; go.mod names 1.26.0)
- postgresql-16, the build toolchain of the bundled Git, the warm Go module cache

Steps request PostgreSQL via the `service postgresql start` command; the
`deep` and `strict` lanes export the DSN environment (`GRAFT_TEST_POSTGRES_DSN`,
`PGHOST`, `PGPORT`, `PGUSER`) — the fast lane needs nothing beyond a
working go toolchain.

## The release gate

The forge CI is the first half of the release; `deploy/pipeline.sh` is the
second. Its step 0 calls `deploy/ci-verdict.sh`, which requires the
checkpoint of the branch the release is cut from (main, by default) to
name the release commit. A checkpoint is published by the pipeline only
after a fully green pipeline, so this check is the release's CI evidence —
fail closed on any lag.

- a **formal release** (vX.Y.Z) needs the full green pipeline for the tag
  commit: the strict layers required, and the checkpoint certifying
  deep + strict. The integration suite (`deploy/integration-test.sh`, via
  pipeline.sh step 3) must pass on staging before the bundle can be
  promoted — that is the formal-release gate, and it is not advisory.
- an **RC** (vX.Y.Z-rcN) needs the checkpoint of the deep suite (the strict
  layers advisory). The integration suite is required for the staging
  deploy's gate — it is not one of the strict layers — and promoting an RC
  to production is explicitly marked in the log.

The full release flow is in [deploy/README.md](../../deploy/README.md).

## Local use

```shell
make ci-fast     # the quick lane
make ci-deep     # the full suite (needs PostgreSQL 16 + DSN env)
make ci-strict   # the strict layers on top of deep
make ci-gate     # the quality gate — coverage, mutation, complexity (skipped on fast)
```

The local targets pin the tier that asks for the lane they run: the
self-gating lanes read CI_COMMIT_BRANCH/CI_COMMIT_TAG from the pipeline
environment, so without them a local invocation picks the fast tier and the
deep/strict lanes skip. Locals pass the tier through the environment —
`main` (deep), a synthetic formal tag (strict), and nothing (fast).

Make sure the shell is inside the repository root when you run them.

deep and strict lanes need a PostgreSQL 16 and the standard environment:

```shell
service postgresql start   # or point PGHOST/PGPORT at a local cluster
export GRAFT_TEST_POSTGRES_DSN=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable
export PGHOST=127.0.0.1 PGUSER=postgres PGPORT=5432
```

The checkpoint step does not publish outside a pipeline (no
`CI_COMMIT_SHA`, no `GRAFT_TOKEN_FILE`).

## What this is not yet

- A managed `main` branch rule (`require_verified` + `require_suites`)
  would make the graft-side enforcement native — an unverified change
  cannot land on main at all. That is a server-side config change and an
  operator decision; this doc does not make it.
- Multiple pipeline environments (staging vs production CI images, build
  hardware). The runner is one docker host; keep it simple.
- Parallelizing the full suite across several pipeline steps. The
  conformance harness is deliberately separate from the rest of the suite
  (it is CPU-bound and wants the runner to itself), but the remaining
  packages run in one step for now — the formal gate favors correctness on
  a schedule over wall-clock time.

### The re-exec and the per-run build cache

Every lane and the gate re-execute as the ubuntu user of the CI image when
they start as root (`deploy/ci-run-as-ubuntu.sh`) — the suite simulates failed
writes via permission bits, which a root process never obeys. The re-exec
also owns the Go build cache (`/ci/gocache`): the pipeline's per-run workspace
volume shadows the image's baked chmod-777 `/ci/gocache`, so the mkdir in the
re-exec would otherwise leave an unwritable 755 directory for ubuntu — the
step dies on `go` before the build starts. The fix is to chmod the cache in
the re-exec, where it lives, with the same 777 the image bakes.

The lanes therefore always see the same cache permissions, whether the
workspace is a bind mount or a per-pipeline volume.

### The baked git-filter-repo

The bake also carries `git-filter-repo` — the one-file tool the cleanup
tests need. It is a `prepare-tests` prerequisite, and the Makefile's own
recipe fetches the upstream script from github.com, which the container
cannot reach — the step died with make exit 2 before the build started.
The bake script therefore writes the script into `_build/bin` and leaves
the marker file old (2020), so make never re-fetches at run time. A
`BAKE_SOURCE` tree without it fails loudly at bake time instead of
silently at pipeline time.

### The faithful re-run and the pipeline's own fast-lane (2026-12-03)

The fast lane was re-run against a clean per-pipeline workspace and a fresh
build cache — the same container, the same commands the pipeline runs
(`bash deploy/ci-lane.sh fast`), no graft credentials in the environment:
the whole lane passed (the Makefile build, vet, the smoke packages, the e2e
storage suite and graft-agents, all green). The pipeline's own fast-lane step
still failed in under ten seconds with make's exit code 2 — the re-exec and
the workspace volume are the candidates, not the tree under test. This
failure is recorded here so that the next change to the pipeline is made
against a known baseline, not an unknown one.
