package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/internal/featureflag"
	"github.com/feder-cr/git-ai/internal/git/gittest"
	"github.com/feder-cr/git-ai/internal/gitaly/service/setup"
	"github.com/feder-cr/git-ai/internal/gitlab"
	"github.com/feder-cr/git-ai/internal/testhelper"
	"github.com/feder-cr/git-ai/internal/testhelper/testcfg"
	"github.com/feder-cr/git-ai/internal/testhelper/testserver"
	"github.com/feder-cr/git-ai/sdk"
)

// startBenchSSHServer starts a standalone server with no agents and the SSH
// transport of gitaly-ssh, and returns its address, the context to use with
// it, the storage and relative path of an empty repository, the path of
// the gitaly-ssh binary, and the path of the git binary that the server
// runs — the bundled Git of the repository root — which the local backend
// uses for the classic transport.
//
// The local backend runs with the shared operator token, not with agent keys:
// an agent key cannot fetch over gitaly-ssh (the server refuses a signed
// upload-pack), so the classic clones of the benchmark runs run with the
// credential of the operator, the same one the SDK backend uses.
func startBenchSSHServer(t *testing.T) (addr string, ctx context.Context, storage, relPath, gitalySSH, git string) {
	t.Helper()

	ctx = featureflag.OutgoingCtxWithFeatureFlag(testhelper.Context(t), featureflag.GPGSigning, false)
	cfg := testcfg.Build(t)
	cfg.Auth.Token = benchToken
	cfg.Graft.Standalone = true

	testcfg.BuildGitalySSH(t, cfg)
	testcfg.BuildGitalyHooks(t, cfg)

	addr = testserver.RunGitalyServer(t, cfg, setup.RegisterAll,
		testserver.WithGitLabClient(gitlab.NewStandaloneClient(cfg.Graft, testhelper.SharedLogger(t))),
	)
	cfg.SocketPath = addr

	// Only the setup call carries gitaly-servers metadata. The context of the
	// stack is used for agent calls too, and agents may not send it.
	ctx = testhelper.MergeOutgoingMetadata(ctx, testcfg.GitalyServersMetadataFromCfg(t, cfg))
	repoProto, _ := gittest.CreateRepository(t, ctx, cfg)

	return addr, ctx, cfg.Storages[0].Name, repoProto.GetRelativePath(), cfg.BinaryPath("gitaly-ssh"), filepath.Join(cfg.RuntimeDir, "gitaly-git-master")
}

// localBenchBackend builds the local backend of the server started by
// startBenchSSHServer, in a fresh work directory.
func localBenchBackend(t *testing.T, ctx context.Context, addr, storage, relPath, gitalySSH, git string) *LocalGitBackend {
	t.Helper()

	client, err := sdk.Dial(ctx, addr, sdk.WithStorage(storage), sdk.WithToken(benchToken))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	return NewLocalGitBackend(client.Repo(relPath), LocalGitBackendOptions{
		Address:     addr,
		Storage:     storage,
		GitalySSH:   gitalySSH,
		SharedToken: benchToken,
		GitBin:      git,
		WorkDir:     filepath.Join(t.TempDir(), "clones"),
	})
}

// TestLocalBackendAgainstServer runs the benchmark through the local backend
// on a real server with the shared token: one clone per agent, one private
// branch per change, one rebase-and-push per land.
func TestLocalBackendAgainstServer(t *testing.T) {
	t.Parallel()

	addr, ctx, storage, relPath, gitalySSH, git := startBenchSSHServer(t)

	t.Run("no shared changes land", func(t *testing.T) {
		t.Parallel()

		be := localBenchBackend(t, ctx, addr, storage, relPath, gitalySSH, git)
		cfg := Config{Agents: 4, ChangesPerAgent: 3, Mode: ModeLand, Seed: 1, Branch: "bench-local-no-shared"}

		res, err := Run(ctx, cfg, be)
		require.NoError(t, err)
		require.Equal(t, 12, res.Changes)
		require.Equal(t, 12, res.Landed, "errors: %v", res.Errors)
		require.Zero(t, res.Failed, "errors: %v", res.Errors)
		require.Greater(t, res.DurationSeconds, 0.0)
	})

	t.Run("shared changes conflict", func(t *testing.T) {
		t.Parallel()

		be := localBenchBackend(t, ctx, addr, storage, relPath, gitalySSH, git)
		cfg := Config{Agents: 4, ChangesPerAgent: 3, Mode: ModeLand, Seed: 1, Branch: "bench-local-shared", ConflictRate: 1}

		res, err := Run(ctx, cfg, be)
		require.NoError(t, err)
		require.Equal(t, 12, res.Changes)
		// Every change is shared, so every land conflicts with the tip: the
		// first lands and the other eleven fail on the rebase conflict.
		require.Equal(t, 1, res.Landed)
		require.Equal(t, 11, res.Failed, "errors: %v", res.Errors)
		require.Equal(t, 11, res.Conflicts, "errors: %v", res.Errors)
	})

	t.Run("a used branch is refused", func(t *testing.T) {
		t.Parallel()

		be := localBenchBackend(t, ctx, addr, storage, relPath, gitalySSH, git)
		cfg := Config{Agents: 2, ChangesPerAgent: 2, Mode: ModeLand, Seed: 1, Branch: "bench-local-used"}

		res, err := Run(ctx, cfg, be)
		require.NoError(t, err)
		require.Equal(t, 4, res.Landed, "errors: %v", res.Errors)

		_, err = Run(ctx, cfg, be)
		require.ErrorIs(t, err, errBranchUsed)
	})
}
