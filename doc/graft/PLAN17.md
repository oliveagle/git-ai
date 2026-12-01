# PLAN17: scratches (design, 2026-11-29)

## 1. The problem

Most of a developer's work is not a project. An agent writes a small tool — a
few scripts — or an HTML report, saves it, and is done. It does not need a
review process, a mirror, CI/CD, or any of the attributes of a formal
repository. GitLab calls these snippets, Gist calls them gists; git-ai has no
equivalent. The user must create a full repository with a real name, and the
archive lifecycle (PLAN13) is the only way to retire it.

The requirement is a **scratch**:

- its name is a bare UUID — never a .git-suffixed path — so it never collides,
  needs no naming decision, and is never mistaken for a repository,
- its lifecycle is short: it expires after a TTL and is swept away, so a
  scratch does not accumulate,
- agents may create one and collaborate on it — an agent lands changes on
  it — and export it when it is done,
- an operator may promote it to a formal repository, at which point it takes
  the mirror policy and the other attributes of a real repository.

A scratch is not "less secure": it is a temporary workspace, not a repository.
The storage core tracks it as a repository row, writable only through the
reference policy, readable by the same rules — but the user-facing word is
scratch, never repo. What is relaxed is the **naming** (a bare UUID is generated,
so no operator decision), the **lifecycle** (a TTL instead of an archive
decision), and the **mirror requirement** (a temporary workspace must not
hold a push hostage because it has no mirror yet — it will be swept away).

## 2. The shape

A scratch is a row in the storage core's database with `kind = 'scratch'`, an
`expires_at` and an `owner`. The row is the source of truth, so every node of
the cluster agrees on which scratches there are and when they expire. The
row is technical storage — a scratch is not a formal repository, and nothing
in the user-facing surface may call it one.

- **`kind`** is `'formal'` (the default, every existing repository) or
  `'scratch'`. The scratch lifecycle acts only on `'scratch'`.
- **`expires_at`** is when the scratch is swept, on the database clock,
  RFC 3339 in UTC like every other time in the schema. Zero for a formal
  repository.
- **`owner`** is the identity that created the scratch, for the listing and
  for the audit trail.

A scratch is created with one call:

- **`ScratchService.CreateScratch`** creates the scratch (a bare UUID relative
  path, the default branch set, reftable backend as the gate requires) and
  registers it in the storage core with `kind = 'scratch'`, `expires_at` and
  `owner`, in the same transaction as the first changeset that records its
  HEAD. The client then makes the initial commit as it does for
  `graft repo create --initial-commit`. The call is on the **agent
  allowlist**: an agent may create a scratch, and only a scratch —
  `RepositoryService.CreateRepository` stays never-allowed.

  A scratch is never created as a formal repository and then converted: an
  agent cannot mark an existing formal repository as a scratch (which would
  drop its mirror requirement). `kind` is written at creation and only
  `PromoteScratch` changes it, from `scratch` to `formal`.

- **`ScratchService.ListScratches`** lists the scratches: their relative
  path, owner, created time and expiry, plus how long until they expire.

- **`ScratchService.ExportScratch`** streams a tar archive of a revision of
  the scratch, exactly the bytes `git archive --format=tar <rev>` writes. It
  is the "package it up" step: the client writes the stream to a file, or
  feeds it to a further step (an artifact store, a site).

- **`ScratchService.PublishScratch`** uploads that archive to the storage
  core's object store (the RustFS bucket) under a key that names the scratch
  and the commit, and returns the key and a URL. This is the "publish to the
  artifact store" step: the object store is the artifact store of the
  deployment, and a site (the observer) can serve the key over HTTP.

- **`ScratchService.PromoteScratch`** takes a scratch out of the scratch
  lifecycle: `kind` becomes `formal`, `expires_at` clears, and the mirror
  policy applies to it from then on. The relative path (the UUID) stays:
  promoting is a change of lifecycle, not a rename. Renaming is a future step
  (fork/import under a proper name), documented in doc/graft/LIMITATIONS.md.
  The promote is also CI wiring: `graft scratch promote` lands a
  `.woodpecker.yaml` on the branch HEAD points to — repo-carried config, the
  file checked in by the repository (the server does not template anything) —
  with the server address and the relative path substituted into it. The
  landed file is a placeholder: the build step exits 1 on purpose until the
  operator inserts the real build steps, so the pipeline is red at birth and
  no checkpoint is published for a tree that was never tested. The checkpoint
  step enters the materialized workspace and sets the checkpoint there (never
  with --repo), so the whole-tree check of `graft green set` runs. The wiring
  commit goes through the same gates as any other push, so it can be refused
  by a required mirror policy or a branch policy; the CLI reports both the
  promotion and the wiring failure when it is. A server-side unified config,
  managed by the server instead of the repository, is a possible future
  feature isolated to an ops surface; today the repo carries the file.

The **sweep** is a job of the job layer (doc/graft/JOBS.md): a schedule finds
the scratches whose `expires_at` passed and archives them through the
existing lifecycle (PLAN13), so a super admin can purge them after the
archive retention. The sweep never deletes directly: a swept scratch is
archived and then purged by the archive lifecycle, which keeps the archive
retention and the tombstone rules.

## 3. The mirror exemption

The mirror policy (PLAN16) refuses a push to a repository without a mirror.
A scratch has no mirror by design — it is temporary and would be swept before
its mirror caught up. The mirror gate therefore skips a scratch: the
decision is "allowed" without consulting the targets, with the reason
`scratch`. A promoted repository takes the policy from its first push on.

The gate reads the kind from the storage core's database, the same source the
rest of the mirror decision reads, so a node cannot disagree with another.

## 4. Agent security

`ScratchService.CreateScratch` is on the agent allowlist, deliberately: it is
the one creation an agent may perform. It is safe because

- the name is a bare UUID generated by the server, so an agent cannot choose a
  path that collides with or shadows another repository,
- the scratch is born `kind = 'scratch'` with a TTL: an agent cannot turn an
  existing repository into a scratch, and a scratch expires,
- no mirror target is involved and the mirror exemption applies only to
  scratches,
- the initial commit is made by the client through the ordinary operations
  policy, so the same branch rules decide it.

`ListScratches` and `ExportScratch` are accessors and are allowed. They read
only what an agent may read of the scratch anyway.

`PublishScratch` and `PromoteScratch` are **not** on the agent allowlist.
Publishing writes a tar into the shared artifact namespace of the object
store, and promoting changes the lifecycle of a scratch; both are operator
actions. An agent exports the archive with `ExportScratch` and hands it to an
operator or a pipeline.

The never-allowed list is unchanged: `RepositoryService.CreateRepository`,
`StorageCoreService` and `MirrorService` remain reserved for operators.

## 4.5. The scratch handle

The scratch surface of the SDK is a scratch handle, never a repository
handle: `CreateScratch` returns a `*Scratch`, `Client.Scratch(path)` builds
one for a known path, and the scratch operations are methods on that handle
— `ExportScratch`, `PublishScratch` and `PromoteScratch`. The only
repository-typed handle inside a scratch is the landing handle (the `Git`
field), which exists so an agent lands changes on it; landing itself is the
ordinary operations policy applied to a `kind = 'scratch'` row. The CLI,
the observer and the docs say scratch, never repo.

## 5. The CLI

```
graft scratch create [--ttl 24h] [--default-branch main] [--json]
graft scratch list [--json]
graft scratch export SCRATCH [--rev main] -o out.tar
graft scratch publish SCRATCH [--rev main] [--json]
graft scratch promote SCRATCH [--json]
```

`create` prints the UUID relative path (and the storage), `--json` the full
result. `list` shows owner, created and expiry per scratch. `export` writes
the tar to `-o` (or stdout). `publish` uploads and prints the bucket key and
URL. `promote` reports the scratch now formal and lands the pipeline file
(.woodpecker.yaml) on the branch HEAD points to — the repository carries its own
CI wiring, checked in and owned by it.

The CLI signs with the shared token by default; `create`, `list` and
`export` also work with an agent key (they are on the allowlist), `publish`
and `promote` need the shared token.

## 6. Tests

- storage core: `sqlstore` unit tests for the migration, `RegisterScratch`
  (kind and expiry written together with the first changeset), `ListScratches`,
  `PromoteScratch` (kind flips, expiry clears, only a scratch), the sweep's
  query (only expired, only scratch).
- the mirror gate: a table row that a scratch is allowed without targets, and
  a promoted one is decided by the policy.
- the service: an in-process test that `CreateScratch` creates a scratch an
  agent can then land a change on, `ExportScratch` returns a tar that extracts
  to the committed files, `ListScratches` sees it, `PromoteScratch` flips it.
- the CLI: `graft scratch` command tests following the `repo_create_flags`
  pattern (usage errors, JSON shape).
- the demo script: `examples/graft/scratch-report.sh` runs the whole lifecycle
  end to end against a real server — two agents (an SSH key each), an HTML report
  as the content, the export, the publish, the observer serving the artifact over
  HTTP (byte identical to the export) and the promote — which wires CI by
  landing the pipeline file and re-archiving the promoted repository (the
  archive carries it) — and fails nonzero when any step is wrong. It is the
  evidence for the flow, not a unit test.

## 7. Files

- `proto/scratch.proto` — the service.
- `internal/graft/corestore/{types,metastore}.go` — `Repository.Kind`,
  `Repository.ExpiresAt`, `Repository.ScratchOwner`, the MetaStore methods.
- `internal/graft/corestore/sqlstore/{migrations,scratch}.go` — the migration
  and the store methods.
- `internal/graft/mirrorgate/gate.go` — the exemption.
- `internal/gitaly/service/scratch/server.go` — the service.
- `internal/gitaly/service/setup/register.go` — registration.
- `internal/gitaly/server/auth/agent_methods.go` — the allowlist.
- `cmd/graft/scratch.go` — the CLI, and `cmd/graft/promote_pipeline.go` — the CI wiring landed by the promote.
- `sdk/scratch.go` — the SDK methods.
- `internal/graft/jobs/scratch.go` — the sweep job.
- `examples/graft/scratch-report.sh` — the end-to-end demo script.
- `doc/graft/{ARCHITECTURE,AGENT-SECURITY,QUICKSTART,LIMITATIONS,STORAGE}.md`.
