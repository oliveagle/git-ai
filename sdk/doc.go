// Package sdk is the public Go client for Graft, the server-centric
// distribution of Gitaly.
//
// The SDK is built for always-online clients: agents, CI jobs and sparse
// working copies that read exactly the files and objects they need and land
// changes through the server instead of pushing branches and merging on the
// client. Every operation maps onto one RPC:
//
//   - ReadFile, ListTree, ResolveRevision read the tree (CommitService and
//     ObjectService). ListTreeAt lists the root tree of a tree object ID —
//     the one listing a cache tier serves from memory.
//   - GetObjects fetches raw objects by ID, resuming interrupted transfers.
//   - CommitFiles builds a commit on the server from a list of actions.
//   - Land lands a commit on a branch, rebasing or merging onto the current
//     tip and retrying concurrent updates on the server. It retries the
//     calls the server answers with Unavailable (see UnavailableRetry).
//   - Blame and PathHistory answer history questions from derived data.
//   - Changesets and WatchChangesets read the repository's changeset log.
//   - Create creates an empty repository. Head, HasReferences,
//     ReferenceExists and ZeroOID are the exact reads that make a
//     repository's first commit safe to retry, and CreateBranch creates a
//     branch that must not exist yet. Create needs the shared token; agents
//     may call Head, HasReferences, ReferenceExists, ZeroOID and CreateBranch
//     (the server allows the two extra reads to agents).
//   - CreateScratch creates a scratch: a UUID name, a short life
//     (doc/graft/PLAN17.md). It is the one creation an agent may
//     perform. ListScratches lists them. The scratch handle — the one
//     returned by CreateScratch or built by Scratch — carries the scratch
//     operations: ExportScratch streams the tar archive of a revision,
//     and PublishScratch (the artifact step) and PromoteScratch (the move
//     to a formal repository) are operator actions. A scratch is never a
//     repository, so a scratch is never handled through a repository
//     handle.
//
// Errors are standard gRPC errors. Structured details of landing and commit
// failures are available through LandError, CommitFilesError and the Is*
// helpers.
//
// Non-test code in this package must not import internal packages.
package sdk
