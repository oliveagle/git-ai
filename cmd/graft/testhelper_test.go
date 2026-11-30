package main

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/internal/featureflag"
	"github.com/feder-cr/git-ai/internal/git"
	"github.com/feder-cr/git-ai/internal/git/gittest"
	"github.com/feder-cr/git-ai/internal/gitaly/config"
	"github.com/feder-cr/git-ai/internal/gitaly/service/setup"
	"github.com/feder-cr/git-ai/internal/testhelper"
	"github.com/feder-cr/git-ai/internal/testhelper/testcfg"
	"github.com/feder-cr/git-ai/internal/testhelper/testserver"
)

func TestMain(m *testing.M) {
	// A Graft server refuses anonymous callers, so the CLI tests present the
	// shared token of the test server (doc/graft/PLAN14.md). A call with -token
	// or -agent-key names another credential and takes precedence.
	if err := os.Setenv("GRAFT_TOKEN", sharedTestToken); err != nil {
		panic(err)
	}
	testhelper.Run(m)
}

// missingOID is a well-formed object ID that does not exist in test repositories.
// missingOID is built from the hex pattern, cut to the length of the object
// hash the run uses.
var missingOID = strings.Repeat("0123456789abcdef", 4)[:gittest.DefaultObjectHash.EncodedLen()]

// sharedTestToken is the auth.token of the test server. A Graft server refuses
// anonymous callers, so the CLI runs with it through GRAFT_TOKEN
// (doc/graft/PLAN14.md).
const sharedTestToken = testcfg.SharedToken

// serverEnv is a real Gitaly server with every service registered and one
// empty repository on it.
type serverEnv struct {
	ctx      context.Context
	cfg      config.Cfg
	addr     string
	storage  string
	relPath  string
	repoPath string
}

func startServer(t *testing.T, configure ...func(*config.Cfg)) serverEnv {
	t.Helper()

	// The test context marks feature flags as explicit, so every flag a server
	// checks must be set. GPGSigning is checked by UserCommitFiles.
	ctx := featureflag.OutgoingCtxWithFeatureFlag(testhelper.Context(t), featureflag.GPGSigning, false)
	cfg := testcfg.Build(t)
	// The CLI targets standalone servers, which fill in the acting user of writes
	// from the request identity.
	cfg.Graft.Standalone = true
	for _, c := range configure {
		c(&cfg)
	}
	testcfg.RequireCredential(&cfg)
	testcfg.BuildGitalySSH(t, cfg)
	testcfg.BuildGitalyHooks(t, cfg)

	addr := testserver.RunGitalyServer(t, cfg, setup.RegisterAll)
	cfg.SocketPath = addr

	// Only the setup call carries gitaly-servers metadata. The CLI calls may
	// authenticate as agents, which may not send it.
	setupCtx := testhelper.MergeOutgoingMetadata(ctx, testcfg.GitalyServersMetadataFromCfg(t, cfg))
	repoProto, repoPath := gittest.CreateRepository(t, setupCtx, cfg)

	return serverEnv{
		ctx:      ctx,
		cfg:      cfg,
		addr:     addr,
		storage:  cfg.Storages[0].Name,
		relPath:  repoProto.GetRelativePath(),
		repoPath: repoPath,
	}
}

// backend connects a new backend to the test repository.
func (e serverEnv) backend(t *testing.T) *sdkBackend {
	t.Helper()

	b, err := openSDKBackend(e.ctx, target{Address: e.addr, Token: sharedTestToken, Storage: e.storage, Repo: e.relPath})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// seedMain creates a root commit with exactly files on branch main.
func (e serverEnv) seedMain(t *testing.T, files map[string]string) git.ObjectID {
	t.Helper()

	return gittest.WriteCommit(t, e.cfg, e.repoPath,
		gittest.WithTree(e.writeTree(t, files)),
		gittest.WithBranch("main"),
	)
}

// writeTree writes the nested tree that holds exactly files, keyed by their
// slash-separated paths, into the repository of the environment.
func (e serverEnv) writeTree(t *testing.T, files map[string]string) git.ObjectID {
	t.Helper()

	return e.writeTreeAt(t, e.repoPath, files)
}

// writeTreeAt is writeTree, with the repository path as a parameter: several
// repositories of one server can be seeded this way.
func (e serverEnv) writeTreeAt(t *testing.T, repoPath string, files map[string]string) git.ObjectID {
	t.Helper()

	blobs := map[string]string{}
	dirs := map[string]map[string]string{}
	for path, content := range files {
		name, rest, nested := strings.Cut(path, "/")
		if !nested {
			blobs[name] = content
			continue
		}
		if dirs[name] == nil {
			dirs[name] = map[string]string{}
		}
		dirs[name][rest] = content
	}

	entries := make([]gittest.TreeEntry, 0, len(blobs)+len(dirs))
	for name, content := range blobs {
		entries = append(entries, gittest.TreeEntry{Mode: "100644", Path: name, Content: content})
	}
	for name, sub := range dirs {
		entries = append(entries, gittest.TreeEntry{Mode: "040000", Path: name, OID: e.writeTreeAt(t, repoPath, sub)})
	}

	return gittest.WriteTree(t, e.cfg, repoPath, entries)
}
