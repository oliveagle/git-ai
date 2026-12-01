package e2e

import (
	"archive/tar"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestScratchWithTheCLI runs the whole scratch life with the real graft
// binary against a real server in authoritative mode (doc/graft/PLAN17.md):
// the operator creates a scratch (a bare UUID name, an expiry), an
// agent clones it and lands a change on it, the operator lists it, exports
// its tar archive, publishes it to the object store and promotes it to a
// formal repository, and the scratch listing no longer shows it.
func TestScratchWithTheCLI(t *testing.T) {
	t.Parallel()

	n := newRealNode(t)
	n.start(t)
	bin := buildGraftCLI(t)

	base := append(os.Environ(),
		"GRAFT_ADDRESS="+n.clientCfg.SocketPath,
		"GRAFT_STORAGE="+n.cfg.Storages[0].Name,
		"GRAFT_USER="+workerName(0),
		"GRAFT_AUTHOR="+workerName(0)+" <"+workerName(0)+"@example.com>",
	)
	operator := append(append([]string{}, base...), "GRAFT_TOKEN="+sharedTestToken)
	agent := append(append([]string{}, base...), "GRAFT_AGENT_KEY="+n.tokens[workerName(0)])

	// An agent may create a scratch (the one creation it may do),
	// and the initial commit is made through the operations policy.
	agentOut := runGraft(t, bin, agent, "scratch", "create", "--ttl", "1h", "--json")
	var agentCreated struct {
		Scratch       string `json:"scratch"`
		DefaultBranch string `json:"default_branch"`
		InitialCommit string `json:"initial_commit"`
		Owner         string `json:"owner"`
		ExpiresAt     string `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal([]byte(agentOut), &agentCreated))
	require.NotEmpty(t, agentCreated.Scratch)
	require.Equal(t, "main", agentCreated.DefaultBranch)
	require.NotEmpty(t, agentCreated.InitialCommit)
	require.Equal(t, workerName(0), agentCreated.Owner, "the caller's identity is recorded")
	require.NotEmpty(t, agentCreated.ExpiresAt)
	rel := agentCreated.Scratch
	require.NotContains(t, rel, ".git", "the scratch name is a bare UUID, never a .git name")

	// The agent clones the scratch and lands a change on it.
	dir := filepath.Join(t.TempDir(), "scratch")
	runGraft(t, bin, agent, "clone", n.clientCfg.SocketPath, rel, dir, "--branch", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tool.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755))
	runGraft(t, bin, agent, "commit", "-C", dir, "-m", "Add tool", "--land", "main")

	landed, err := n.agent(t, rel).ResolveRevision(n.ctx, "main")
	require.NoError(t, err)
	require.NotEqual(t, agentCreated.InitialCommit, landed)

	// The scratch is listed with its expiry, and the operator sees it.
	listOut := runGraft(t, bin, operator, "scratch", "list", "--json")
	require.Contains(t, listOut, rel)
	require.Contains(t, listOut, workerName(0))

	// The operator exports the tar archive of the default branch.
	tarPath := filepath.Join(t.TempDir(), "tool.tar")
	runGraft(t, bin, operator, "scratch", "export", rel, "-o", tarPath)
	assertTarContains(t, tarPath, "tool.sh", "README.md")

	// The operator publishes the archive to the object store of the storage
	// core and gets a key that names the scratch and the commit.
	pubOut := runGraft(t, bin, operator, "scratch", "publish", rel, "--json")
	var published struct {
		Key    string `json:"key"`
		Commit string `json:"commit"`
	}
	require.NoError(t, json.Unmarshal([]byte(pubOut), &published))
	require.Contains(t, published.Key, "artifacts/"+rel+"/"+landed+".tar", "the key names the scratch and the commit")
	require.Equal(t, landed, published.Commit)

	// The operator promotes the scratch: it leaves the scratch listing,
	// takes the attributes of a formal repository, and is wired to CI:
	// the pipeline file is landed on the branch HEAD points to.
	promoteOut := runGraft(t, bin, operator, "scratch", "promote", rel, "--json")
	var promoted struct {
		Scratch                string `json:"scratch"`
		Promoted               string `json:"promoted"`
		PipelineFile           string `json:"pipeline_file"`
		PipelineBranch         string `json:"pipeline_branch"`
		PipelineCommit         string `json:"pipeline_commit"`
		PipelineAlreadyPresent bool   `json:"pipeline_already_present"`
	}
	require.NoError(t, json.Unmarshal([]byte(promoteOut), &promoted))
	require.Equal(t, rel, promoted.Scratch)
	require.Equal(t, "true", promoted.Promoted)
	require.Equal(t, ".woodpecker.yaml", promoted.PipelineFile)
	require.False(t, promoted.PipelineAlreadyPresent, "the pipeline file is landed, not kept")
	require.Equal(t, "main", promoted.PipelineBranch)
	require.NotEmpty(t, promoted.PipelineCommit)

	listOut = runGraft(t, bin, operator, "scratch", "list", "--json")
	require.NotContains(t, listOut, rel)

	// The branch the agent landed is still served, now one commit on top of
	// that landing: the pipeline file.
	main, err := n.agent(t, rel).ResolveRevision(n.ctx, "main")
	require.NoError(t, err)
	require.Equal(t, promoted.PipelineCommit, main, "the pipeline file was landed on the branch")
	require.NotEqual(t, landed, main, "the pipeline file is on top of the agent's landing")

	// The repository carries its own pipeline file.
	ref, err := n.agent(t, rel).ReadFile(n.ctx, "main", ".woodpecker.yaml")
	require.NoError(t, err, "the promoted repository carries its pipeline file")
	require.Contains(t, string(ref), "GRAFT_REPO: "+rel)
	require.Contains(t, string(ref), "graft clone")

	// The pipeline materializes the build from graft and publishes the
	// checkpoint from the tested workspace: the build step fails closed
	// until the operator inserts the real steps, and the checkpoint never
	// passes --repo, so the whole-tree check of graft green set runs.
	var greenSetLine string
	for _, line := range strings.Split(string(ref), "\n") {
		if strings.Contains(line, "graft green set") {
			greenSetLine = line
		}
	}
	require.NotEmpty(t, greenSetLine, "the pipeline publishes the checkpoint")
	require.NotContains(t, greenSetLine, "--repo", "the checkpoint runs inside the tested workspace")
	require.Contains(t, string(ref), "exit 1", "the build step fails closed")

	n.requireServed(t, rel, map[string]string{"main": main})
}

// assertTarContains reads the tar archive at path and checks that every name
// is present among its entries.
func assertTarContains(t *testing.T, path string, names ...string) {
	t.Helper()

	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()

	r := tar.NewReader(f)
	found := make(map[string]bool, len(names))
	for {
		hdr, err := r.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		found[hdr.Name] = true
	}
	for _, name := range names {
		require.True(t, found[name], "the archive must contain %q", name)
	}
}

// TestScratchSweepArchivesTheExpired runs the whole sweep with the real
// binary: a scratch created with a short TTL is past its expiry
// once the TTL passes, the operator sweeps it, and it is archived through the
// archive lifecycle — it leaves the scratch listing, its row stays, and it
// waits for the archive purge (doc/graft/PLAN17.md, the sweep).
func TestScratchSweepArchivesTheExpired(t *testing.T) {
	t.Parallel()

	n := newRealNode(t)
	n.start(t)
	bin := buildGraftCLI(t)

	base := append(os.Environ(),
		"GRAFT_ADDRESS="+n.clientCfg.SocketPath,
		"GRAFT_STORAGE="+n.cfg.Storages[0].Name,
		"GRAFT_USER="+workerName(0),
		"GRAFT_AUTHOR="+workerName(0)+" <"+workerName(0)+"@example.com>",
	)
	operator := append(append([]string{}, base...), "GRAFT_TOKEN="+sharedTestToken)

	// A scratch that lives two seconds.
	out := runGraft(t, bin, operator, "scratch", "create", "--ttl", "2s", "--json")
	var created struct {
		Scratch   string `json:"scratch"`
		ExpiresAt string `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	rel := created.Scratch
	require.NotEmpty(t, rel)
	require.NotContains(t, rel, ".git", "the scratch name is a bare UUID, never a .git name")

	// Wait for the expiry to pass, then sweep.
	expiresAt, err := time.Parse(time.RFC3339, created.ExpiresAt)
	require.NoError(t, err)
	time.Sleep(time.Until(expiresAt) + 500*time.Millisecond)

	sweepOut := runGraft(t, bin, operator, "scratch", "sweep", "--json")
	var swept struct {
		Scratches int `json:"scratches"`
		Expired   int `json:"expired"`
		Archived  int `json:"archived"`
	}
	require.NoError(t, json.Unmarshal([]byte(sweepOut), &swept))
	require.Equal(t, 1, swept.Scratches)
	require.Equal(t, 1, swept.Expired)
	require.Equal(t, 1, swept.Archived)

	// The sweep archived it: the scratch listing no longer shows it, and the
	// row stays, archived, until the archive lifecycle purges it.
	listOut := runGraft(t, bin, operator, "scratch", "list", "--json")
	require.NotContains(t, listOut, rel)

	state, err := n.operator(t, rel).StorageState(n.ctx)
	require.NoError(t, err)
	require.True(t, state.Archived, "the swept scratch is archived, not deleted")
}

// TestScratchWithTwoAgents runs a scratch with two agents on it (doc/graft/PLAN17.md):
// the owner creates the scratch, a first agent lands its first change on it,
// the owner — the second agent — lands its own change on top. The scratch
// is a temporary workspace, not a repository with a single owner: an agent
// does not need to have created it to work on it.
func TestScratchWithTwoAgents(t *testing.T) {
	t.Parallel()

	n := newRealNodeWithWorkers(t, 2)
	n.start(t)
	bin := buildGraftCLI(t)

	baseWith := func(i int) []string {
		return append(os.Environ(),
			"GRAFT_ADDRESS="+n.clientCfg.SocketPath,
			"GRAFT_STORAGE="+n.cfg.Storages[0].Name,
			"GRAFT_USER="+workerName(i),
			"GRAFT_AUTHOR="+workerName(i)+" <"+workerName(i)+"@example.com>",
			"GRAFT_AGENT_KEY="+n.tokens[workerName(i)],
		)
	}
	agent0 := baseWith(0)
	agent1 := baseWith(1)

	// The owner creates the scratch.
	createOut := runGraft(t, bin, agent1, "scratch", "create", "--ttl", "1h", "--json")
	var created struct {
		Scratch       string `json:"scratch"`
		DefaultBranch string `json:"default_branch"`
		InitialCommit string `json:"initial_commit"`
		Owner         string `json:"owner"`
		ExpiresAt     string `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal([]byte(createOut), &created))
	require.NotEmpty(t, created.Scratch)
	require.Equal(t, "main", created.DefaultBranch)
	require.Equal(t, workerName(1), created.Owner, "the caller's identity is recorded")
	rel := created.Scratch

	// The first agent lands a change on the scratch.
	dir0 := filepath.Join(t.TempDir(), "scratch-0")
	runGraft(t, bin, agent0, "clone", n.clientCfg.SocketPath, rel, dir0, "--branch", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir0, "tool.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755))
	runGraft(t, bin, agent0, "commit", "-C", dir0, "-m", "Add tool", "--land", "main")

	landed0, err := n.agentFor(t, rel, 0).ResolveRevision(n.ctx, "main")
	require.NoError(t, err)
	require.NotEqual(t, created.InitialCommit, landed0)

	// The owner — the second agent — lands its own change on top. It clones
	// after the first land, so the change it lands is on top of the first.
	dir1 := filepath.Join(t.TempDir(), "scratch-1")
	runGraft(t, bin, agent1, "clone", n.clientCfg.SocketPath, rel, dir1, "--branch", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir1, "notes.md"), []byte("# notes\n\nlanded by the owner\n"), 0o644))
	runGraft(t, bin, agent1, "commit", "-C", dir1, "-m", "Add notes", "--land", "main")

	landed1, err := n.agentFor(t, rel, 1).ResolveRevision(n.ctx, "main")
	require.NoError(t, err)
	require.NotEqual(t, landed0, landed1, "the second agent landed a change on the scratch")

	// The export of the scratch carries both changes.
	tarPath := filepath.Join(t.TempDir(), "tool.tar")
	operator := append(os.Environ(),
		"GRAFT_ADDRESS="+n.clientCfg.SocketPath,
		"GRAFT_STORAGE="+n.cfg.Storages[0].Name,
		"GRAFT_USER="+workerName(1),
		"GRAFT_AUTHOR="+workerName(1)+" <"+workerName(1)+"@example.com>",
		"GRAFT_TOKEN="+sharedTestToken,
	)
	runGraft(t, bin, operator, "scratch", "export", rel, "-o", tarPath)
	assertTarContains(t, tarPath, "tool.sh", "notes.md")

	// The scratch is still listed, still owned by the creator — the second
	// agent's land did not take it out of the scratch lifecycle.
	listOut := runGraft(t, bin, operator, "scratch", "list", "--json")
	require.Contains(t, listOut, rel)
	require.Contains(t, listOut, workerName(1))

	// And the server serves the branch with the second landing.
	n.requireServed(t, rel, map[string]string{"main": landed1})
}
