package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/feder-cr/git-ai/sdk"
)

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

// parseRepos splits the --repos values into the repositories to search, in
// the order they were given. Empty entries are dropped, and the same
// repository twice is searched once: the same matches printed twice would
// only double the count.
func parseRepos(f reposList) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range f {
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// repoHandle is one repository of a search workload: the name it was given
// under, and the handle used to search it.
type repoHandle struct {
	Name string
	Repo *sdk.Repo
}

// searchPass is one timed pass of the search workload.
type searchPass struct {
	Duration  time.Duration
	Matches   int
	CommitID  string // single-repo mode only
	Truncated bool
	Repos     []repoPass // multi-repo mode only
	// ServedFromCache is true when the pass was served by the server's
	// in-memory result cache. Single-repo mode only, so a table row can
	// distinguish a replayed pass from a recomputed one.
	ServedFromCache bool
	// FirstMatch is how long the first match took to arrive, measured from
	// the start of the pass. Zero when the pass produced no match.
	FirstMatch time.Duration
}

// repoPass is the per-repository detail of one multi-repo pass.
type repoPass struct {
	Name            string
	CommitID        string
	Matches         int
	Truncated       bool
	ServedFromCache bool
	// FirstMatch is how long the first match took to arrive, measured
	// from the start of the pass. Zero when the pass produced no match.
	FirstMatch time.Duration
}

// SearchResult is the result of "graft-bench search".
type SearchResult struct {
	// Branch is the branch the searches ran at.
	Branch string `json:"branch"`
	// Tip is the object ID of the branch at the start of the run. Set in
	// single-repo mode only; multi-repo mode carries Tips instead.
	Tip string `json:"tip,omitempty"`
	// Repos and Tips are the repositories and the resolved tips the
	// passes ran at, in the same order as the --repos flag. Multi-repo
	// mode only.
	Repos []string `json:"repos,omitempty"`
	Tips  []string `json:"tips,omitempty"`
	// Query is the query the searches ran.
	Query string `json:"query"`
	// Regex reports whether the query was read as a regular expression.
	Regex bool `json:"regex"`
	// ContextLines is the number of lines of context per side the searches
	// asked for. Identical options across passes are what measure steady
	// state and what a repeated agent query pays.
	ContextLines   int `json:"context_lines"`
	Iterations     int `json:"iterations"`
	Passes         []searchPass
	MinDuration    time.Duration `json:"min_duration"`
	MaxDuration    time.Duration `json:"max_duration"`
	MedianDuration time.Duration `json:"median_duration"`
	// Matches are the matches of the last pass (the total across all
	// repositories).
	Matches int `json:"matches"`
	// MatchesPerRepo, in the order of Repos, is the last pass' per-repo
	// match count. Multi-repo mode only.
	MatchesPerRepo []int `json:"matches_per_repo,omitempty"`
	// CacheHits is the number of repositories served from the server's
	// in-memory result cache in the last pass.
	CacheHits int `json:"cache_hits,omitempty"`
}

// runSearch implements "graft-bench search --address ADDR --repo REPO --branch B --query Q",
// or, with --repos, the same workload across the repositories named by it.
// It times iterations identical searches: the same query, regex mode,
// context lines and limit across passes, so the passes measure the steady
// state a repeated agent query pays. In multi-repo mode each pass is one
// concurrent fan-out over every repository, and the wall time of the pass
// is what that fan-out costs.
func runSearch(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("graft-bench search", flag.ContinueOnError)
	fs.SetOutput(stderr)
	address := fs.String("address", "", "server address, e.g. unix:/run/gitaly.sock (a graft-cache tier works too)")
	storage := fs.String("storage", sdk.DefaultStorage, "storage name")
	token := fs.String("token", "", "server shared token (default $GRAFT_TOKEN)")
	agentKey := fs.String("agent-key", "", "private key of the agent (default $GRAFT_AGENT_KEY)")
	repo := fs.String("repo", "", "relative path of the repository (required unless --repos is given)")
	var repos reposList
	fs.Var(&repos, "repos", "search these repositories instead of one (repeatable, comma-separated; mutually exclusive with --repo)")
	branch := fs.String("branch", "", "branch to search at (required)")
	query := fs.String("query", "", "query to search for (required)")
	regex := fs.Bool("regex", false, "read the query as a POSIX extended regular expression")
	ignoreCase := fs.Bool("ignore-case", false, "ignore case when matching (default: case sensitive)")
	contextLines := fs.Int("context", 0, "lines of context before and after each match")
	limit := fs.Int("limit", 0, "maximum number of matches (0: the server's default)")
	iterations := fs.Int("iterations", 5, "number of timed passes")
	format := fs.String("format", "table", "output format: table or json")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *address == "" || *branch == "" || *query == "" {
		fmt.Fprintln(stderr, "graft-bench: search needs --address, --branch, --query, and one of --repo or --repos")
		return 2
	}
	if *repo != "" && len(repos) > 0 {
		fmt.Fprintln(stderr, "graft-bench: --repo and --repos are mutually exclusive")
		return 2
	}
	if *repo == "" && len(repos) == 0 {
		fmt.Fprintln(stderr, "graft-bench: search needs --address, --branch, --query, and one of --repo or --repos")
		return 2
	}
	if *limit < 0 {
		fmt.Fprintln(stderr, "graft-bench: --limit must not be negative")
		return 2
	}
	if *contextLines < 0 {
		fmt.Fprintln(stderr, "graft-bench: --context must not be negative")
		return 2
	}
	if *iterations < 1 {
		fmt.Fprintln(stderr, "graft-bench: --iterations must be at least 1")
		return 2
	}

	if *token == "" {
		*token = os.Getenv("GRAFT_TOKEN")
	}
	if *agentKey == "" {
		*agentKey = os.Getenv("GRAFT_AGENT_KEY")
	}

	var names []string
	if *repo != "" {
		names = []string{*repo}
	} else {
		names = parseRepos(repos)
		if len(names) == 0 {
			fmt.Fprintln(stderr, "graft-bench: --repos must name at least one repository")
			return 2
		}
	}

	dialOpts := []sdk.DialOption{sdk.WithStorage(*storage)}
	switch {
	case *token != "":
		dialOpts = append(dialOpts, sdk.WithToken(*token))
	case *agentKey != "":
		dialOpts = append(dialOpts, sdk.WithAgentKey(*agentKey))
	}
	client, err := sdk.Dial(ctx, *address, dialOpts...)
	if err != nil {
		fmt.Fprintf(stderr, "graft-bench: dial %s: %v\n", *address, err)
		return 1
	}
	defer func() { _ = client.Close() }()

	handles := make([]repoHandle, 0, len(names))
	for _, name := range names {
		handles = append(handles, repoHandle{Name: name, Repo: client.Repo(name)})
	}

	res, err := runSearchWorkload(ctx, handles, *branch, *query, *regex, !*ignoreCase, *contextLines, *limit, *iterations)
	if err != nil {
		fmt.Fprintf(stderr, "graft-bench: %v\n", err)
		return 1
	}
	res.Branch = *branch

	if *format == "json" {
		if err := writeSearchResultJSON(stdout, res); err != nil {
			fmt.Fprintf(stderr, "graft-bench: write output: %v\n", err)
			return 1
		}
		return 0
	}
	if err := writeSearchResultTable(stdout, res); err != nil {
		fmt.Fprintf(stderr, "graft-bench: write output: %v\n", err)
		return 1
	}
	return 0
}

// runSearchWorkload measures iterations identical fan-out searches over the
// repositories in handles: the same query, regex mode, context lines and
// limit across passes, so that the passes measure the steady state an agent
// pays for a repeated search. The branch is resolved to a commit once,
// outside the passes — a pass runs at that commit, never at a moving tip,
// so a pass is a fair measurement and not a race.
func runSearchWorkload(ctx context.Context, handles []repoHandle, branch, query string, regex, caseSensitive bool, contextLines, limit, iterations int) (*SearchResult, error) {
	tips, err := resolveTips(ctx, handles, branch)
	if err != nil {
		return nil, err
	}

	passes := make([]searchPass, 0, iterations)
	var matches int
	var matchesPerRepo []int
	var cacheHits int
	for i := 0; i < iterations; i++ {
		pass, err := searchFanOut(ctx, handles, tips, query, regex, caseSensitive, contextLines, limit)
		if err != nil {
			return nil, fmt.Errorf("pass %d: %w", i+1, err)
		}
		passes = append(passes, pass)
		matches = pass.Matches
		matchesPerRepo = repoMatches(pass.Repos)
		cacheHits = repoCacheHits(pass.Repos)
		if len(handles) == 1 {
			if pass.ServedFromCache {
				cacheHits = 1
			}
		}
	}

	durations := make([]time.Duration, 0, len(passes))
	for _, p := range passes {
		durations = append(durations, p.Duration)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })

	res := &SearchResult{
		Query:          query,
		Regex:          regex,
		ContextLines:   contextLines,
		Iterations:     iterations,
		Passes:         passes,
		MinDuration:    durations[0],
		MaxDuration:    durations[len(durations)-1],
		MedianDuration: durations[len(durations)/2],
		Matches:        matches,
		CacheHits:      cacheHits,
	}
	if len(handles) == 1 {
		res.Tip = tips[0]
	} else {
		res.Repos = make([]string, 0, len(handles))
		for _, h := range handles {
			res.Repos = append(res.Repos, h.Name)
		}
		res.Tips = tips
		res.MatchesPerRepo = matchesPerRepo
	}
	return res, nil
}

// repoMatches extracts the per-repository match counts of a pass. Single
// repo passes carry no per-repo detail, and report one count of the total.
func repoMatches(detail []repoPass) []int {
	if len(detail) == 0 {
		return nil
	}
	out := make([]int, len(detail))
	for i, r := range detail {
		out[i] = r.Matches
	}
	return out
}

// repoCacheHits counts the repositories of a pass that were served by the
// server's in-memory result cache. Single-repo passes carry no per-repo
// detail and report no hits here; the single-repo cache flag lives on the pass.
func repoCacheHits(detail []repoPass) int {
	n := 0
	for _, r := range detail {
		if r.ServedFromCache {
			n++
		}
	}
	return n
}

// resolveTips resolves the branch to a commit in every repository. The
// branch is resolved once, outside the passes, so that every pass runs at
// the same commit and the measurement is not a race with a moving tip.
func resolveTips(ctx context.Context, handles []repoHandle, branch string) ([]string, error) {
	tips := make([]string, len(handles))
	errs := make([]error, len(handles))
	var wg sync.WaitGroup
	for i, h := range handles {
		i, h := i, h
		wg.Add(1)
		go func() {
			defer wg.Done()
			tips[i], errs[i] = h.Repo.ResolveRevision(ctx, branch)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("%s: resolve %s: %w", handles[i].Name, branch, err)
		}
	}
	return tips, nil
}

// searchFanOut runs one pass over every repository concurrently. The wall
// time of the pass is the duration of the whole fan-out — what a repeated
// agent query pays when it searches every repository at once. A failure in
// one repository fails the pass, naming the repository.
func searchFanOut(ctx context.Context, handles []repoHandle, tips []string, query string, regex, caseSensitive bool, contextLines, limit int) (searchPass, error) {
	type outcome struct {
		commitID   string
		matches    int
		truncated  bool
		fromCache  bool
		firstMatch time.Duration
		err        error
	}
	start := time.Now()
	outcomes := make([]outcome, len(handles))
	var wg sync.WaitGroup
	for i, h := range handles {
		i, h := i, h
		wg.Add(1)
		go func() {
			defer wg.Done()
			var firstMatch time.Time
			var matchCount int
			commitID, truncated, fromCache, err := h.Repo.StreamSearchCode(ctx, sdk.SearchOptions{
				Revision:      tips[i],
				Query:         query,
				Regex:         regex,
				CaseSensitive: caseSensitive,
				MaxResults:    limit,
				ContextLines:  contextLines,
			}, func(m sdk.SearchMatch) (bool, error) {
				if firstMatch.IsZero() {
					firstMatch = time.Now()
				}
				matchCount++
				return false, nil
			})
			if err != nil {
				outcomes[i].err = err
				return
			}
			outcomes[i].commitID = commitID
			outcomes[i].matches = matchCount
			outcomes[i].truncated = truncated
			outcomes[i].fromCache = fromCache
			if !firstMatch.IsZero() {
				outcomes[i].firstMatch = firstMatch.Sub(start)
			}
		}()
	}
	wg.Wait()
	for i, o := range outcomes {
		if o.err != nil {
			return searchPass{}, fmt.Errorf("%s: %w", handles[i].Name, o.err)
		}
	}

	pass := searchPass{Duration: time.Since(start)}
	for _, o := range outcomes {
		if o.firstMatch > 0 && (pass.FirstMatch == 0 || o.firstMatch < pass.FirstMatch) {
			pass.FirstMatch = o.firstMatch
		}
	}
	for i, o := range outcomes {
		pass.Matches += o.matches
		if o.truncated {
			pass.Truncated = true
		}
		if len(handles) == 1 {
			pass.CommitID = o.commitID
			pass.ServedFromCache = o.fromCache
			continue
		}
		pass.Repos = append(pass.Repos, repoPass{
			Name:            handles[i].Name,
			CommitID:        o.commitID,
			Matches:         o.matches,
			Truncated:       o.truncated,
			ServedFromCache: o.fromCache,
			FirstMatch:      o.firstMatch,
		})
	}
	return pass, nil
}

func writeSearchResultJSON(w io.Writer, res *SearchResult) error {
	type repoPassJSON struct {
		Name            string        `json:"name"`
		CommitID        string        `json:"commit_id"`
		Matches         int           `json:"matches"`
		Truncated       bool          `json:"truncated"`
		ServedFromCache bool          `json:"served_from_cache,omitempty"`
		FirstMatch      time.Duration `json:"first_match_duration,omitempty"`
	}
	type passJSON struct {
		Duration        time.Duration  `json:"duration"`
		FirstMatch      time.Duration  `json:"first_match_duration,omitempty"`
		Matches         int            `json:"matches"`
		CommitID        string         `json:"commit_id,omitempty"`
		Truncated       bool           `json:"truncated"`
		ServedFromCache bool           `json:"served_from_cache,omitempty"`
		Repos           []repoPassJSON `json:"repos,omitempty"`
	}
	type output struct {
		Branch         string        `json:"branch"`
		Tip            string        `json:"tip,omitempty"`
		Repos          []string      `json:"repos,omitempty"`
		Tips           []string      `json:"tips,omitempty"`
		Query          string        `json:"query"`
		Regex          bool          `json:"regex"`
		ContextLines   int           `json:"context_lines"`
		Iterations     int           `json:"iterations"`
		Passes         []passJSON    `json:"passes"`
		MinDuration    time.Duration `json:"min_duration"`
		MaxDuration    time.Duration `json:"max_duration"`
		MedianDuration time.Duration `json:"median_duration"`
		WarmMedian     time.Duration `json:"warm_median_duration,omitempty"`
		Matches        int           `json:"matches"`
		MatchesPerRepo []int         `json:"matches_per_repo,omitempty"`
		CacheHits      int           `json:"cache_hits,omitempty"`
	}
	out := output{
		Branch:         res.Branch,
		Tip:            res.Tip,
		Repos:          res.Repos,
		Tips:           res.Tips,
		Query:          res.Query,
		Regex:          res.Regex,
		ContextLines:   res.ContextLines,
		Iterations:     res.Iterations,
		MinDuration:    res.MinDuration,
		MaxDuration:    res.MaxDuration,
		MedianDuration: res.MedianDuration,
		WarmMedian:     warmMedian(res.Passes),
		Matches:        res.Matches,
		MatchesPerRepo: res.MatchesPerRepo,
		CacheHits:      res.CacheHits,
	}
	for _, p := range res.Passes {
		pj := passJSON{
			Duration:        p.Duration,
			FirstMatch:      p.FirstMatch,
			Matches:         p.Matches,
			CommitID:        p.CommitID,
			Truncated:       p.Truncated,
			ServedFromCache: p.ServedFromCache,
		}
		for _, r := range p.Repos {
			pj.Repos = append(pj.Repos, repoPassJSON{
				Name:            r.Name,
				CommitID:        r.CommitID,
				Matches:         r.Matches,
				Truncated:       r.Truncated,
				ServedFromCache: r.ServedFromCache,
				FirstMatch:      r.FirstMatch,
			})
		}
		out.Passes = append(out.Passes, pj)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func writeSearchResultTable(w io.Writer, res *SearchResult) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "label\tsearch\n")
	fmt.Fprintf(tw, "mode\tsearch workload\n")
	fmt.Fprintf(tw, "branch\t%s\n", res.Branch)
	if len(res.Repos) == 0 {
		fmt.Fprintf(tw, "tip\t%s\n", res.Tip)
	} else {
		fmt.Fprintf(tw, "repos\t%s\n", strings.Join(res.Repos, ", "))
		for i, name := range res.Repos {
			fmt.Fprintf(tw, "tip %s\t%s\n", name, res.Tips[i])
		}
	}
	fmt.Fprintf(tw, "query\t%s\n", res.Query)
	fmt.Fprintf(tw, "regex\t%t\n", res.Regex)
	fmt.Fprintf(tw, "context\t%d\n", res.ContextLines)
	fmt.Fprintf(tw, "iterations\t%d\n", res.Iterations)
	if len(res.Repos) == 0 {
		fmt.Fprintf(tw, "matches\t%d\n", res.Matches)
	} else {
		fmt.Fprintf(tw, "matches\t%d (%s)\n", res.Matches, matchesBreakdown(res))
	}
	if len(res.Repos) == 0 {
		if res.CacheHits == 1 {
			fmt.Fprintf(tw, "cache\thit\n")
		} else {
			fmt.Fprintf(tw, "cache\tmiss\n")
		}
	} else {
		fmt.Fprintf(tw, "cache\t%d of %d served from cache (last pass)\n", res.CacheHits, len(res.Repos))
	}
	fmt.Fprintf(tw, "first match\t%s\n", medianFirstMatch(res.Passes))

	fmt.Fprintf(tw, "min\t%s\n", res.MinDuration.Round(time.Millisecond))
	fmt.Fprintf(tw, "median\t%s\n", res.MedianDuration.Round(time.Millisecond))
	fmt.Fprintf(tw, "max\t%s\n", res.MaxDuration.Round(time.Millisecond))
	if len(res.Passes) > 1 {
		fmt.Fprintf(tw, "warm median\t%s\n", warmMedian(res.Passes).Round(time.Millisecond))
	}
	for i, p := range res.Passes {
		fmt.Fprintf(tw, "pass %d\t%s (%d matches%s)\n", i+1, p.Duration.Round(time.Millisecond), p.Matches, truncatedSuffix(p.Truncated))
	}
	return tw.Flush()
}

// medianFirstMatch returns the median of the passes' first-match latency across the
// passes that produced a match, and "not measured" when no pass did.
func medianFirstMatch(passes []searchPass) string {
	vals := make([]time.Duration, 0, len(passes))
	for _, p := range passes {
		if p.FirstMatch > 0 {
			vals = append(vals, p.FirstMatch)
		}
	}
	if len(vals) == 0 {
		return "not measured"
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	return vals[len(vals)/2].Round(time.Millisecond).String()
}

// matchesBreakdown prints the last pass' per-repo match counts, in the
// order of the repositories, as "name: count, name: count".
func matchesBreakdown(res *SearchResult) string {
	parts := make([]string, len(res.Repos))
	for i := range res.Repos {
		parts[i] = fmt.Sprintf("%s: %d", res.Repos[i], res.MatchesPerRepo[i])
	}
	return strings.Join(parts, ", ")
}

func truncatedSuffix(truncated bool) string {
	if truncated {
		return ", truncated"
	}
	return ""
}

// warmMedian returns the median duration of the passes after the first one —
// the steady state a repeated identical query pays once the first pass has
// paid the round trip. It returns zero when there is no pass beyond the first.
func warmMedian(passes []searchPass) time.Duration {
	if len(passes) < 2 {
		return 0
	}
	vals := make([]time.Duration, 0, len(passes)-1)
	for _, p := range passes[1:] {
		vals = append(vals, p.Duration)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	return vals[len(vals)/2]
}
