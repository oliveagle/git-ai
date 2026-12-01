package corestore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPutArtifactWritesOnlyTheArtifactsNamespace checks the one other writer
// of the bucket, after UploadPack (doc/graft/PLAN7.md, RULE 26): a published
// artifact is stored under the artifacts/ namespace, and a key outside it is
// refused before any Put — an artifact can never sit under a repository's
// prefix nor parse as a pack key.
func TestPutArtifactWritesOnlyTheArtifactsNamespace(t *testing.T) {
	t.Parallel()

	blobs := &fakeBlobs{}
	core := uploadCore(blobs, time.Hour, 5*time.Minute)

	err := core.PutArtifact(context.Background(), "artifacts/scratch-1.git/abc123.tar", strings.NewReader("tar"))
	require.NoError(t, err)
	require.Equal(t, []string{"artifacts/scratch-1.git/abc123.tar"}, blobs.puts)

	for _, key := range []string{
		"repos/7/packs/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.pack",
		"artifacts", // no trailing slash: outside the namespace
		"scratch.tar",
		"",
	} {
		blobs.puts = nil
		err := core.PutArtifact(context.Background(), key, strings.NewReader("tar"))
		require.Error(t, err, "a key outside the artifacts/ namespace is refused: %q", key)
		require.Empty(t, blobs.puts, "no Put runs for %q", key)
	}
}

// TestPutArtifactRequiresAStore checks that a nil storage core (or one without
// an object store) refuses to publish an artifact, like the service's guard.
func TestPutArtifactRequiresAStore(t *testing.T) {
	t.Parallel()

	require.Error(t, (*Core)(nil).PutArtifact(context.Background(), "artifacts/a.tar", strings.NewReader("tar")))
	require.Error(t, (&Core{Mode: ModeAuthoritative}).PutArtifact(context.Background(), "artifacts/a.tar", strings.NewReader("tar")))
}
