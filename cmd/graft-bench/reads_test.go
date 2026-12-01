package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/sdk"
)

// TestRunReadsMeasuresTheBranch measures a real read of a landed branch:
// resolve, list and fetch, twice, with the JSON shape the runner reads.
func TestRunReadsMeasuresTheBranch(t *testing.T) {
	t.Parallel()

	addr, ctx, storage, relPath := startBenchServer(t)
	client, err := sdk.Dial(ctx, addr, sdk.WithStorage(storage), sdk.WithToken(benchToken))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	be := NewSDKBackend(client, relPath)
	res, err := Run(ctx, Config{Agents: 2, ChangesPerAgent: 2, Mode: ModeLand, Seed: 1, Branch: "bench-reads"}, be)
	require.NoError(t, err)
	require.Equal(t, 4, res.Landed)

	var stdout, stderr strings.Builder
	code := runReads(ctx, []string{
		"--address", addr,
		"--token", benchToken,
		"--repo", relPath,
		"--branch", "bench-reads",
		"--iterations", "2",
		"--format", "json",
	}, &stdout, &stderr)
	require.Zero(t, code, "stderr: %s", stderr.String())

	var got struct {
		Branch       string        `json:"branch"`
		Tip          string        `json:"tip"`
		Iterations   int           `json:"iterations"`
		Passes       []passJSON    `json:"passes"`
		MinDuration  int64         `json:"min_duration"`
		MaxDuration  int64         `json:"max_duration"`
		Median       int64         `json:"median_duration"`
		Objects      int           `json:"objects"`
		Bytes        int64         `json:"bytes"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout.String()), &got))
	require.Equal(t, "bench-reads", got.Branch)
	require.NotEmpty(t, got.Tip)
	require.Equal(t, 2, got.Iterations)
	require.Len(t, got.Passes, 2)
	require.Greater(t, got.Objects, 0, "a pass must fetch the blobs of the branch")
	require.Greater(t, got.Bytes, int64(0))
	require.GreaterOrEqual(t, got.MinDuration, int64(0))
	require.LessOrEqual(t, got.MinDuration, got.Median)
	require.LessOrEqual(t, got.Median, got.MaxDuration)
}

// TestRunReadsUsageRefusesAnIncompleteInvocation checks that the subcommand
// refuses an invocation without its required flags.
func TestRunReadsUsageRefusesAnIncompleteInvocation(t *testing.T) {
	t.Parallel()

	var stdout, stderr strings.Builder
	code := runReads(context.Background(), []string{}, &stdout, &stderr)
	require.Equal(t, 2, code)
	require.Contains(t, stderr.String(), "--address")
}

// passJSON is the JSON shape of one pass, mirroring the renderer.
type passJSON struct {
	Duration int64 `json:"duration"`
	Objects  int   `json:"objects"`
	Bytes    int64 `json:"bytes"`
}
