package observer

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/internal/graft/corestore/blobstore"
)

// TestTheObserverServesThePublishedArtifacts checks the artifact site of the
// deployment: the tar archive a PublishScratch uploaded is served over HTTP
// at the URL its key names, and the listing shows the published artifacts.
func TestTheObserverServesThePublishedArtifacts(t *testing.T) {
	ctx := context.Background()
	bucket := "file://" + t.TempDir()
	observer, err := New(Config{
		Database: "sqlite://" + filepath.Join(t.TempDir(), "core.db"),
		Bucket:   bucket,
	})
	require.NoError(t, err)
	defer observer.Stop()

	// An artifact is in the object store, as PublishScratch leaves it.
	store, err := blobstore.Open(ctx, bucket)
	require.NoError(t, err)
	defer store.Close()
	key := "artifacts/scratch-1.git/abc123.tar"
	require.NoError(t, store.Put(ctx, key, strings.NewReader("tar-bytes")))

	server := httptest.NewServer(observer.Handler())
	defer server.Close()

	// The key is a URL of the site.
	response, err := http.Get(server.URL + "/" + key)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, "tar-bytes", string(body))

	// The listing shows it with its size.
	listing, err := http.Get(server.URL + "/api/artifacts")
	require.NoError(t, err)
	defer listing.Body.Close()
	require.Equal(t, http.StatusOK, listing.StatusCode)
	listed, err := io.ReadAll(listing.Body)
	require.NoError(t, err)
	require.Contains(t, string(listed), key)
	require.Contains(t, string(listed), "9")
}

// TestTheArtifactSiteNeverLeavesTheArtifactsNamespace checks that a path
// outside the namespace, or a missing artifact, is answered with not found,
// and that an observer without an object store has no artifacts.
func TestTheArtifactSiteNeverLeavesTheArtifactsNamespace(t *testing.T) {
	observer, err := New(Config{
		Database: "sqlite://" + filepath.Join(t.TempDir(), "core.db"),
	})
	require.NoError(t, err)
	defer observer.Stop()

	server := httptest.NewServer(observer.Handler())
	defer server.Close()

	for _, path := range []string{
		"/artifacts/..%2f..%2fsecret.tar",
		"/repos/7/packs/abc.tar",
		"/artifacts/scratch-1.git/missing.tar",
	} {
		response, err := http.Get(server.URL + path)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, response.StatusCode, "path %s", path)
		response.Body.Close()
	}

	// Without an object store the listing is empty, not an error.
	listing, err := http.Get(server.URL + "/api/artifacts")
	require.NoError(t, err)
	defer listing.Body.Close()
	require.Equal(t, http.StatusOK, listing.StatusCode)
	listed, err := io.ReadAll(listing.Body)
	require.NoError(t, err)
	require.Contains(t, string(listed), `"artifacts":[]`)
}
