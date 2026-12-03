# Testing

How this project is tested, from the fastest test to the slowest, and what a
change has to bring with it. The suite is not one pile of tests: it is layers
that answer different questions, and a change is tested at the lowest layer
that can decide its correctness.

## The layers

| Layer | Question it answers | Where it lives | How to run it |
| --- | --- | --- | --- |
| Unit | Does this decision, parser or rule behave as specified, without a server and without Git? | the pure packages of `internal/graft/...` (`branchgate`, `review/rules`, `changelog`, `merge3`, ...), `internal/gitaly/config` | `go test ./internal/graft/branchgate/...` |
| Component | Does this service of the server work with the real Git, the real database and the real storage? | `internal/gitaly/service/...`, `internal/graft/corestore/...` | `go test ./internal/gitaly/service/...` |
| Integration (end to end) | Does the server behave as a client sees it, with real Git clients, the SDK and the CLI? | `internal/graft/e2e/`, `sdk/`, `cmd/graft/` | `go test ./internal/graft/e2e/...` |
| Conformance | Does the same script behave the same on every backend and in every mode? | `internal/graft/conformance/` | `make test-conformance` |
| Compatibility | Does the same suite pass on another Git, another object format, another topology? | the Makefile targets `test-with-*` | `make test-with-reftable` |
| Fault injection | What happens when a process dies, a GC runs, a writer moves a branch under the lands? | `internal/graft/e2e/{chaos,storage_crash,storage_gc,storage_multinode}_test.go` | `go test -run 'TestChaos|TestStorage' ./internal/graft/e2e/` |
| Fuzzing | Does a parser of untrusted input crash, hang or accept garbage? | the parsers of the hook input, the changeset log, the resolver protocol (see [FUZZING.md](FUZZING.md)) | `go test -fuzz=FuzzParseUpdates ./internal/graft/changelog/` |
| Load | Does the server hold its latency and its invariants with many agents on one branch? | `internal/graft/e2e/loadscenario_test.go`, [BENCH.md](BENCH.md) | `make bench` |

The conformance harness is the contract layer: it runs one table of client
steps against `git http-backend` (the reference) and against the server in
every mode it has (standalone, with a storage core in shadow mode and in
authoritative mode, on every database it supports), and compares what every
backend observed. A change of the protocol that a client sees belongs in that
table, not only in a unit test of the parser.

## The rules of a test

- A test decides one thing and names it. The name says what is broken when it
  fails, not what function was called.
- The decision is pure: the helpers that classify outcomes are tested with
  fakes and need neither a server nor Git (see `loadscenario_test.go`).
- No sleeps and no wall-clock assumptions. Time is injected, seeds are fixed,
  and a failing run prints the seed that replays it (`GRAFT_CHAOS_SEED`).
- A test that needs a server starts a real one, with the real configuration
  file, and cleans up after itself. A test that mocks the server is a unit
  test, and says so.
- The tree a test works on is complete. A sparse checkout hides the files a
  change touches, so the integration tests materialize the whole tree
  (`graft clone` without `--sparse`, and the full merged trees the server
  resolves).
- A test that shells out to a build passes `-buildvcs=false`. The harness sets
  `GIT_DIR` to `/dev/null`, to catch the Git commands that run in the wrong
  repository, and the VCS stamping of a build fails on it.

## What a change has to bring

| Change | Tests it has to bring |
| --- | --- |
| A rule, a policy, a decision | a unit test of the decision, table-driven, with the allowed case and the refused cases |
| A service, an RPC | a component test of the service and an integration test through the SDK |
| A CLI command | a test of the command line: the exit status, the JSON output, the error message and the misuse (`cmd/graft/gate_test.go`, `cmd/graft/green_test.go`) |
| A hook, a reference update | an integration test that pushes, lands or deletes against a real server and reads the outcome |
| The wire format, the client table | a row of the conformance table |
| A crash path, a retry | a fault injection test that kills the process or the connection |
| A reload of a policy | a unit test of the store that holds it, and an end-to-end test that signals a real process and reads the change in what the server decides |

## What a local run needs

`make test` reads its environment the way CI does, and three of the
prerequisites fail the run rather than skip when they are missing:

- **A PostgreSQL 16.** The `praefect` and `datastore` tests connect through
  libpq's variables (`PGHOST`, `PGPORT`, `PGUSER`) and fail without them; the
  storage core runs its suites on SQLite and, when `GRAFT_TEST_POSTGRES_DSN`
  is set, again on PostgreSQL. CI starts a `postgres:16-alpine` service with
  trust authentication; a container with `POSTGRES_HOST_AUTH_METHOD=trust`
  and a published port is enough.
- **Git 2.45 or newer in `PATH`.** The conformance harness runs the machine's git as the reference client and compares it with the server's bundled git, and the authoritative storage modes serve reftable repositories, which older git cannot read (`unknown repository extension: refstorage`). The bundled versions are built under `_build/deps/git-*`; use one of them when the distribution's git is older, or the comparison measures a version difference instead of the server.
  A bundled git binary is not installed where git would find its subcommands (its exec path, `git --exec-path`, is a directory that does not exist), so it has to run with `GIT_EXEC_PATH` exported pointing at the directory that holds those subcommands — as the CI lanes do — or every subcommand dispatched through PATH fails under the test harness's own guard wrapper.
- **Go 1.26.** The Makefile exports `GOTOOLCHAIN=local`, so the `go` in `PATH`
  has to be the version `go.mod` names, not a toolchain it would download.
- **A temporary directory that behaves like the tests assume.**
  `TEST_TMP_DIR` (default `/tmp`) has to be on a filesystem that accepts a
  4095-byte symlink target (ext4 does; XFS stops at 1024) and is short enough
  for a Unix socket path (108 bytes): the checkout and runtime-directory tests
  run into both limits.

The whole suite is then `make test`. The reftable variants CI runs are
`make test-with-reftable TEST_PACKAGES="$(go list ./internal/git/... ./internal/gitaly/service/... ./internal/gitaly/storage/... | tr '\n' ' ')"`.

## Timing-budget tests

A few tests of the storage core measure a wall-clock budget against a
slow-but-bounded operation: they make the operation slow in the test, at the
point the behaviour is under test, and assert the caller still waits for its
own budget rather than giving up early.

- `internal/graft/corestore/syncer/syncer_budget_test.go` —
  `TestEnsureFreshWaitsForItsOwnRound` — a round that must not be given up on
  while the call's own round is within its `sync_timeout` budget.
- `internal/graft/corestore/voter/deadline_test.go` —
  `TestPreparedCommitsOnlyBeforeTheWriteDeadline` — a changeset whose pack is
  still within its write deadline is committed; past it, it is not.

The budgets are seconds. Under a heavily parallel full-suite run (the machine
saturated by the suite's own many packages at once) a slow machine can cross a
budget before the test observes it, and the test fails for a timing reason
rather than a logic reason. The expectations are not to be relaxed to fix
that: the budgets encode the behaviour under test.

The rule for a red run of one of these:

- re-run the package on its own, sequentially. If it passes there, the red
  was an environment observation under full-suite load — not a regression.
  The merge gate runs packages in parallel, so a green sequential run is the
  evidence that the behaviour is right, and the parallel-load failure is
  recorded as what it is: a budget under contention.
- if it is red in both modes, the failure is real: investigate it like any
  other red test. Do not lower the budget to make the suite green.

## What CI runs

The forge CI (`.woodpecker.yaml`) is the CI this repository runs on — the stale
GitHub workflows are historical and are not pushed to. The tier is computed by
`deploy/ci-tier.sh` (the branch module), and the lanes in `deploy/ci-lane.sh`
are self-gating: a push runs only the lane its tier selects, and every step
of the pipeline prints what the tier did. Four steps after the materialize
step:

| Tier | Selected by | Runs (the tests) | Gates the push |
| --- | --- | --- | --- |
| `fast` | feature branches | build, vet and the smoke tests — storage core, config, CLI, SDK, storage e2e (`TestStorage*`), graft-agents | yes |
| `deep` | `main`, `release/*`, `ci/*` | the whole suite except conformance, the conformance harness alone with its own timeout, the storage packages on the reftable reference backend, both graft-agents build modes | yes |
| `rc` | tags with `-rc` in the name | deep + the strict layers (fault injection, the git-master/prev matrix, the race detector) as **advisory** | deep blocks; the strict set never does |
| `strict` | tags without `-rc` | deep + the strict layers as a **required** gate | yes, strict required |

On the protected branches and the release tiers, the `quality-gate` step runs
the quality gate (see below). After a fully green pipeline, the `checkpoint`
step publishes the branch's verification checkpoint — formal releases and
release candidates only — and `deploy/ci-verdict.sh` refuses a release whose
commit the checkpoint does not cover. `.github/workflows/*.yml` are historical
(left in place deliberately — they are not pushed anywhere): the same ideas
now live in the forge pipeline above.

The same commands run locally — the lanes are Makefile targets:

```shell
make ci-fast     # the quick lane (the dev loop)
make ci-deep     # the full suite (needs PostgreSQL + DSN env)
make ci-strict   # the strict layers on top of deep
```

A single package, or a single test:

```shell
TEST_PACKAGES=./internal/graft/branchgate TEST_OPTIONS="-count=1 -run=TestDecide" make test
```

## What CI does not run yet

The targets below exist, but are not part of the CI gate today. Locally, the
bundled-Git matrix `test-with-git-master` and `test-with-git-prev` passes the
whole suite, as does `test-conformance` on its own. Two of the variants do
not pass yet, and for suite reasons rather than environment ones:

- `test-with-sha256`: the server-side repositories are SHA-256, but much of
  the suite still creates the client-side ones with a plain `git init`, so the
  first push fails on the format mismatch (`unsupported object format 'sha1'`).
- `test-with-praefect`: the proxy topology fails in its setup, before the
  tested behaviour is reached (node authentication, repository creation).

They are the next things to wire once they pass:

1. `make test-with-sha256` and `make test-with-praefect` (the compatibility
   variants that are red today).
2. The Windows client build (the runner is a linux docker backend; the
   Windows build from the historical GitHub workflow is out of scope).
3. Load scenarios and benchmarks (`make bench` needs the full
   gitlab.com/gitlab-org/gitlab.git mirror — a smoke run, not a gate).
4. The old-style `TEST_WITH_COVERAGE=1` / `make gate` whole-tree gate: it is
   red on today's tree (complexity/file-length budgets exceeded in existing
   files, plus coverage-tool side effects) and is deliberately not wired into
   the CI; wiring it waits for those defects to be fixed.

The quality gates that are green on today's tree are wired into the `deep`
tier's `quality-gate` step (`deploy/ci-gate.sh`):

- `make gate-coverage` — the statement, block and branch coverage of the
  graft-owned scope (internal/graft, cmd/graft, cmd/graft-bench, cmd/graft-cache,
  cmd/graft-verify, sdk, internal/gitaly/server/auth), via the custom report
  tool. It blocks on a test failure; the numbers print.
- `make gate-mutation` — the mutation score of the security-critical packages
  (agentkey, agentrefs, identity, lifecycle), required ≥ 95%, via
  tools/coverage/gomut-gate.sh. Green today.
- `make gate-complexity` — cyclomatic complexity over the tree, budget 15 —
  **red today**: dozens of functions exceed the budget in the main module and
  in tools/graft-agents (an honest, documented defect). The gate prints the
  violations as an advisory line and never fails the step; fixing it means
  extracting functions, not raising the budget.
- The line/branch-coverage gates of the `ole-utils-ci` tool (the Go group:
  `coverage`/`branch-coverage` with thresholds) and the file-length gate
  remain unwired: the same wiring decision as the release gate — wait for
  the findings to be fixed.
