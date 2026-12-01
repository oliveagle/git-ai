package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/feder-cr/git-ai/internal/graft/workspace"
	"github.com/feder-cr/git-ai/sdk"
)

// searchFlags holds the flags of the search command that options does not
// carry. newSearchCommand shares one value between its bind and run functions.
type searchFlags struct {
	regex        bool
	ignoreCase   bool
	paths        pathList
	repos        reposList
	contextLines int
}

// pathList is a repeatable string flag.
type pathList []string

func (p *pathList) String() string {
	if p == nil {
		return ""
	}
	return strings.Join(*p, ",")
}

func (p *pathList) Set(v string) error {
	*p = append(*p, v)
	return nil
}

// reposList is a repeatable, comma-separated flag. Each value is split on
// commas, so --repos a,b and --repos a --repos b name the same set.
type reposList []string

func (r *reposList) String() string {
	if r == nil {
		return ""
	}
	return strings.Join(*r, ",")
}

func (r *reposList) Set(v string) error {
	*r = append(*r, v)
	return nil
}

// newSearchCommand returns the search command. Its flags live in one searchFlags
// value per command line, so the bind and run functions see the same flags.
func newSearchCommand() command {
	var f searchFlags
	return command{
		bind: func(fs *flag.FlagSet, o *options) { bindSearch(fs, o, &f) },
		run: func(ctx context.Context, out io.Writer, o *options, args []string) error {
			return cmdSearch(ctx, out, o, &f, args)
		},
	}
}

// bindSearch sets the flags of search. -C is the workspace directory of every
// command, so the context lines have the flag --context.
func bindSearch(fs *flag.FlagSet, o *options, f *searchFlags) {
	fs.BoolVar(&f.regex, "regex", false, "treat QUERY as a POSIX extended regular expression")
	fs.BoolVar(&f.ignoreCase, "i", false, "ignore case when matching (default: case sensitive)")
	fs.BoolVar(&f.ignoreCase, "ignore-case", false, "ignore case when matching (same as -i)")
	fs.Var(&f.paths, "path", "limit the search to this path prefix (repeatable)")
	fs.Var(&f.repos, "repos", "search these repositories instead of the workspace's one (repeatable, comma-separated)")
	fs.IntVar(&f.contextLines, "context", 0, "print this many lines of context before and after each match")
	fs.IntVar(&o.limit, "n", 0, "maximum number of matches (default: the server's limit)")
	fs.StringVar(&o.revision, "rev", "", "revision to search (default: the workspace branch)")
	fs.BoolVar(&o.jsonOut, "json", false, "print one JSON object per match "+
		"(path, line, text, before, after; when a path or a line is not valid UTF-8, the readable "+
		"field replaces the invalid bytes and path_b64, text_b64, before_b64 or after_b64 carries the exact bytes in base64)")
}

// searchMatchJSON is the --json form of one match. The readable fields are JSON
// strings, in which encoding/json replaces bytes that are not valid UTF-8 with
// U+FFFD. Paths and lines may hold any byte, so whenever a readable field is
// not valid UTF-8, the matching _b64 field carries its exact bytes in base64,
// as the changeset log does for resolved_paths. For before and after, the _b64
// form holds every line, in the same order, when any of them is not valid.
type searchMatchJSON struct {
	Repo      string   `json:"repo,omitempty"`
	Path      string   `json:"path"`
	PathB64   []byte   `json:"path_b64,omitempty"`
	Line      int      `json:"line"`
	Text      string   `json:"text"`
	TextB64   []byte   `json:"text_b64,omitempty"`
	Before    []string `json:"before"`
	BeforeB64 [][]byte `json:"before_b64,omitempty"`
	After     []string `json:"after"`
	AfterB64  [][]byte `json:"after_b64,omitempty"`
}

// cmdSearch searches the files of the workspace's repository, at the workspace
// branch or at --rev, for QUERY — or, with --repos, the named repositories.
// Matches print as path:line:text, like grep. Context lines print as
// path-line-text and groups are separated by "--". A search without matches
// prints nothing and succeeds.
func cmdSearch(ctx context.Context, out io.Writer, o *options, f *searchFlags, args []string) error {
	if len(args) != 1 {
		return usagef("search requires QUERY")
	}
	query := args[0]
	if query == "" {
		return usagef("search requires a non-empty QUERY")
	}
	if o.limit < 0 {
		return usagef("-n must not be negative")
	}
	if f.contextLines < 0 {
		return usagef("--context must not be negative")
	}
	paths := make([]string, 0, len(f.paths))
	for _, raw := range f.paths {
		p, err := workspace.ValidatePath(raw)
		if err != nil {
			return usagef("--path: %v", err)
		}
		paths = append(paths, p)
	}
	repos, err := parseRepositories(f.repos)
	if err != nil {
		return usagef("--repos: %v", err)
	}
	if len(f.repos) > 0 && len(repos) == 0 {
		return usagef("--repos must name at least one repository")
	}
	if len(repos) == 0 {
		return cmdSearchWorkspace(ctx, out, o, f, query, paths)
	}
	return cmdSearchNamed(ctx, out, o, f, repos, query, paths)
}

// parseRepositories splits --repos into the repositories to search, in the
// order they were given. Duplicates are dropped: the same repository searched
// twice would print the same matches twice.
func parseRepositories(f reposList) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, raw := range f {
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			name, err := workspace.ValidatePath(name)
			if err != nil {
				return nil, err
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

// cmdSearchWorkspace is the search of the repository of the workspace, at the
// workspace branch or at --rev. It is the whole of the search command unless
// --repos is given.
func cmdSearchWorkspace(ctx context.Context, out io.Writer, o *options, f *searchFlags, query string, paths []string) error {
	backend, meta, err := remoteFor(ctx, o)
	if err != nil {
		return err
	}
	sb, ok := backend.(*sdkBackend)
	if !ok {
		return errors.New("search: the backend cannot search code")
	}

	matches, _, truncated, servedFromCache, err := sb.repo.SearchCodeDetailed(ctx, sdk.SearchOptions{
		Revision:      pick(o.revision, meta.Branch),
		Query:         query,
		Regex:         f.regex,
		CaseSensitive: !f.ignoreCase,
		Paths:         paths,
		MaxResults:    o.limit,
		ContextLines:  f.contextLines,
	})
	if err != nil {
		return mapError(err)
	}

	if o.jsonOut {
		if err := writeSearchJSON(out, "", matches); err != nil {
			return err
		}
	} else if err := writeSearchText(out, "", matches, f.contextLines > 0); err != nil {
		return err
	}

	if truncated && o.stderr != nil {
		fmt.Fprintln(o.stderr, "graft search: results truncated; raise -n or narrow the query")
	}
	if servedFromCache && o.stderr != nil {
		fmt.Fprintln(o.stderr, "graft search: served from the server's result cache")
	}
	return nil
}

// cmdSearchNamed searches the repositories named by --repos. The workspace,
// when there is one, supplies the server and the default revision; the
// repositories come from the flag, in the order given. Every repository is
// searched at the same revision — the workspace branch by default, or --rev —
// and a repository that cannot be searched is reported on the stderr and left
// out, without stopping the search of the rest. The call succeeds only when
// every repository produced a result.
func cmdSearchNamed(ctx context.Context, out io.Writer, o *options, f *searchFlags, repos []string, query string, paths []string) error {
	// The workspace supplies the server and the branch of the default
	// revision. Outside a workspace there is no branch, so -address and --rev
	// are required instead.
	root, rootErr := workspaceRoot(o)
	var meta workspace.Meta
	hasMeta := false
	if rootErr == nil {
		m, err := workspace.ReadMeta(root)
		if err != nil {
			if o.address != "" {
				// The caller named the server explicitly: the workspace is ignored.
				rootErr = err
			} else {
				return err
			}
		} else {
			meta, hasMeta = m, true
		}
	}

	var address, storage, branch string
	if hasMeta {
		address = pick(o.address, meta.Address)
		storage = pick(o.storage, meta.Storage)
		branch = meta.Branch
	} else {
		address = o.address
		storage = pick(o.storage, defaultStorage)
	}
	if address == "" {
		return usagef("no server address: pass -address or set GRAFT_ADDRESS")
	}
	revision := o.revision
	if revision == "" {
		if branch != "" {
			revision = branch
		} else {
			return usagef("search --repos outside a workspace needs --rev")
		}
	}

	client, err := sdk.Dial(ctx, address, dialOptions(target{
		Address:  address,
		Token:    o.token,
		AgentKey: o.agentKey,
		Storage:  storage,
	})...)
	if err != nil {
		return err
	}
	registerCloser(ctx, client)

	withContext := f.contextLines > 0
	results := searchRepositories(ctx, client, repos, revision, query, paths, f, o)

	var failed []string
	for _, r := range results {
		if r.err != nil {
			if o.stderr != nil {
				fmt.Fprintf(o.stderr, "graft search: %s: %v\n", displayText(r.repoPath), mapError(r.err))
			}
			failed = append(failed, r.repoPath)
			continue
		}
		if err := writeSearchResults(out, r.repoPath, r.matches, o.jsonOut, withContext); err != nil {
			return err
		}
		if r.truncated && o.stderr != nil {
			fmt.Fprintf(o.stderr, "graft search: %s: results truncated; raise -n or narrow the query\n", displayText(r.repoPath))
		}
		if r.servedFromCache && o.stderr != nil {
			fmt.Fprintf(o.stderr, "graft search: %s: served from the server's result cache\n", displayText(r.repoPath))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d repositories failed", len(failed), len(repos))
	}
	return nil
}

// repoSearchResult is the outcome of one repository of a multi-repository
// search: the matches when the search succeeded, or the error that stopped it.
type repoSearchResult struct {
	repoPath        string
	matches         []sdk.SearchMatch
	truncated       bool
	servedFromCache bool
	err             error
}

// searchRepositories searches the repositories concurrently: every search
// is a server-side git grep, and waiting for the slowest of them beats
// waiting for every one one after another. The results are returned in the
// order the repositories were given, so the output stays deterministic.
func searchRepositories(ctx context.Context, client *sdk.Client, repos []string, revision, query string, paths []string, f *searchFlags, o *options) []repoSearchResult {
	results := make([]repoSearchResult, len(repos))
	var wg sync.WaitGroup
	for i, repoPath := range repos {
		i, repoPath := i, repoPath
		wg.Add(1)
		go func() {
			defer wg.Done()
			matches, _, truncated, servedFromCache, err := client.Repo(repoPath).SearchCodeDetailed(ctx, sdk.SearchOptions{
				Revision:      revision,
				Query:         query,
				Regex:         f.regex,
				CaseSensitive: !f.ignoreCase,
				Paths:         paths,
				MaxResults:    o.limit,
				ContextLines:  f.contextLines,
			})
			results[i] = repoSearchResult{
				repoPath:        repoPath,
				matches:         matches,
				truncated:       truncated,
				servedFromCache: servedFromCache,
				err:             err,
			}
		}()
	}
	wg.Wait()
	return results
}

// writeSearchResults prints the matches of the search of one repository. The
// repo is never empty on this path, so every match is labelled with it.
func writeSearchResults(out io.Writer, repo string, matches []sdk.SearchMatch, jsonOut bool, withContext bool) error {
	if jsonOut {
		return writeSearchJSON(out, repo, matches)
	}
	return writeSearchText(out, repo, matches, withContext)
}

// writeSearchJSON prints one JSON object per match, with the exact bytes of
// fields that are not valid UTF-8 in their _b64 form. When repo is set, every
// object carries it.
func writeSearchJSON(out io.Writer, repo string, matches []sdk.SearchMatch) error {
	enc := json.NewEncoder(out)
	for _, m := range matches {
		if err := enc.Encode(searchMatchJSON{
			Repo:      repo,
			Path:      m.Path,
			PathB64:   exactBytes(m.Path),
			Line:      m.Line,
			Text:      m.Text,
			TextB64:   exactBytes(m.Text),
			Before:    nonNilStrings(m.Before),
			BeforeB64: exactLines(m.Before),
			After:     nonNilStrings(m.After),
			AfterB64:  exactLines(m.After),
		}); err != nil {
			return err
		}
	}
	return nil
}

// exactBytes returns the bytes of s when s is not valid UTF-8, and nil
// otherwise, so that the _b64 field only appears when the readable one is
// lossy.
func exactBytes(s string) []byte {
	if utf8.ValidString(s) {
		return nil
	}
	return []byte(s)
}

// exactLines returns the bytes of every line when any line is not valid UTF-8,
// and nil otherwise. All lines are kept so that the indexes match the readable
// form.
func exactLines(lines []string) [][]byte {
	for _, l := range lines {
		if !utf8.ValidString(l) {
			out := make([][]byte, len(lines))
			for i, line := range lines {
				out[i] = []byte(line)
			}
			return out
		}
	}
	return nil
}

// printedPath is the path as it appears in the output: the repository prefix
// in front of the file path when the search names repositories, and the file
// path alone when it does not.
func printedPath(repo, path string) string {
	if repo == "" {
		return path
	}
	return repo + "/" + path
}

// writeSearchText prints matches like grep. The paths and the text come from
// the repository, so they go through displayText. Context lines already shown
// are not repeated, and a match is never printed as context. When repo is set,
// every line carries the repository prefix.
func writeSearchText(out io.Writer, repo string, matches []sdk.SearchMatch, withContext bool) error {
	var (
		path    string
		printed int
		started bool
	)
	for i, m := range matches {
		if m.Path != path {
			printed = 0
		}
		first := m.Line - len(m.Before)
		shown := displayText(printedPath(repo, m.Path))

		if withContext && started && (m.Path != path || first > printed+1) {
			if _, err := io.WriteString(out, "--\n"); err != nil {
				return err
			}
		}
		for j, line := range m.Before {
			n := first + j
			if n <= printed {
				continue
			}
			if _, err := fmt.Fprintf(out, "%s-%d-%s\n", shown, n, displayText(line)); err != nil {
				return err
			}
		}

		if _, err := fmt.Fprintf(out, "%s:%d:%s\n", shown, m.Line, displayText(m.Text)); err != nil {
			return err
		}
		path, printed, started = m.Path, m.Line, true

		for j, line := range m.After {
			n := m.Line + 1 + j
			if i+1 < len(matches) && matches[i+1].Path == m.Path && n >= matches[i+1].Line {
				break
			}
			if _, err := fmt.Fprintf(out, "%s-%d-%s\n", shown, n, displayText(line)); err != nil {
				return err
			}
			printed = n
		}
	}
	return nil
}

// nonNilStrings returns s, or an empty slice for nil, so that JSON shows [].
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
