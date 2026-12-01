package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/internal/git/gittest"
	"github.com/feder-cr/git-ai/internal/testhelper"
	"github.com/feder-cr/git-ai/internal/testhelper/testcfg"
	"github.com/feder-cr/git-ai/sdk"
)

func mustParseRepositories(t *testing.T, f reposList) []string {
	t.Helper()
	got, err := parseRepositories(f)
	require.NoError(t, err)
	return got
}

func TestParseRepositoriesSplitsAndDedupes(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{"a", "b"}, mustParseRepositories(t, reposList{"a,b"}))
	require.Equal(t, []string{"a", "b"}, mustParseRepositories(t, reposList{"a", "b"}))
	// Duplicates are dropped, in the order they were given.
	require.Equal(t, []string{"a", "b", "c"}, mustParseRepositories(t, reposList{"a", "b", "a", "a,b,c"}))
	// An empty value alone yields no repository names.
	require.Empty(t, mustParseRepositories(t, reposList{" , "}))
}

func TestParseRepositoriesRejectsBadRepositoryNames(t *testing.T) {
	t.Parallel()
	_, err := parseRepositories(reposList{"../bad"})
	require.Error(t, err)
	_, err = parseRepositories(reposList{"a", "bad/../../bad"})
	require.Error(t, err)
}

func TestWriteSearchJSONCarriesTheRepository(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	err := writeSearchJSON(&out, "front", []sdk.SearchMatch{
		{Path: "a.go", Line: 2, Text: "x"},
		{Path: "b.go", Line: 1, Text: "y", After: []string{"z"}},
	})
	require.NoError(t, err)
	require.Equal(t, `{"repo":"front","path":"a.go","line":2,"text":"x","before":[],"after":[]}`+"\n"+
		`{"repo":"front","path":"b.go","line":1,"text":"y","before":[],"after":["z"]}`+"\n", out.String())

	// Without a repository the object is exactly what a single-repo search prints.
	var out2 bytes.Buffer
	err = writeSearchJSON(&out2, "", []sdk.SearchMatch{{Path: "a.go", Line: 2, Text: "x"}})
	require.NoError(t, err)
	require.Equal(t, `{"path":"a.go","line":2,"text":"x","before":[],"after":[]}`+"\n", out2.String())
}

func TestWriteSearchTextPrefixesTheRepository(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	err := writeSearchText(&out, "front", []sdk.SearchMatch{
		{Path: "src/a.go", Line: 3, Text: "hit"},
		{Path: "src/a.go", Line: 9, Text: "hit2", Before: []string{"x"}},
		{Path: "src/b.go", Line: 1, Text: "hit3"},
	}, true)
	require.NoError(t, err)
	require.Equal(t, "front/src/a.go:3:hit\n"+
		"--\n"+
		"front/src/a.go-8-x\n"+
		"front/src/a.go:9:hit2\n"+
		"--\n"+
		"front/src/b.go:1:hit3\n", out.String())
}

func TestSearchNamedRepositories(t *testing.T) {
	env := startServer(t)
	env.seedMain(t, map[string]string{
		"a.txt":   "needle in repo one\n",
		"b/c.txt": "needle in nested file\n",
	})
	repo2, _ := secondRepo(t, env, "b.txt", "needle in repo two\n")

	// The flag takes comma-separated and repeated values; the revision is --rev
	// because there is no workspace here.
	code, stdout, stderr := runCLI(t, "search", "needle",
		"--repos", env.relPath+","+repo2, "--rev", "main",
		"-address", env.addr, "-storage", env.storage)
	require.Equal(t, exitOK, code, stderr)
	require.Contains(t, stdout, env.relPath+"/a.txt:1:needle in repo one")
	require.Contains(t, stdout, env.relPath+"/b/c.txt:1:needle in nested file")
	require.Contains(t, stdout, repo2+"/b.txt:1:needle in repo two")

	// A JSON search carries the repository on every object.
	code, stdout, stderr = runCLI(t, "search", "needle",
		"--repos", repo2, "--rev", "main", "--json",
		"-address", env.addr, "-storage", env.storage)
	require.Equal(t, exitOK, code, stderr)
	var got []map[string]any
	for _, line := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m), line)
		got = append(got, m)
	}
	require.Len(t, got, 1)
	require.Equal(t, repo2, got[0]["repo"])
	require.Equal(t, "b.txt", got[0]["path"])
	require.Equal(t, "needle in repo two", got[0]["text"])
}

func TestSearchNamedRepositoriesFromWorkspace(t *testing.T) {
	env := startServer(t)
	env.seedMain(t, map[string]string{"a.txt": "needle in repo one\n"})
	repo2, _ := secondRepo(t, env, "b.txt", "needle in repo two\n")

	dir := filepath.Join(t.TempDir(), "ws")
	code, _, stderr := runCLI(t, "clone", "-storage", env.storage, env.addr, env.relPath, dir)
	require.Equal(t, exitOK, code, stderr)

	// Inside a workspace the server and the default revision come from the
	// workspace; the repositories come from the flag, not from the workspace.
	code, stdout, stderr := runCLI(t, "search", "needle", "--repos", repo2, "-C", dir)
	require.Equal(t, exitOK, code, stderr)
	require.NotContains(t, stdout, env.relPath)
	require.Contains(t, stdout, repo2+"/b.txt:1:needle in repo two")
}

func TestSearchNamedRepositoriesReportsAFailedRepository(t *testing.T) {
	env := startServer(t)
	env.seedMain(t, map[string]string{"a.txt": "needle in repo one\n"})

	code, stdout, stderr := runCLI(t, "search", "needle",
		"--repos", env.relPath, "--repos", "missing-repo",
		"--rev", "main", "-address", env.addr, "-storage", env.storage)
	// The matches of the repository that answered are printed; the failed one
	// is reported on the stderr and the call fails.
	require.Equal(t, exitError, code)
	require.Contains(t, stderr, "missing-repo")
	require.Contains(t, stdout, env.relPath+"/a.txt:1:needle in repo one")
	require.NotContains(t, stdout, "missing-repo")
}

func TestSearchNamedRepositoriesRequiresAddressAndRev(t *testing.T) {
	// Outside a workspace there is no server to default from.
	code, _, stderr := runCLI(t, "search", "needle", "--repos", "front")
	require.Equal(t, exitUsage, code)
	require.Contains(t, stderr, "no server address")

	// And there is no branch to default the revision from.
	code, _, stderr = runCLI(t, "search", "needle", "--repos", "front", "-address", "tcp://127.0.0.1:1")
	require.Equal(t, exitUsage, code)
	require.Contains(t, stderr, "needs --rev")
}

func TestSearchNamedRepositoriesRejectsBadNames(t *testing.T) {
	code, _, stderr := runCLI(t, "search", "needle", "--repos", "../bad")
	require.Equal(t, exitUsage, code)
	require.Contains(t, stderr, "--repos")

	code, _, stderr = runCLI(t, "search", "needle", "--repos", " , ")
	require.Equal(t, exitUsage, code)
	require.Contains(t, stderr, "--repos")
}

// secondRepo creates a repository of the same storage as the environment,
// with one file seeded on branch main. It returns the relative path of the
// repository and its absolute path.
func secondRepo(t *testing.T, env serverEnv, path, content string) (string, string) {
	t.Helper()

	setupCtx := testhelper.MergeOutgoingMetadata(env.ctx, testcfg.GitalyServersMetadataFromCfg(t, env.cfg))
	repoProto, repoPath := gittest.CreateRepository(t, setupCtx, env.cfg)
	gittest.WriteCommit(t, env.cfg, repoPath,
		gittest.WithTree(env.writeTreeAt(t, repoPath, map[string]string{path: content})),
		gittest.WithBranch("main"))
	return repoProto.GetRelativePath(), repoPath
}

func TestSearchNamedRepositoriesReportsACacheHit(t *testing.T) {
	env := startServer(t)
	env.seedMain(t, map[string]string{"a.txt": "needle in repo one\n"})

	// The first identical search is a miss: no cache note. The second hits
	// the server's result cache and is reported on the stderr.
	code, _, stderr := runCLI(t, "search", "needle",
		"--repos", env.relPath, "--rev", "main",
		"-address", env.addr, "-storage", env.storage)
	require.Equal(t, exitOK, code, stderr)
	require.NotContains(t, stderr, "result cache")

	code, _, stderr = runCLI(t, "search", "needle",
		"--repos", env.relPath, "--rev", "main",
		"-address", env.addr, "-storage", env.storage)
	require.Equal(t, exitOK, code, stderr)
	require.Contains(t, stderr, "result cache")
}

func TestSearchWorkspaceReportsACacheHit(t *testing.T) {
	env := startServer(t)
	env.seedMain(t, map[string]string{"a.txt": "needle in repo one\n"})

	dir := filepath.Join(t.TempDir(), "ws")
	code, _, stderr := runCLI(t, "clone", "-storage", env.storage, env.addr, env.relPath, dir)
	require.Equal(t, exitOK, code, stderr)

	// The first identical search inside a workspace is a miss. The second
	// hits the server's result cache and is reported on the stderr.
	code, _, stderr = runCLI(t, "search", "needle", "-C", dir)
	require.Equal(t, exitOK, code, stderr)
	require.NotContains(t, stderr, "result cache")

	code, _, stderr = runCLI(t, "search", "needle", "-C", dir)
	require.Equal(t, exitOK, code, stderr)
	require.Contains(t, stderr, "result cache")
}
