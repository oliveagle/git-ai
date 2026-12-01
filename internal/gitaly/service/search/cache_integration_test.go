package search

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/feder-cr/git-ai/internal/gitaly/config"
	"github.com/feder-cr/git-ai/internal/gitaly/service"
	"github.com/feder-cr/git-ai/internal/gitaly/service/repository"
	"github.com/feder-cr/git-ai/internal/grpc/client"
	"github.com/feder-cr/git-ai/internal/testhelper"
	"github.com/feder-cr/git-ai/internal/testhelper/testcfg"
	"github.com/feder-cr/git-ai/internal/testhelper/testserver"
	"github.com/feder-cr/git-ai/proto/go/gitalypb"
)

// setupWithServer is setup with the concrete search server handed back, so the
// test can observe the cache the server replay path uses.
func setupWithServer(tb testing.TB, ctx context.Context, configure func(*config.Cfg)) (config.Cfg, gitalypb.SearchServiceClient, *server) {
	tb.Helper()

	cfg := testcfg.Build(tb)
	if configure != nil {
		configure(&cfg)
	}

	var got *server
	addr := testserver.RunGitalyServer(tb, cfg, func(srv *grpc.Server, deps *service.Dependencies) {
		s := NewServer(deps)
		got = s.(*server)
		gitalypb.RegisterSearchServiceServer(srv, s)
		gitalypb.RegisterRepositoryServiceServer(srv, repository.NewServer(deps))
	})
	cfg.SocketPath = addr

	conn, err := client.New(ctx, addr)
	require.NoError(tb, err)
	tb.Cleanup(func() { conn.Close() })

	return cfg, gitalypb.NewSearchServiceClient(conn), got
}

func TestSearchCacheServesCompleteResults(t *testing.T) {
	t.Parallel()

	ctx := testhelper.Context(t)
	cfg, client, srv := setupWithServer(t, ctx, nil)
	repo, _, commitID := createSearchRepo(t, ctx, cfg, searchFixture)
	req := &gitalypb.SearchCodeRequest{
		Repository: repo, Revision: []byte("main"), Query: "hello",
	}

	first, err := runSearch(t, ctx, client, req)
	require.NoError(t, err)
	require.Equal(t, commitID, first.commitID)
	require.False(t, first.truncated)
	require.Len(t, first.matches, 3)

	// The first call ran git grep and filled the cache.
	hits, misses := srv.results.cacheStats()
	require.Equal(t, 0, hits)
	require.Equal(t, 1, misses)

	// The second call is served from the cache and returns the same stream.
	second, err := runSearch(t, ctx, client, req)
	require.NoError(t, err)
	require.Equal(t, first.commitID, second.commitID)
	require.Equal(t, first.truncated, second.truncated)
	require.Equal(t, lines(first.matches), lines(second.matches))
	require.Equal(t, first.messages, second.messages)

	hits, misses = srv.results.cacheStats()
	require.Equal(t, 1, hits)
	require.Equal(t, 1, misses)

	// A different query is a different search, so it is still computed.
	_, err = runSearch(t, ctx, client, &gitalypb.SearchCodeRequest{
		Repository: repo, Revision: []byte("main"), Query: "hello", CaseSensitive: true,
	})
	require.NoError(t, err)
	hits, misses = srv.results.cacheStats()
	require.Equal(t, 1, hits)
	require.Equal(t, 2, misses)
}

func TestSearchCacheServesLimitTruncation(t *testing.T) {
	t.Parallel()

	ctx := testhelper.Context(t)
	cfg, client, srv := setupWithServer(t, ctx, nil)
	repo, _, _ := createSearchRepo(t, ctx, cfg, searchFixture)
	req := &gitalypb.SearchCodeRequest{
		Repository: repo, Revision: []byte("main"), Query: "hello", MaxResults: 2,
	}

	first, err := runSearch(t, ctx, client, req)
	require.NoError(t, err)
	require.True(t, first.truncated)
	require.Len(t, first.matches, 2)

	second, err := runSearch(t, ctx, client, req)
	require.NoError(t, err)
	require.Equal(t, first.truncated, second.truncated)
	require.Equal(t, lines(first.matches), lines(second.matches))

	hits, _ := srv.results.cacheStats()
	require.Equal(t, 1, hits)
}

func TestSearchCacheCachesNoMatchResults(t *testing.T) {
	t.Parallel()

	ctx := testhelper.Context(t)
	cfg, client, srv := setupWithServer(t, ctx, nil)
	repo, _, commitID := createSearchRepo(t, ctx, cfg, searchFixture)

	// The query matches nothing: git grep exits with 1, and the stream holds
	// one message with the commit ID and no matches.
	for i := 0; i < 2; i++ {
		result, err := runSearch(t, ctx, client, &gitalypb.SearchCodeRequest{
			Repository: repo, Revision: []byte("main"), Query: "zzzz-not-found",
		})
		require.NoError(t, err)
		require.Empty(t, result.matches)
		require.False(t, result.truncated)
		require.Equal(t, commitID, result.commitID)
	}

	hits, misses := srv.results.cacheStats()
	require.Equal(t, 1, hits)
	require.Equal(t, 1, misses)
}

func TestSearchCacheDoesNotCacheTimeCutResults(t *testing.T) {
	t.Parallel()

	ctx := testhelper.Context(t)
	cfg, client, srv := setupWithServer(t, ctx, func(c *config.Cfg) {
		c.Graft.Search.Timeout = "1ns"
	})
	repo, _, _ := createSearchRepo(t, ctx, cfg, searchFixture)

	// The time budget is spent before git grep produces anything: a partial
	// result with the truncated flag. It must not be cached, or the second
	// call would replay a short result as if it were complete.
	for i := 0; i < 2; i++ {
		result, err := runSearch(t, ctx, client, &gitalypb.SearchCodeRequest{
			Repository: repo, Revision: []byte("main"), Query: "hello",
		})
		require.NoError(t, err)
		require.True(t, result.truncated)
	}

	hits, misses := srv.results.cacheStats()
	require.Equal(t, 0, hits)
	require.Equal(t, 2, misses)
}

func TestSearchCacheServesAfterContextReadCuts(t *testing.T) {
	t.Parallel()

	// Hmm: this is not a separate search; it is the complete-replay of a search
	// that read context lines — the context reader reads blobs and is bounded
	// by the same search budget.
	ctx := testhelper.Context(t)
	cfg, client, srv := setupWithServer(t, ctx, nil)
	repo, _, _ := createSearchRepo(t, ctx, cfg, searchFixture)

	req := &gitalypb.SearchCodeRequest{
		Repository:    repo,
		Revision:      []byte("main"),
		Query:         "Hello",
		CaseSensitive: true,
		ContextLines:  1,
	}

	first, err := runSearch(t, ctx, client, req)
	require.NoError(t, err)
	require.False(t, first.truncated)
	require.Len(t, first.matches, 2)

	second, err := runSearch(t, ctx, client, req)
	require.NoError(t, err)
	require.Equal(t, lines(first.matches), lines(second.matches))
	require.Equal(t, first.matches[0].GetPrecedingLines(), second.matches[0].GetPrecedingLines())
	require.Equal(t, first.matches[0].GetFollowingLines(), second.matches[0].GetFollowingLines())

	hits, _ := srv.results.cacheStats()
	require.Equal(t, 1, hits)
}
