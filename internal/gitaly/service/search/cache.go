package search

import (
	"container/list"
	"fmt"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/feder-cr/git-ai/proto/go/gitalypb"
)

// cacheMaxBytes bounds the total encoded size of the cached search results.
// Cached results are derived data: git grep is deterministic for a commit and
// an option set, so a complete result is never stale, and a miss simply
// recomputes it.
const cacheMaxBytes = 32 << 20

// cacheMaxEntries bounds the number of cached results. The byte budget alone
// would allow a huge number of tiny entries and an unbounded map.
const cacheMaxEntries = 256

// cachedSearchKey uniquely identifies a search. It is not deliberately scoped
// to a repository: two repositories at the same commit hold the same tree, so
// their matches are identical.
type cachedSearchKey struct {
	commitID      string
	query         string
	regex         bool
	caseSensitive bool
	paths         string // joinPaths(paths), order sensitive
	maxResults    int
	contextLines  int
}

// joinPaths encodes a path list into one string that is safe as a map key:
// each path is length-prefixed, so no two lists produce the same string.
func joinPaths(paths []string) string {
	var b strings.Builder
	for _, p := range paths {
		fmt.Fprintf(&b, "%d:%s;", len(p), p)
	}
	return b.String()
}

// cachedSearchResult is a complete search result held in memory. A result is
// complete when it was not cut short by the time budget and did not fail to
// be parsed; a limit-truncated result is complete and cacheable, a
// time-truncated one is not.
type cachedSearchResult struct {
	commitID  string
	matches   []*gitalypb.SearchCodeResponse_Match
	truncated bool
	size      int64
}

// cachedSearchEntry pairs the key and the value of one cached result.
type cachedSearchEntry struct {
	key    cachedSearchKey
	result *cachedSearchResult
}

// searchCache is a byte-bounded least-recently-used cache of complete search
// results. It is safe for concurrent use.
type searchCache struct {
	mu         sync.Mutex
	maxBytes   int64
	maxEntries int
	bytes      int64
	order      *list.List // *cachedSearchEntry, front = most recently used
	entries    map[cachedSearchKey]*list.Element
	// hits and misses are counted for tests and future observability.
	hits   int
	misses int
}

func newSearchCache() *searchCache {
	return &searchCache{
		maxBytes:   cacheMaxBytes,
		maxEntries: cacheMaxEntries,
		order:      list.New(),
		entries:    make(map[cachedSearchKey]*list.Element),
	}
}

// get returns the cached result for key, marking it as most recently used.
func (c *searchCache) get(key cachedSearchKey) (*cachedSearchResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.entries[key]
	if !ok {
		c.misses++
		return nil, false
	}
	c.order.MoveToFront(elem)
	c.hits++
	return elem.Value.(*cachedSearchEntry).result, true
}

// put stores result under key. A result that does not fit the budgets is not
// stored at all; a caller that finds the cache full simply recomputes the
// result, which is what happens without a cache.
func (c *searchCache) put(key cachedSearchKey, result *cachedSearchResult) {
	result.size = matchesSize(result.matches)
	if result.size > c.maxBytes {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.entries[key]; ok {
		c.bytes -= elem.Value.(*cachedSearchEntry).result.size
		c.order.Remove(elem)
		delete(c.entries, key)
	}

	// Drop the least recently used entries until this one fits both budgets.
	for c.order.Len() > 0 && (c.bytes+result.size > c.maxBytes || len(c.entries) >= c.maxEntries) {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.removeElement(oldest)
	}
	if c.bytes+result.size > c.maxBytes || len(c.entries) >= c.maxEntries {
		return
	}

	elem := c.order.PushFront(&cachedSearchEntry{key: key, result: result})
	c.entries[key] = elem
	c.bytes += result.size
}

// removeElement must be called with the mutex held.
func (c *searchCache) removeElement(elem *list.Element) {
	entry := c.order.Remove(elem).(*cachedSearchEntry)
	delete(c.entries, entry.key)
	c.bytes -= entry.result.size
}

// matchesSize estimates the encoded size of matches, which is how the cache
// accounts for an entry.
func matchesSize(matches []*gitalypb.SearchCodeResponse_Match) int64 {
	var size int64 = 64 // the commit ID and the struct overhead
	for _, m := range matches {
		size += int64(proto.Size(m))
	}
	return size
}

// cacheStats returns the number of hits and misses since the creation of the
// cache, for tests and future observability.
func (c *searchCache) cacheStats() (hits, misses int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

// replay streams a cached result back to the client. The batching is exactly
// the batching of a freshly collected search: the commit ID on the first
// message, the truncated flag on the last one.
func (s *server) replay(stream gitalypb.SearchService_SearchCodeServer, cached *cachedSearchResult) error {
	sender := &matchSender{stream: stream, commitID: cached.commitID, fromCache: true}
	var (
		pending   []*gitalypb.SearchCodeResponse_Match
		pendingSz int
	)
	for _, m := range cached.matches {
		size := proto.Size(m)
		if len(pending) > 0 && pendingSz+size > maxBatchBytes {
			if err := sender.send(pending, false); err != nil {
				return err
			}
			pending, pendingSz = nil, 0
		}
		pending = append(pending, m)
		pendingSz += size
		if len(pending) == matchBatchSize {
			if err := sender.send(pending, false); err != nil {
				return err
			}
			pending, pendingSz = nil, 0
		}
	}
	return sender.send(pending, cached.truncated)
}
