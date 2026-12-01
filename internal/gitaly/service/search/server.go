// Package search implements the SearchService, one of the Graft extensions
// that move Gitaly toward the design of an agent-scale, server-centric VCS.
// See doc/graft/PLAN5.md.
package search

import (
	"github.com/feder-cr/git-ai/internal/gitaly/service"
	"github.com/feder-cr/git-ai/proto/go/gitalypb"
)

type server struct {
	gitalypb.UnimplementedSearchServiceServer
	deps *service.Dependencies
	// results is an in-memory cache of complete search results. git grep is
	// deterministic for a commit and an option set, so a complete result is
	// never stale; a miss simply recomputes it.
	results *searchCache
}

// NewServer creates a new instance of the SearchService server.
func NewServer(deps *service.Dependencies) gitalypb.SearchServiceServer {
	return &server{deps: deps, results: newSearchCache()}
}
