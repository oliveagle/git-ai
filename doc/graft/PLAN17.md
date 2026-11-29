# PLAN17: scratch repositories (design, 2026-11-29)

## 1. The problem

Most of a developer's work is not a project. An agent writes a small tool — a
few scripts — or an HTML report, saves it, and is done. It does not need a
review process, a mirror, CI/CD, or any of the attributes of a formal
repository. GitLab calls these snippets, Gist calls them gists; git-ai has no
equivalent. The user must create a full repository with a real name, and the
archive lifecycle (PLAN13) is the only way to retire it.

The requirement is a **scratch repository**:

- its name is a UUID, so it never collides and needs no naming decision,
- its lifecycle is short: it expires after a TTL and is swept away, so a
  scratch repository does not accumulate,
- agents may create one and collaborate on it (landing changes like any
  repository), and export it when it is done,
- an operator may promote it to a formal repository, at which point it takes
  the mirror policy and the other attributes of a real repository.

The repository is not "less secure" because it is a scratch: it is a normal
repository in the storage core, writable only through the reference policy,
readable by the same rules. What is relaxed is the **naming** (a UUID is
generated, so no operator decision), the **lifecycle** (a TTL instead of an
archive decision), and the **mirror requirement** (a temporary repository must
not hold a push hostage because it has no mirror yet — it will be swept away).

## 2. The shape

A scratch repository is a row in the storage core's database with
`kind = 'scratch'`, an `expires_at` and an `owner`. The row is the source of
truth, so every node of the cluster agrees on which repositories are scratch
and when they expire.

- **`kind`** is `'formal'` (the default, every existing repository) or
  `'scratch'`. The scratch lifecycle acts only on `'scratch'`.
- **`expires_at`** is when the repository is swept, on the database clock,
  RFC 3339 in UTC like every other time in the schema. Zero for a formal
  repository.
- **`owner`** is the identity that created the scratch repository, for the
  listing and for the audit trail.

A scratch repository is created with one call:

- **`ScratchService.CreateScratch`** creates the repository (a UUID relative
  path, the default branch set, reftable backend as the gate requires) and
  registers it in the storage core with `kind = 'scratch'`, `expires_at` and
  `owner`, in the same transaction as the first changeset that records its
  HEAD. The client then makes the initial commit as it does for
  `graft repo create --initial-commit`. The call is on the **agent
  allowlist**: an agent may create a scratch repository, and only a scratch
  repository — `RepositoryService.CreateRepository` stays never-allowed.

  The repository is never created as a formal repository and then converted:
  an agent cannot mark an existing formal repository as scratch (which would
  drop its mirror requirement). `kind` is written at creation and only
  `PromoteScratch` changes it, from `scratch` to `formal`.

- **`ScratchService.ListScratches`** lists the scratch repositories: their
  relative path, owner, created time and expiry, plus how long until they
  expire.

- **`ScratchService.ExportScratch`** streams a tar archive of a revision of
  the repository, exactly the bytes `git archive --format=tar <rev>` writes.
  It is the "package it up" step: the client writes the stream to a file, or
  feeds it to a further step (an artifact repository, a site).

- **`ScratchService.PublishScratch`** uploads that archive to the storage
  core's object store (the RustFS bucket) under a key that names the
  repository and the commit, and returns the key and a URL. This is the
  "publish to the artifact repository" step: the object store is the artifact
  store of the deployment, and a site (the observer) can serve the key over
  HTTP.

- **`ScratchService.PromoteScratch`** takes a scratch repository out of the
  scratch lifecycle: `kind` becomes `formal`, `expires_at` clears, and the
  mirror policy applies to it from then on. The relative path (the UUID)
  stays: promoting is a change of lifecycle, not a rename. Renaming is a
  future step (fork/import under a proper name), documented in
  doc/graft/LIMITATIONS.md.

The **sweep** is a job of the job layer (doc/graft/JOBS.md): a schedule finds
the scratch repositories whose `expires_at` passed and archives them through
the existing lifecycle (PLAN13), so a super admin can purge them after the
archive retention. The sweep never deletes directly: a swept scratch
repository is archived and then purged by the archive lifecycle, which keeps
the archive retention and the tombstone rules.

## 3. The mirror exemption

The mirror policy (PLAN16) refuses a push to a repository without a mirror.
A scratch repository has no mirror by design — it is temporary and would be
swept before its mirror caught up. The mirror gate therefore skips a
repository whose `kind` is `'scratch'`: the decision is "allowed" without
consulting the targets, with the reason `scratch_repository`. A promoted
repository takes the policy from its first push on.

The gate reads the kind from the storage core's database, the same source the
rest of the mirror decision reads, so a node cannot disagree with another.

## 4. Agent security

`ScratchService.CreateScratch` is on the agent allowlist, deliberately: it is
the one repository creation an agent may perform. It is safe because

- the name is a UUID generated by the server, so an agent cannot choose a
  path that collides with or shadows another repository,
- the repository is born `kind = 'scratch'` with a TTL: an agent cannot turn
  an existing repository into a scratch one, and a scratch repository expires,
- no mirror target is involved and the mirror exemption applies only to
  scratch repositories,
- the initial commit is made by the client through the ordinary operations
  policy, so the same branch rules decide it.

`ListScratches` and `ExportScratch` are accessors and are allowed. They read
only what an agent may read of the repository anyway.

`PublishScratch` and `PromoteScratch` are **not** on the agent allowlist.
Publishing writes a tar into the shared artifact namespace of the object
store, and promoting changes the lifecycle of a repository; both are operator
actions. An agent exports the archive with `ExportScratch` and hands it to an
operator or a pipeline.

The never-allowed list is unchanged: `RepositoryService.CreateRepository`,
`StorageCoreService` and `MirrorService` remain reserved for operators.

## 5. The CLI

```
graft scratch create [--ttl 24h] [--default-branch main] [--json]
graft scratch list [--json]
graft scratch export REPO [--rev main] -o out.tar
graft scratch publish REPO [--rev main] [--json]
graft scratch promote REPO [--json]
```

`create` prints the UUID relative path (and the storage), `--json` the full
result. `list` shows owner, created and expiry per scratch repository.
`export` writes the tar to `-o` (or stdout). `publish` uploads and prints the
bucket key and URL. `promote` reports the repository now formal.

The CLI signs with the shared token by default; `create`, `list` and
`export` also work with an agent key (they are on the allowlist), `publish`
and `promote` need the shared token.

## 6. Tests

- storage core: `sqlstore` unit tests for the migration, `RegisterScratch`
  (kind and expiry written together with the first changeset), `ListScratches`,
  `PromoteScratch` (kind flips, expiry clears, only a scratch repository), the
  sweep's query (only expired, only scratch).
- the mirror gate: a table row that a scratch repository is allowed without
  targets, and a promoted one is decided by the policy.
- the service: an in-process test that `CreateScratch` creates a repository an
  agent can then land a change on, `ExportScratch` returns a tar that extracts
  to the committed files, `ListScratches` sees it, `PromoteScratch` flips it.
- the CLI: `graft scratch` command tests following the `repo_create_flags`
  pattern (usage errors, JSON shape).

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
- `cmd/graft/scratch.go` — the CLI.
- `sdk/scratch.go` — the SDK methods.
- `internal/graft/jobs/scratch.go` — the sweep job.
- `doc/graft/{ARCHITECTURE,AGENT-SECURITY,QUICKSTART,LIMITATIONS,STORAGE}.md`.
