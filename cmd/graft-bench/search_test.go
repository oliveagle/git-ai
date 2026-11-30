package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/sdk"
)

// TestRunSearchMeasuresTheBranch runs the benchmark's land path and times the
// searches over the landed branch: the same query, the same context lines and
// the same limit across passes, so that the passes measure the steady state a
// repeated agent query pays for.
func TestRunSearchMeasuresTheBranch(t *testing.T) {
	t.Parallel()

	addr, ctx, storage, relPath := startBenchServer(t)
	client, err := sdk.Dial(ctx, addr, sdk.WithStorage(storage), sdk.WithToken(benchToken))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	be := NewSDKBackend(client, relPath)
	_, err = Run(ctx, Config{Agents: 2, ChangesPerAgent: 2, Mode: ModeLand, Seed: 1, Branch: "bench-search"}, be)
	require.NoError(t, err)

	var stdout, stderr strings.Builder
	code := runSearch(ctx, []string{
		"--address", addr,
		"--token", benchToken,
		"--repo", relPath,
		"--branch", "bench-search",
		"--query", "change 1",
		"--iterations", "2",
		"--format", "json",
	}, &stdout, &stderr)
	require.Zero(t, code, "stderr: %s", stderr.String())

	var got struct {
		Branch     string `json:"branch"`
		Tip        string `json:"tip"`
		Query      string `json:"query"`
		Iterations int    `json:"iterations"`
		Passes     []struct {
			Duration        time.Duration `json:"duration"`
			Matches         int           `json:"matches"`
			ServedFromCache bool          `json:"served_from_cache"`
			FirstMatch      time.Duration `json:"first_match_duration"`
		} `json:"passes"`
		MinDuration int64 `json:"min_duration"`
		MaxDuration int64 `json:"max_duration"`
		Median      int64 `json:"median_duration"`
		WarmMedian  int64 `json:"warm_median_duration"`
		Matches     int   `json:"matches"`
		CacheHits   int   `json:"cache_hits"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout.String()), &got))
	require.Equal(t, "bench-search", got.Branch)
	require.Equal(t, "change 1", got.Query)
	require.NotEmpty(t, got.Tip)
	require.Equal(t, 2, got.Iterations)
	require.Len(t, got.Passes, 2)
	require.Greater(t, got.Matches, 0, "a pass must find the changed files")
	for _, p := range got.Passes {
		require.GreaterOrEqual(t, p.Duration, int64(0))
		require.Greater(t, p.Matches, 0)
		require.Greater(t, p.FirstMatch, time.Duration(0), "a pass with matches reports a first match")
	}
	require.LessOrEqual(t, got.MinDuration, got.Median)
	require.LessOrEqual(t, got.Median, got.MaxDuration)
	require.Equal(t, int64(got.Passes[1].Duration), got.WarmMedian, "with two passes the warm median is the second pass")
	require.False(t, got.Passes[0].ServedFromCache, "the first pass must be computed, not replayed")
	require.True(t, got.Passes[1].ServedFromCache, "the repeated pass must replay from the result cache")
	require.Equal(t, 1, got.CacheHits, "cache_hits is the last pass's cache hits")
}

// TestRunSearchRequiresTheRequiredFlags checks the flag validation, as the
// reads arm does.
func TestRunSearchRequiresTheRequiredFlags(t *testing.T) {
	ctx := context.Background()

	var stdout, stderr strings.Builder
	code := runSearch(ctx, []string{}, &stdout, &stderr)
	require.Equal(t, 2, code)
	require.Contains(t, stderr.String(), "needs --address")
}

// TestRunSearchWithReposMeasuresEveryRepo runs the land path on two
// repositories and times the searches the way --repos does: one concurrent
// fan-out over both repositories per pass. The matches are the sum of both
// repositories, in the order --repos gave them, and the duration of the pass
// is the duration of the fan-out.
func TestRunSearchWithReposMeasuresEveryRepo(t *testing.T) {
	t.Parallel()

	addr, ctx, storage, repoA := startBenchServer(t)
	relPathB := "bench-search-b"
	require.NoError(t, createRepository(ctx, addr, benchToken, storage, relPathB))

	client, err := sdk.Dial(ctx, addr, sdk.WithStorage(storage), sdk.WithToken(benchToken))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	_, err = Run(ctx, Config{Agents: 2, ChangesPerAgent: 2, Mode: ModeLand, Seed: 1, Branch: "bench-search"}, NewSDKBackend(client, repoA))
	require.NoError(t, err)
	_, err = Run(ctx, Config{Agents: 2, ChangesPerAgent: 2, Mode: ModeLand, Seed: 1, Branch: "bench-search"}, NewSDKBackend(client, relPathB))
	require.NoError(t, err)

	var stdout, stderr strings.Builder
	code := runSearch(ctx, []string{
		"--address", addr,
		"--token", benchToken,
		"--repos", repoA + "," + relPathB,
		"--branch", "bench-search",
		"--query", "change 1",
		"--iterations", "2",
		"--format", "json",
	}, &stdout, &stderr)
	require.Zero(t, code, "stderr: %s", stderr.String())

	var got struct {
		Branch         string   `json:"branch"`
		Repos          []string `json:"repos"`
		Tips           []string `json:"tips"`
		Query          string   `json:"query"`
		Matches        int      `json:"matches"`
		MatchesPerRepo []int    `json:"matches_per_repo"`
		CacheHits      int      `json:"cache_hits"`
		Passes         []struct {
			Duration   time.Duration `json:"duration"`
			Matches    int           `json:"matches"`
			FirstMatch time.Duration `json:"first_match_duration"`
			Repos      []struct {
				Name            string        `json:"name"`
				CommitID        string        `json:"commit_id"`
				Matches         int           `json:"matches"`
				ServedFromCache bool          `json:"served_from_cache"`
				FirstMatch      time.Duration `json:"first_match_duration"`
			} `json:"repos"`
		} `json:"passes"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout.String()), &got))
	require.Equal(t, "bench-search", got.Branch)
	require.Equal(t, []string{repoA, relPathB}, got.Repos, "the repositories keep the flag order")
	require.Len(t, got.Tips, 2)
	require.NotEmpty(t, got.Tips[0])
	require.NotEmpty(t, got.Tips[1])
	require.Equal(t, "change 1", got.Query)
	require.Len(t, got.Passes, 2)
	require.Len(t, got.MatchesPerRepo, 2)
	for _, p := range got.Passes {
		require.Len(t, p.Repos, 2, "a pass must carry one entry per repository")
		require.Equal(t, repoA, p.Repos[0].Name)
		require.Equal(t, relPathB, p.Repos[1].Name)
		total := 0
		for _, r := range p.Repos {
			require.Greater(t, r.Matches, 0, "every repository must match the query")
			require.NotEmpty(t, r.CommitID)
			require.Greater(t, r.FirstMatch, time.Duration(0), "each repository reports its first match")
			total += r.Matches
		}
		require.Greater(t, p.FirstMatch, time.Duration(0), "a pass with matches reports a first match")
		require.Equal(t, total, p.Matches, "a pass's match count is the sum over the repositories")
	}
	last := got.Passes[len(got.Passes)-1]
	require.Equal(t, last.Matches, got.Matches, "matches is the last pass' total")
	require.Equal(t, last.Repos[0].Matches, got.MatchesPerRepo[0])
	require.Equal(t, last.Repos[1].Matches, got.MatchesPerRepo[1])
	require.Greater(t, got.Matches, 0)
	for _, r := range got.Passes[0].Repos {
		require.False(t, r.ServedFromCache, "pass 1 must compute both repositories")
	}
	for _, r := range got.Passes[1].Repos {
		require.True(t, r.ServedFromCache, "pass 2 must replay both repositories")
	}
	require.Equal(t, 2, got.CacheHits, "cache_hits is the last pass's cache hits")
}

// TestRunSearchRequiresRepoOrRepos checks the flag validation for the
// --repo/--repos split.
func TestRunSearchRequiresRepoOrRepos(t *testing.T) {
	ctx := context.Background()

	var stdout, stderr strings.Builder
	code := runSearch(ctx, []string{"--address", "unix:/tmp/nope.sock", "--branch", "b", "--query", "q"}, &stdout, &stderr)
	require.Equal(t, 2, code)
	require.Contains(t, stderr.String(), "one of --repo or --repos")

	code = runSearch(ctx, []string{"--address", "unix:/tmp/nope.sock", "--branch", "b", "--query", "q", "--repo", "r", "--repos", "r"}, &stdout, &stderr)
	require.Equal(t, 2, code)
	require.Contains(t, stderr.String(), "mutually exclusive")

	code = runSearch(ctx, []string{"--address", "unix:/tmp/nope.sock", "--branch", "b", "--query", "q", "--repos", ""}, &stdout, &stderr)
	require.Equal(t, 2, code)
	require.Contains(t, stderr.String(), "at least one repository")
}

// TestParseRepos checks dedup, order and empty-entry handling.
func TestParseRepos(t *testing.T) {
	require.Equal(t, []string{"a", "b", "c"}, parseRepos(reposList{"a,b", "c,a"}))
	require.Equal(t, []string{"a", "b"}, parseRepos(reposList{"a", "b", "a"}))
	require.Empty(t, parseRepos(reposList{"", " , "}))
}

// TestWarmMedianIsTheMedianAfterTheFirstPass checks the steady-state helper:
// the median of the passes after the first, and zero with no pass beyond
// the first.
func TestWarmMedianIsTheMedianAfterTheFirstPass(t *testing.T) {
	passes := []searchPass{
		{Duration: 9 * time.Second},
		{Duration: 3 * time.Second},
		{Duration: 1 * time.Second},
		{Duration: 5 * time.Second},
	}
	require.Equal(t, 3*time.Second, warmMedian(passes))
	require.Equal(t, time.Duration(0), warmMedian(passes[:1]), "no pass beyond the first reports zero")
}

// TestSearchTableReportsTheWarmMedian checks the table output: with more than
// one pass it reports the median of the passes after the first one, with one
// pass it omits the row.
func TestSearchTableReportsTheWarmMedian(t *testing.T) {
	res := &SearchResult{
		Branch:       "main",
		Tip:          "0",
		Query:        "q",
		ContextLines: 0,
		Iterations:   4,
		Passes: []searchPass{
			{Duration: 9 * time.Second, Matches: 1},
			{Duration: 3 * time.Second, Matches: 1},
			{Duration: 1 * time.Second, Matches: 1},
			{Duration: 5 * time.Second, Matches: 1},
		},
		MinDuration:    time.Second,
		MaxDuration:    9 * time.Second,
		MedianDuration: 4 * time.Second,
		Matches:        1,
	}
	var buf strings.Builder
	require.NoError(t, writeSearchResultTable(&buf, res))
	out := buf.String()
	require.Contains(t, out, "warm median")
	require.Contains(t, out, "3s")

	res.Iterations = 1
	res.Passes = res.Passes[:1]
	buf.Reset()
	require.NoError(t, writeSearchResultTable(&buf, res))
	require.NotContains(t, buf.String(), "warm median")
}
