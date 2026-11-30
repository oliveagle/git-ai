package search

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/proto/go/gitalypb"
)

func testMatch(path string, line int, text string) *gitalypb.SearchCodeResponse_Match {
	return &gitalypb.SearchCodeResponse_Match{
		Path:       []byte(path),
		LineNumber: int32(line),
		Line:       []byte(text),
	}
}

func testKey(commitID, query string) cachedSearchKey {
	return cachedSearchKey{
		commitID:  commitID,
		query:     query,
		maxResults: 10,
	}
}

func TestSearchCacheGetPut(t *testing.T) {
	cache := newSearchCache()
	key := testKey("abc", "q")

	_, ok := cache.get(key)
	require.False(t, ok)

	result := &cachedSearchResult{
		commitID: "abc",
		matches:  []*gitalypb.SearchCodeResponse_Match{testMatch("a.txt", 1, "x")},
	}
	cache.put(key, result)

	got, ok := cache.get(key)
	require.True(t, ok)
	require.Same(t, result, got)

	hits, misses := cache.cacheStats()
	require.Equal(t, 1, hits)
	require.Equal(t, 1, misses)
}

func TestSearchCacheKeysArePrecise(t *testing.T) {
	cache := newSearchCache()

	// A different commit, query, flags, paths or limit is a different search.
	base := testKey("commit-a", "query")
	cache.put(base, &cachedSearchResult{
		commitID: "commit-a",
		matches:  []*gitalypb.SearchCodeResponse_Match{testMatch("a.txt", 1, "x")},
	})

	different := []cachedSearchKey{
		testKey("commit-b", "query"),
		testKey("commit-a", "other-query"),
		{commitID: "commit-a", query: "query", regex: true, maxResults: 10},
		{commitID: "commit-a", query: "query", caseSensitive: true, maxResults: 10},
		{commitID: "commit-a", query: "query", paths: joinPaths([]string{"a.txt"}), maxResults: 10},
		{commitID: "commit-a", query: "query", maxResults: 20},
		{commitID: "commit-a", query: "query", contextLines: 5, maxResults: 10},
	}
	for _, k := range different {
		_, ok := cache.get(k)
		require.False(t, ok, "lookup must miss for a different search: %+v", k)
	}
}

func TestSearchCacheEvictsByEntryCount(t *testing.T) {
	cache := newSearchCache()
	cache.maxEntries = 2

	for i := 0; i < 3; i++ {
		cache.put(testKey(fmt.Sprintf("commit-%d", i), "query"), &cachedSearchResult{
			commitID: fmt.Sprintf("commit-%d", i),
			matches:  []*gitalypb.SearchCodeResponse_Match{testMatch("a.txt", 1, "x")},
		})
	}

	// The least recently used entry was evicted.
	_, ok := cache.get(testKey("commit-0", "query"))
	require.False(t, ok)
	_, ok = cache.get(testKey("commit-1", "query"))
	require.True(t, ok)
	_, ok = cache.get(testKey("commit-2", "query"))
	require.True(t, ok)
}

func TestSearchCacheEvictsByByteBudget(t *testing.T) {
	cache := newSearchCache()
	cache.maxBytes = 200

	big := testMatch("a.txt", 1, strings.Repeat("x", 120))
	cache.put(testKey("commit-a", "query"), &cachedSearchResult{
		commitID: "commit-a", matches: []*gitalypb.SearchCodeResponse_Match{big},
	})
	cache.put(testKey("commit-b", "query"), &cachedSearchResult{
		commitID: "commit-b", matches: []*gitalypb.SearchCodeResponse_Match{big},
	})

	// The first entry no longer fits: the cache holds only the second one.
	_, ok := cache.get(testKey("commit-a", "query"))
	require.False(t, ok)
	_, ok = cache.get(testKey("commit-b", "query"))
	require.True(t, ok)
}

func TestSearchCacheDropsOversizeResults(t *testing.T) {
	cache := newSearchCache()
	cache.maxBytes = 100

	big := testMatch("a.txt", 1, strings.Repeat("x", 500))
	cache.put(testKey("commit-a", "query"), &cachedSearchResult{
		commitID: "commit-a", matches: []*gitalypb.SearchCodeResponse_Match{big},
	})
	_, ok := cache.get(testKey("commit-a", "query"))
	require.False(t, ok)
}

func TestSearchCacheReplaysRecency(t *testing.T) {
	cache := newSearchCache()
	cache.maxEntries = 2

	cache.put(testKey("commit-a", "query"), &cachedSearchResult{
		commitID: "commit-a", matches: []*gitalypb.SearchCodeResponse_Match{testMatch("a.txt", 1, "x")},
	})
	cache.put(testKey("commit-b", "query"), &cachedSearchResult{
		commitID: "commit-b", matches: []*gitalypb.SearchCodeResponse_Match{testMatch("b.txt", 1, "y")},
	})
	// Touch commit-a: it becomes the most recently used entry.
	_, ok := cache.get(testKey("commit-a", "query"))
	require.True(t, ok)
	// Adding a third entry evicts commit-b, not commit-a.
	cache.put(testKey("commit-c", "query"), &cachedSearchResult{
		commitID: "commit-c", matches: []*gitalypb.SearchCodeResponse_Match{testMatch("c.txt", 1, "z")},
	})
	_, ok = cache.get(testKey("commit-a", "query"))
	require.True(t, ok)
	_, ok = cache.get(testKey("commit-b", "query"))
	require.False(t, ok)
}
