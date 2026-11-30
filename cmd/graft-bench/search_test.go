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
		Branch  string      `json:"branch"`
		Tip     string      `json:"tip"`
		Query   string      `json:"query"`
		Iterations int      `json:"iterations"`
		Passes  []struct {
			Duration time.Duration `json:"duration"`
			Matches  int           `json:"matches"`
		} `json:"passes"`
		MinDuration  int64 `json:"min_duration"`
		MaxDuration  int64 `json:"max_duration"`
		Median      int64 `json:"median_duration"`
		Matches       int  `json:"matches"`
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
	}
	require.LessOrEqual(t, got.MinDuration, got.Median)
	require.LessOrEqual(t, got.Median, got.MaxDuration)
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
