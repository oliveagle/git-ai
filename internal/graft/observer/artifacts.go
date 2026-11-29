package observer

import (
	"errors"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/feder-cr/git-ai/internal/graft/corestore"
)

// handleArtifacts serves a published artifact over HTTP: the tar archive a
// PublishScratch uploaded under artifacts/<repository>/<commit>.tar. It is
// the artifact site of the deployment: the key a publish returns is a URL of
// this handler (doc/graft/PLAN17.md). The handler reads only, and only the
// artifacts namespace of the object store.
func (o *Observer) handleArtifacts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "only GET is allowed", http.StatusMethodNotAllowed)
		return
	}
	if o.blobs == nil {
		http.NotFound(w, r)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if !safeArtifactKey(key) {
		http.NotFound(w, r)
		return
	}

	reader, err := o.blobs.Get(r.Context(), key)
	if err != nil {
		if errors.Is(err, corestore.ErrBlobNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "the artifact could not be read", http.StatusInternalServerError)
		return
	}
	defer reader.Close()

	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", `attachment; filename="`+path.Base(key)+`"`)
	if _, err := io.Copy(w, reader); err != nil {
		// The connection is gone; there is nothing left to say.
		return
	}
}

// handleArtifactsList answers with the published artifacts of the object
// store: their keys and sizes, ascending by key. An observer without an
// object store answers with an empty list.
func (o *Observer) handleArtifactsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "only GET is allowed", http.StatusMethodNotAllowed)
		return
	}
	artifacts := []map[string]any{}
	if o.blobs == nil {
		writeJSON(w, http.StatusOK, map[string]any{"artifacts": artifacts})
		return
	}
	err := o.blobs.List(r.Context(), "artifacts/", func(info corestore.BlobInfo) error {
		artifacts = append(artifacts, map[string]any{"key": info.Key, "size": info.Size})
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the artifacts could not be listed"})
		return
	}
	sort.Slice(artifacts, func(i, j int) bool {
		return artifacts[i]["key"].(string) < artifacts[j]["key"].(string)
	})
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": artifacts})
}

// safeArtifactKey reports whether key is a key of the artifacts namespace in
// its canonical form: it starts with artifacts/, and no segment after it is
// empty, "." or "..", so a URL path can never reach outside the namespace.
func safeArtifactKey(key string) bool {
	parts := strings.Split(key, "/")
	if len(parts) < 2 || parts[0] != "artifacts" {
		return false
	}
	for _, part := range parts[1:] {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
