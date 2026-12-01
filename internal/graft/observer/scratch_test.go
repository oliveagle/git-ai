package observer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/internal/graft/corestore"
	"github.com/feder-cr/git-ai/internal/graft/corestore/coretest"
	"github.com/feder-cr/git-ai/internal/graft/corestore/sqlstore"
)

// A scratch is a temporary workspace, not a repository (PLAN17). The fleet
// views of the observer — the snapshot, the counters, the nodes, the events —
// are about the formal repositories of the storage core, and a scratch must
// never appear in them as one: not as a row, not as a count, not as a node
// and not as an event.
func TestAScratchNeverEntersTheFleetViews(t *testing.T) {
	url := coretest.DatabaseURL(t, sqlstore.SQLite)
	ctx := context.Background()
	store, err := sqlstore.Open(ctx, url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	firstChangeset := func() *corestore.ChangesetInput {
		return &corestore.ChangesetInput{
			Updates:   []corestore.RefUpdate{{Name: "HEAD", Expect: corestore.ExpectValue, New: corestore.SymbolicTarget("refs/heads/main")}},
			Operation: "create",
			Actor:     "agent-1",
			NodeID:    "node-a",
		}
	}
	formal, _, err := store.RegisterRepository(ctx, corestore.RepoKey{
		Storage:      "test",
		RelativePath: "formal/app.git",
	}, "sha1", corestore.InitialState{Changeset: firstChangeset()})
	require.NoError(t, err)

	scratchName := "8f3a1d2c-8c42-4c1d-b5db-ba0ee3c77d4f"
	scratch, _, err := store.RegisterRepository(ctx, corestore.RepoKey{
		Storage:      "test",
		RelativePath: scratchName,
	}, "sha1", corestore.InitialState{
		Kind:         "scratch",
		ScratchOwner: "agent-1",
		ScratchTTL:   time.Hour,
		Changeset:    firstChangeset(),
	})
	require.NoError(t, err)

	// A scratch is a kind of repository; it reports its applied sequence
	// just like any other. The node report must not make it a fleet node.
	require.NoError(t, store.ReportApplied(ctx, scratch.ID, "node-a", 1))
	require.NoError(t, store.ReportApplied(ctx, formal.ID, "node-a", 1))

	observer, err := New(Config{Database: url})
	require.NoError(t, err)
	t.Cleanup(func() { _ = observer.Stop() })

	require.NoError(t, observer.Start(ctx))
	require.NoError(t, observer.Poll(ctx))

	snapshot := observer.Snapshot()

	require.Len(t, snapshot.Repos, 1, "the fleet view holds the scratch")
	require.Equal(t, "formal/app.git", snapshot.Repos[0].Path)
	require.Equal(t, formal.ID, snapshot.Repos[0].ID)
	require.Equal(t, 1, snapshot.Stats.Repos)

	// The pack bytes of the scratch are not the bytes written of the fleet.
	require.NotContains(t, scratchPaths(snapshot), scratchName)

	// A node holds the formal repositories only: the node report of the
	// scratch must not make it a second repository on that node.
	require.Len(t, snapshot.Nodes, 1)
	require.Equal(t, "node-a", snapshot.Nodes[0].ID)
	require.Equal(t, 1, snapshot.Nodes[0].Repos, "the node counts the scratch as a repository")

	// No event of the fleet may name the scratch.
	for _, event := range snapshot.Events {
		if event.Repo != nil {
			require.NotEqual(t, scratchName, *event.Repo, "a fleet event names the scratch")
		}
	}
	for _, event := range observer.Hub().All() {
		if event.Repo != nil {
			require.NotEqual(t, scratchName, *event.Repo, "a fleet event names the scratch")
		}
	}

	// The scratch is still a repository of the storage core: a list of the
	// scratches in the storage core is not part of the observer.
	assertScratchListed(t, store, "test", scratchName)
}

func scratchPaths(snapshot Snapshot) []string {
	paths := make([]string, 0, len(snapshot.Repos))
	for _, repo := range snapshot.Repos {
		paths = append(paths, repo.Path)
	}
	return paths
}

func assertScratchListed(t *testing.T, store *sqlstore.Store, storage, relativePath string) {
	t.Helper()
	ctx := context.Background()
	scratches, err := store.ListScratches(ctx, storage)
	require.NoError(t, err)
	require.Len(t, scratches, 1)
	require.Equal(t, relativePath, scratches[0].Key.RelativePath)
}

// The scratch is not a repository of the fleet, but the fleet event stream
// must carry nothing about it: not a created event, not a changeset event,
// not a node event. This is the same guarantee as the snapshot, in the
// surface that a client sees as a stream.
func TestAScratchNeverEntersTheFleetEventStream(t *testing.T) {
	url := coretest.DatabaseURL(t, sqlstore.SQLite)
	ctx := context.Background()
	store, err := sqlstore.Open(ctx, url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	_, _, err = store.RegisterRepository(ctx, corestore.RepoKey{
		Storage:      "test",
		RelativePath: "formal/app.git",
	}, "sha1", corestore.InitialState{
		Changeset: &corestore.ChangesetInput{
			Updates:   []corestore.RefUpdate{{Name: "HEAD", Expect: corestore.ExpectValue, New: corestore.SymbolicTarget("refs/heads/main")}},
			Operation: "create",
			Actor:     "agent-1",
			NodeID:    "node-a",
		},
	})
	require.NoError(t, err)

	scratchName := "8f3a1d2c-8c42-4c1d-b5db-ba0ee3c77d4f"
	_, _, err = store.RegisterRepository(ctx, corestore.RepoKey{
		Storage:      "test",
		RelativePath: scratchName,
	}, "sha1", corestore.InitialState{
		Kind:         "scratch",
		ScratchOwner: "agent-1",
		ScratchTTL:   time.Hour,
		Changeset: &corestore.ChangesetInput{
			Updates:   []corestore.RefUpdate{{Name: "HEAD", Expect: corestore.ExpectValue, New: corestore.SymbolicTarget("refs/heads/main")}},
			Operation: "create_scratch",
			Actor:     "agent-1",
			NodeID:    "node-a",
		},
	})
	require.NoError(t, err)

	observer, err := New(Config{Database: url})
	require.NoError(t, err)
	t.Cleanup(func() { _ = observer.Stop() })

	require.NoError(t, observer.Start(ctx))

	// The baseline of the observer publishes the events of the fleet: the
	// creation of the formal repository, its first changeset. The scratch
	// is born with a first changeset of its own — none of it may be an
	// event of the fleet.
	for _, event := range observer.Hub().All() {
		if event.Repo != nil {
			require.NotEqual(t, scratchName, *event.Repo, "a fleet event names the scratch")
		}
		require.NotContains(t, event.Kind, "scratch")
	}
}
