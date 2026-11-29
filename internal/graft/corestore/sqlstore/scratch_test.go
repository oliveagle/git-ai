package sqlstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/internal/graft/corestore"
	"github.com/feder-cr/git-ai/internal/graft/corestore/sqlstore"
)

// TestScratchLifecycle registers a scratch repository with an expiry and an
// owner, lists it, finds it among the expired once its expiry passed, and
// promotes it to a formal repository. A repository is born scratch or formal:
// only PromoteScratch changes the kind (doc/graft/PLAN17.md).
func TestScratchLifecycle(t *testing.T) {
	forEachDialect(t, func(t *testing.T, ctx context.Context, s *sqlstore.Store) {
		key := testKey("scratch")
		_, _, err := s.RegisterRepository(ctx, key, "sha1", corestore.InitialState{
			Kind:         "scratch",
			ScratchOwner: "agent-1",
			ScratchTTL:   time.Hour,
			Changeset: &corestore.ChangesetInput{
				Updates:   []corestore.RefUpdate{create("refs/heads/main", oid(1))},
				Operation: "create_scratch",
				Actor:     "agent-1",
				NodeID:    "node-a",
			},
		})
		require.NoError(t, err)

		// The row carries the scratch state.
		got, err := s.GetRepository(ctx, key)
		require.NoError(t, err)
		require.Equal(t, "scratch", got.Kind)
		require.Equal(t, "agent-1", got.ScratchOwner)
		require.False(t, got.ExpiresAt.IsZero(), "a scratch repository has an expiry")
		require.False(t, got.CreatedAt.IsZero())

		// It is listed, and the storage filter applies.
		scratches, err := s.ListScratches(ctx, key.Storage)
		require.NoError(t, err)
		require.Len(t, scratches, 1)
		require.Equal(t, key, scratches[0].Key)
		require.Equal(t, "scratch", scratches[0].Kind)
		other, err := s.ListScratches(ctx, "elsewhere")
		require.NoError(t, err)
		require.Empty(t, other)

		// A formal repository is not listed as a scratch one.
		formal := testKey("formal")
		register(t, ctx, s, formal)
		scratches, err = s.ListScratches(ctx, key.Storage)
		require.NoError(t, err)
		require.Len(t, scratches, 1)

		// Not expired yet, then expired once the TTL passed.
		expired, err := s.ExpiredScratches(ctx, key.Storage, got.ExpiresAt.Add(-time.Minute))
		require.NoError(t, err)
		require.Empty(t, expired)
		expired, err = s.ExpiredScratches(ctx, key.Storage, got.ExpiresAt.Add(time.Minute))
		require.NoError(t, err)
		require.Equal(t, []corestore.RepoKey{key}, expired)

		// Promote: kind flips to formal, the expiry and the owner clear.
		promoted, err := s.PromoteScratch(ctx, key)
		require.NoError(t, err)
		require.Equal(t, "formal", promoted.Kind)
		require.True(t, promoted.ExpiresAt.IsZero())
		require.Empty(t, promoted.ScratchOwner)
		require.Equal(t, got.ID, promoted.ID)

		got, err = s.GetRepository(ctx, key)
		require.NoError(t, err)
		require.Equal(t, "formal", got.Kind)
		require.True(t, got.ExpiresAt.IsZero())

		// It is no longer a scratch repository: listing and expiry are empty,
		// and promoting again is refused.
		scratches, err = s.ListScratches(ctx, key.Storage)
		require.NoError(t, err)
		require.Empty(t, scratches)
		expired, err = s.ExpiredScratches(ctx, key.Storage, time.Now().Add(24*time.Hour))
		require.NoError(t, err)
		require.Empty(t, expired)
		_, err = s.PromoteScratch(ctx, key)
		require.ErrorIs(t, err, corestore.ErrRepositoryNotScratch)

		// Promoting an unknown repository is refused.
		_, err = s.PromoteScratch(ctx, testKey("missing"))
		require.ErrorIs(t, err, corestore.ErrRepositoryNotFound)
	})
}

// TestScratchSweptLeavesTheListing checks that a swept scratch repository —
// one the sweep archived through the archive lifecycle — drops out of the
// scratch listing and of the expiry query, so a sweep never archives it again
// (doc/graft/PLAN17.md, the sweep).
func TestScratchSweptLeavesTheListing(t *testing.T) {
	forEachDialect(t, func(t *testing.T, ctx context.Context, s *sqlstore.Store) {
		key := testKey("scratch-swept")
		_, _, err := s.RegisterRepository(ctx, key, "sha1", corestore.InitialState{
			Kind:         "scratch",
			ScratchOwner: "agent-1",
			ScratchTTL:   time.Hour,
			Changeset: &corestore.ChangesetInput{
				Updates:   []corestore.RefUpdate{create("refs/heads/main", oid(1))},
				Operation: "create_scratch",
				Actor:     "agent-1",
				NodeID:    "node-a",
			},
		})
		require.NoError(t, err)

		got, err := s.GetRepository(ctx, key)
		require.NoError(t, err)
		scratches, err := s.ListScratches(ctx, key.Storage)
		require.NoError(t, err)
		require.Len(t, scratches, 1)

		// The sweep archives the expired scratch repository: the listing no
		// longer shows it, and the expiry query no longer returns it.
		_, err = s.ArchiveRepository(ctx, key, "graft-scratch-sweep")
		require.NoError(t, err)

		scratches, err = s.ListScratches(ctx, key.Storage)
		require.NoError(t, err)
		require.Empty(t, scratches, "an archived scratch is not a live scratch")
		expired, err := s.ExpiredScratches(ctx, key.Storage, got.ExpiresAt.Add(time.Minute))
		require.NoError(t, err)
		require.Empty(t, expired, "the sweep does not archive an archived scratch again")

		// The row itself stays: the archive lifecycle owns the rest.
		got, err = s.GetRepository(ctx, key)
		require.NoError(t, err)
		require.True(t, got.Archived)
		require.Equal(t, "scratch", got.Kind)
	})
}

// TestScratchDefaultTTL registers a scratch repository without a TTL and
// checks that the server default applies.
func TestScratchDefaultTTL(t *testing.T) {
	forEachDialect(t, func(t *testing.T, ctx context.Context, s *sqlstore.Store) {
		key := testKey("scratch-default-ttl")
		_, _, err := s.RegisterRepository(ctx, key, "sha1", corestore.InitialState{
			Kind:         "scratch",
			ScratchOwner: "agent-2",
		})
		require.NoError(t, err)

		got, err := s.GetRepository(ctx, key)
		require.NoError(t, err)
		require.Equal(t, "scratch", got.Kind)
		require.WithinDuration(t, got.CreatedAt.Add(corestore.DefaultScratchTTL), got.ExpiresAt, time.Minute)

		// A formal repository has no expiry.
		formal := testKey("formal-no-expiry")
		register(t, ctx, s, formal)
		got, err = s.GetRepository(ctx, formal)
		require.NoError(t, err)
		require.Equal(t, "formal", got.Kind)
		require.True(t, got.ExpiresAt.IsZero())
	})
}
