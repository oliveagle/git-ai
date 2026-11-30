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
	"text/tabwriter"
	"time"

	"github.com/feder-cr/git-ai/sdk"
)

// searchPass is one timed pass of the search workload.
type searchPass struct {
	Duration  time.Duration
	Matches   int
	CommitID  string
	Truncated bool
}

// SearchResult is the result of "graft-bench search".
type SearchResult struct {
	// Branch is the branch the searches ran at.
	Branch string `json:"branch"`
	// Tip is the object ID of the branch at the start of the run.
	Tip string `json:"tip"`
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
	// Matches are the matches of the last pass.
	Matches int `json:"matches"`
}

// runSearch implements "graft-bench search --address ADDR --repo REPO --branch B --query Q".
// It times iterations identical searches of one commit: the same query, regex
// mode, context lines and limit across passes, so that the passes measure the
// steady state an agent pays for a repeated search of the same commit.
func runSearch(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("graft-bench search", flag.ContinueOnError)
	fs.SetOutput(stderr)
	address := fs.String("address", "", "server address, e.g. unix:/run/gitaly.sock (a graft-cache tier works too)")
	storage := fs.String("storage", sdk.DefaultStorage, "storage name")
	token := fs.String("token", "", "server shared token (default $GRAFT_TOKEN)")
	agentKey := fs.String("agent-key", "", "private key of the agent (default $GRAFT_AGENT_KEY)")
	repo := fs.String("repo", "", "relative path of the repository (required)")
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
	if *address == "" || *repo == "" || *branch == "" || *query == "" {
		fmt.Fprintln(stderr, "graft-bench: search needs --address, --repo, --branch and --query")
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

	res, err := runSearchWorkload(ctx, client.Repo(*repo), *branch, *query, *regex, !*ignoreCase, *contextLines, *limit, *iterations)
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

// runSearchWorkload measures iterations identical searches of the branch tip.
func runSearchWorkload(ctx context.Context, repo *sdk.Repo, branch, query string, regex, caseSensitive bool, contextLines, limit, iterations int) (*SearchResult, error) {
	tip, err := repo.ResolveRevision(ctx, branch)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", branch, err)
	}

	passes := make([]searchPass, 0, iterations)
	var matches int
	for i := 0; i < iterations; i++ {
		pass, err := searchOnce(ctx, repo, tip, query, regex, caseSensitive, contextLines, limit)
		if err != nil {
			return nil, fmt.Errorf("pass %d: %w", i+1, err)
		}
		passes = append(passes, pass)
		matches = pass.Matches
	}

	durations := make([]time.Duration, 0, len(passes))
	for _, p := range passes {
		durations = append(durations, p.Duration)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })

	return &SearchResult{
		Tip:            tip,
		Query:          query,
		Regex:          regex,
		ContextLines:   contextLines,
		Iterations:     iterations,
		Passes:         passes,
		MinDuration:    durations[0],
		MaxDuration:    durations[len(durations)-1],
		MedianDuration: durations[len(durations)/2],
		Matches:        matches,
	}, nil
}

// searchOnce runs one search at tip.
func searchOnce(ctx context.Context, repo *sdk.Repo, tip, query string, regex, caseSensitive bool, contextLines, limit int) (searchPass, error) {
	start := time.Now()
	matches, commitID, truncated, err := repo.SearchCode(ctx, sdk.SearchOptions{
		Revision:      tip,
		Query:         query,
		Regex:         regex,
		CaseSensitive: caseSensitive,
		MaxResults:    limit,
		ContextLines:  contextLines,
	})
	if err != nil {
		return searchPass{}, err
	}
	return searchPass{
		Duration:  time.Since(start),
		Matches:   len(matches),
		CommitID:  commitID,
		Truncated: truncated,
	}, nil
}

func writeSearchResultJSON(w io.Writer, res *SearchResult) error {
	type passJSON struct {
		Duration  time.Duration `json:"duration"`
		Matches   int           `json:"matches"`
		CommitID  string        `json:"commit_id"`
		Truncated bool          `json:"truncated"`
	}
	type output struct {
		Branch         string        `json:"branch"`
		Tip            string        `json:"tip"`
		Query          string        `json:"query"`
		Regex          bool          `json:"regex"`
		ContextLines   int           `json:"context_lines"`
		Iterations     int           `json:"iterations"`
		Passes         []passJSON    `json:"passes"`
		MinDuration    time.Duration `json:"min_duration"`
		MaxDuration    time.Duration `json:"max_duration"`
		MedianDuration time.Duration `json:"median_duration"`
		Matches        int           `json:"matches"`
	}
	out := output{
		Branch:         res.Branch,
		Tip:            res.Tip,
		Query:          res.Query,
		Regex:          res.Regex,
		ContextLines:   res.ContextLines,
		Iterations:     res.Iterations,
		MinDuration:    res.MinDuration,
		MaxDuration:    res.MaxDuration,
		MedianDuration: res.MedianDuration,
		Matches:        res.Matches,
	}
	for _, p := range res.Passes {
		out.Passes = append(out.Passes, passJSON{Duration: p.Duration, Matches: p.Matches, CommitID: p.CommitID, Truncated: p.Truncated})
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
	fmt.Fprintf(tw, "tip\t%s\n", res.Tip)
	fmt.Fprintf(tw, "query\t%s\n", res.Query)
	fmt.Fprintf(tw, "regex\t%t\n", res.Regex)
	fmt.Fprintf(tw, "context\t%d\n", res.ContextLines)
	fmt.Fprintf(tw, "iterations\t%d\n", res.Iterations)
	fmt.Fprintf(tw, "matches\t%d\n", res.Matches)
	fmt.Fprintf(tw, "min\t%s\n", res.MinDuration.Round(time.Millisecond))
	fmt.Fprintf(tw, "median\t%s\n", res.MedianDuration.Round(time.Millisecond))
	fmt.Fprintf(tw, "max\t%s\n", res.MaxDuration.Round(time.Millisecond))
	for i, p := range res.Passes {
		fmt.Fprintf(tw, "pass %d\t%s (%d matches%s)\n", i+1, p.Duration.Round(time.Millisecond), p.Matches, truncatedSuffix(p.Truncated))
	}
	return tw.Flush()
}

func truncatedSuffix(truncated bool) string {
	if truncated {
		return ", truncated"
	}
	return ""
}
