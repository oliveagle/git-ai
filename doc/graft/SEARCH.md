# Code search

Graft adds a server-side code search so that agents can find code without
cloning a repository. `SearchService.SearchCode` runs `git grep` on the server
at one commit and streams the matching lines back. The SDK exposes it as
`Repo.SearchCode`, and the CLI as `graft search`.

Code: `internal/gitaly/service/search` (server), `sdk/search.go` (SDK),
`cmd/graft/search.go` (CLI). Protocol: `proto/search.proto`.

## RPC: SearchService.SearchCode

`SearchCode` is an accessor with a server-streaming response.

| Request field | Meaning |
| --- | --- |
| `repository` | Repository to search. |
| `revision` | The commit to search at: a branch, a tag or a commit ID. It is resolved with `^{commit}`, so a tag is peeled. A range (`a..b`) is refused. |
| `query` | The text to search for. It must not be empty, must be at most 1 KiB, and must not contain a NUL byte or a line break. Matching is per line. |
| `regex` | Read `query` as a POSIX extended regular expression (`git grep --extended-regexp`). Otherwise it is a fixed string (`--fixed-strings`). |
| `case_sensitive` | Match case. **The default is case-insensitive** (`--ignore-case`). |
| `paths` | Limit the search to these paths. Each one is passed to git as a pathspec after `--`: a file or a directory prefix, and git glob characters work. A path must be relative and clean (no `..`, no `//`, no trailing `/`), and must not start with `:` (git pathspec magic). Empty means the whole tree. |
| `max_results` | The largest number of matching lines to return. 0 means the server maximum. A larger value is capped at the server maximum. |
| `context_lines` | Lines of context before and after each match, capped at the server maximum. |

Each `SearchCodeResponse` carries a batch of `Match` messages: `path`,
`line_number` (1-based), `line` (the matching line without its newline),
`preceding_lines` and `following_lines`. `commit_id`, the resolved commit, is
set on the first message only. `served_from_cache` is set on the first
message when the results were replayed from the server's in-memory cache
rather than recomputed. `truncated` is set on the last message when the
results were cut short.

Behavior:

- The server runs `git grep --null --line-number --full-name --no-color -I
  [--fixed-strings|--extended-regexp] [--ignore-case] -e <query> <commit> --
  <paths...>` through the normal git command factory, with no shell.
- Matches come in the order git lists them: by path in tree order, then by line.
- A batch holds at most 100 matches and about 1 MiB of encoded matches, so no
  message comes close to the 4 MiB gRPC receive limit. A single match that is
  larger than 1 MiB on its own (only a very long path can cause that) is sent
  in a message by itself.
- Lines longer than 4 KiB, match lines and context lines alike, are cut to
  4 KiB. When the line is valid UTF-8 the cut falls on a character boundary.
  The server drops the rest of an overlong git grep output line as it reads
  it, so a huge line (a minified file) is never held in memory whole.
- Binary files are skipped (`-I`).
- `git grep` exit status 1 (no match) is not an error: the stream holds one
  message with the commit ID and no matches.
- When `max_results` is reached and more matches exist, the server stops git
  grep and sets `truncated`. When the time budget runs out, the matches found
  so far are returned with `truncated` set; this is not an error.
- Context lines are not read from git grep. With `--null`, git separates match
  lines and context lines the same way, so they cannot be told apart. The
  server reads the blob of each file that has a match instead (one file at a
  time and one pass per match for a very large blob) and takes the lines
  around the match from it.

Errors:

| Code | When |
| --- | --- |
| `InvalidArgument` | Invalid repository, empty or oversized query, NUL or line break in the query, invalid revision or a range, an invalid path, or an invalid regular expression (git grep exit status 128 with `regex` set). |
| `NotFound` | The revision does not name a commit. |
| `Canceled` | The client canceled the call. |
| `Internal` | git grep failed for another reason (stderr is attached as metadata), or its output could not be parsed. |

Agents: every SearchService RPC is in the agent allowlist
(`internal/gitaly/server/auth/agent_methods.go`); it only reads a commit.

## Configuration: `[graft.search]`

```toml
[graft.search]
max_results = 1000        # cap of matches per call (default 1000)
max_context_lines = 5     # cap of context lines per side (default 5)
timeout = "10s"           # time budget of one call, a Go duration (default 10s)
```

Zero or an empty value means the default; so does a negative `max_results` or
`max_context_lines`. A `timeout` that does not parse or is not positive is
rejected when the configuration is loaded.

## SDK

```go
type SearchOptions struct {
    Revision, Query      string
    Regex, CaseSensitive bool
    Paths                []string
    MaxResults, ContextLines int
}

type SearchMatch struct {
    Path   string
    Line   int
    Text   string
    Before, After []string
}

func (r *Repo) SearchCode(ctx context.Context, opts SearchOptions) (matches []SearchMatch, commitID string, truncated bool, err error)

func (r *Repo) SearchCodeDetailed(ctx context.Context, opts SearchOptions) (matches []SearchMatch, commitID string, truncated bool, servedFromCache bool, err error)
```

`SearchCode` collects the whole stream; `SearchCodeDetailed` returns the same result with one extra fact: `servedFromCache`, true when the server replayed the result from its in-memory cache rather than recomputing it. `SearchCode` delegates to `SearchCodeDetailed` and drops that flag. `SearchCodeDetailed` builds on `StreamSearchCode`, the shared streaming loop.

```go
func (r *Repo) StreamSearchCode(ctx context.Context, opts SearchOptions, onMatch func(m SearchMatch) (stop bool, err error)) (commitID string, truncated, servedFromCache bool, err error)
```

`StreamSearchCode` calls `onMatch` once per match as the server sends it:
callers that process or print matches as they arrive (or stop early) avoid
touching the whole stream in memory. `onMatch` returns `stop == true` to end
the stream early — the remaining matches are not seen, `truncated` is false
and `commitID` and `servedFromCache` are reported as they arrived — and
an error aborts the stream, which is returned. Match processing must not call
the SDK on the same connection from inside the callback.

`Revision` and `Query` are required;
the SDK checks the query length and the ranges of `MaxResults` and
`ContextLines` before it calls the server. As in the RPC, `CaseSensitive` is
false by default, so matching is case-insensitive unless it is set. `Path` and
the lines hold the exact bytes of the repository, which need not be valid
UTF-8.

## CLI: `graft search`

```text
graft search QUERY [--regex] [-i | --ignore-case] [--path P]... [--repos REPO...] [--context N] [-n MAX] [--rev REV] [--json]
```

`graft search` runs inside a workspace and searches the workspace's repository
on its server, at the workspace branch or at `--rev`.

- **The CLI is case-sensitive by default**, like grep. `-i` or `--ignore-case`
  turns case-insensitive matching on. (The RPC and the SDK default to
  case-insensitive; the CLI sets `case_sensitive` itself.)
- `--path` is repeatable. Each path is checked like a workspace path before the
  call.
- `--context N` prints N lines of context. `-C` is not available for this: it
  is the workspace directory flag of every graft command.
- `-n MAX` caps the matches (default: the server limit).
- Output is grep-like: `path:line:text` for a match, `path-line-text` for a
  context line, and `--` between groups that are not adjacent. Context lines
  already printed are not repeated, and a match is never printed as context.
  Paths and lines are printed through the same escaping as other graft output,
  so control characters in a file cannot forge output lines.
- `--json` prints one JSON object per match: `path`, `line`, `text`, `before`,
  `after`. When the path or a line is not valid UTF-8, the readable field has
  U+FFFD in place of the invalid bytes, and `path_b64`, `text_b64`,
  `before_b64` or `after_b64` carries the exact bytes in base64 (for `before`
  and `after`, every line of the list is included so the indexes match). Those
  fields are absent when the readable form is exact.
- When the results were truncated, a note goes to standard error.
- A search without matches prints nothing and exits 0, unlike grep.

### Searching more than one repository

With `--repos REPO...` the search runs on the named repositories instead of the
workspace's repository. The repositories come from the flag, never from the
workspace; a workspace used this way only supplies the server and the default
revision. The flag is repeatable and comma-separated, so `--repos a,b` and
`--repos a --repos b` name the same set, and duplicates are dropped.

- Every repository is searched at the same revision — the workspace branch by
  default, or `--rev` — and the same `--path`, limit, context and case flags
  apply to all of them.
- Outside a workspace, there is no branch to default the revision from, so
  `--rev` is required, and `-address` (or `GRAFT_ADDRESS`) is required to name
  the server. The same credential flags (`--token`, `--agent-key`) apply.
- The results are printed per repository, in the order the repositories were
  given: text lines carry the repository in front of the path
  (`REPO/path:line:text`) and every `--json` object carries a `repo` field.
  Results are not merged across repositories and there is no index shared by
  them — one git-grep call per repository, at one server, not a single merged
  search.
- A repository that cannot be searched is reported on the standard error and
  left out; the search of the other repositories is not stopped. The call
  fails — the matches of the repositories that answered are still printed —
  when any repository failed. The truncation note reports the repository that
  was truncated, individually.

## Over the cache tier

The cache tier serves `GetObjects` and the health service; `SearchCode` is
not one of the RPCs the tier serves. A search over the tier is forwarded to
the upstream unchanged — the same git-grep, on the same upstream server, at
the same cost, plus a proxy hop. The server's result cache (see "Result cache"
below) applies to a search made over the tier exactly as to a direct one.
Note that the tier also cannot serve a search signed by an agent without its
own `--token`: such a request is forwarded upstream uncached.

## Result cache

A complete search result is cached in memory: the server holds complete
results keyed on the commit, the query, the flags, the paths, the limit and
the context lines, and replays them on a later identical request. git grep
is deterministic for a commit and an option set, so a complete result is
never stale; a miss simply recomputes it. Results cut short by the time
budget are never cached, or a partial result would poison the next
identical call.

- The cache is bounded by 32 MiB of encoded results and 256 entries. It is
  in-memory only — per server process and empty after a restart.
- The cache key is content-based, not repository-based: the same commit
  reached through two repositories shares its result.
- A cached result replays the exact same stream: same batches, the commit ID
  and the served_from_cache flag on the first message, the truncated flag on the
  last one.
- A cached entry replays only its own exact options: changing the limit, the
  context lines, the paths or the flags is a new lookup, never a replay of a
  shorter result.

## Limitations

- There is no index. Every search that is not served by the result cache
  runs git grep over the tree of the commit, so the cost grows with the size
  of the repository; the time budget (`timeout`) bounds it, and a search
  that runs out of time returns partial results with `truncated` set. The
  result cache covers complete results; it keeps a search fast when the same
  commit is searched repeatedly, with the same options.
- For context lines, the server reads each matched blob whole (at most 8 MiB)
  into memory, so a file with many matches costs one read of its blob. A blob
  larger than 8 MiB is streamed one pass per match, keeping only the window
  of the lines around the match: a very large text file with a match costs the
  lines in that window in memory instead of its size, at the cost of one
  pass over the blob per match. Only the blobs of files that matched are read;
  the tree itself is never listed. Memory per call has no bound other than the
  matched files (whole blobs capped at 8 MiB each, plus one window per match
  in a larger blob) and the time budget.
- A line longer than 4 KiB is cut, so the part of the line that matched may not
  be in the returned text.
- Submodules are not searched, and Git LFS pointer files are searched as the
  small text files they are, not as the content they point to.
- The query is one line: git grep would treat a multi-line `-e` pattern as
  several alternative patterns, so a line break is refused instead.
- Only the selected commit is searched; there is no search across history or
  across branches.
- Searching more than one repository is a CLI-side fan-out of one call per
  repository: it adds one git-grep call per repository to the cost, with no
  shared index and no merged results.

## Measurement

The fair comparison — local ripgrep on a plain clone against the same search
direct to Gitaly and through the cache tier — is recorded in
[BENCH.md](BENCH.md#search-comparison--2026-11-30-host) (the host record)
and [BENCH.md](BENCH.md#search-comparison--2026-11-30-containerized) (the
containerized record, 2026-11-30). On the small fixture, the local arm is
~1.5-2x faster than the remote arms; the tier's proxy hop is within run-to-run
noise. The records do not isolate the result cache by duration: a per-pass measurement is dominated by the
client-side stream, not by the server-side git grep. They do carry the server's cache signal —
each pass reports `served_from_cache`, and the table prints a cache row —
so a warm pass reads as a replay, not as a recompute. The containerized record
runs in a throwaway container with no network and a read-only repository.

The search workload itself (one query, one commit, N passes, the same options)
is measured by `graft-bench search`, and the comparison is driven by
`examples/graft/search-compare.sh` (host) and
`examples/graft/search-compare-container.sh` (container). The size axis
of the same comparison is driven by `examples/graft/search-ladder.sh` and
`examples/graft/search-ladder-container.sh`, which run the ladder (5k, 1w,
5w, 10w, 50w and 100w lines by default) and print one summary line per size —
`--sizes N,N,...` chooses the ladder.

The bench also reports the server's result cache: each pass's JSON carries
`served_from_cache` (and, in '--repos' mode, one per repository), and the
table carries a `cache` row. It also reports the first-match latency: each
pass's JSON carries `first_match_duration` (how long the first match took to
arrive, from the start of the pass) and the table carries a `first match` row —
so the interactive latency of a query is visible next to the total pass time.
Both make the result cache and the stream visible in the measurement — the
steady-state warm passes report the replay, not the absence of a replay.

`graft-bench search --repos` measures the cross-repository fan-out: one pass
per N repositories, one concurrent `SearchCode` stream per repository, the
wall time of the fan-out, the summed match count and the per-repository
detail. Each pass carries one match count, one first-match latency
and one cache signal per repository, so the slowest repository of the
fan-out is visible rather than flattened into the wall time. Results are
not merged — no matches are combined across repositories — and nothing
else is combined either, which is the honest shape of the fan-out. The measurement is recorded in the cross-repo section of
[BENCH.md](BENCH.md#cross-repo-search-comparison--2026-11-30-host-and-containerized).
