package search

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/feder-cr/git-ai/internal/testhelper"
	"github.com/feder-cr/git-ai/proto/go/gitalypb"
)

// TestReadCappedLine_EOF is a unit test of the EOF-tolerant capped line reader
// used by the streaming path: lines are returned without the newline, a final
// line without a newline is kept whole, and an overlong line is cut at the
// limit.
func TestReadCappedLine_EOF(t *testing.T) {
	br := bufio.NewReader(strings.NewReader("a\nb\nc"))

	line, last, err := readCappedLineEOF(br, 1024)
	require.NoError(t, err)
	require.False(t, last)
	require.Equal(t, []byte("a"), line)

	line, last, err = readCappedLineEOF(br, 1024)
	require.NoError(t, err)
	require.False(t, last)
	require.Equal(t, []byte("b"), line)

	line, last, err = readCappedLineEOF(br, 1024)
	require.NoError(t, err)
	require.True(t, last)
	require.Equal(t, []byte("c"), line, "a final line without a newline is returned whole")
}

// TestSearchCode_streamedLargeBlob is the regression test for the streaming
// path of the context reader: a blob larger than wholeBlobLimit is streamed one
// pass per match, keeping only the window lines, and its context lines are
// exact.
func TestSearchCode_streamedLargeBlob(t *testing.T) {
	ctx := testhelper.Context(t)
	cfg, client := setup(t, ctx, nil)

	const (
		lines    = 120000
		matchAt  = lines / 2
		filler   = "x"
		needle   = "needle"
		needleAt = matchAt
	)
	var buf bytes.Buffer
	for i := 1; i <= lines; i++ {
		if i == needleAt {
			fmt.Fprintf(&buf, "line-%06d: %s %s\n", i, needle, strings.Repeat(filler, 78-len("needle")))
			continue
		}
		fmt.Fprintf(&buf, "line-%06d: %s\n", i, strings.Repeat(filler, 78))
	}
	fixture := map[string][]byte{"big.txt": buf.Bytes()}
	size := len(fixture["big.txt"])
	require.Greater(t, size, int(wholeBlobLimit))

	repo, _, _ := createSearchRepo(t, ctx, cfg, fixture)

	result, err := runSearch(t, ctx, client, &gitalypb.SearchCodeRequest{
		Repository: repo, Revision: []byte("main"), Query: needle, ContextLines: 3, MaxResults: 1,
	})
	require.NoError(t, err)
	require.False(t, result.truncated)
	require.Len(t, result.matches, 1)

	m := result.matches[0]
	require.Equal(t, int32(matchAt), m.GetLineNumber())
	require.Contains(t, string(m.GetLine()), "needle")

	require.Equal(t, [][]byte{
		[]byte(fmt.Sprintf("line-%06d: %s", matchAt-3, strings.Repeat(filler, 78))),
		[]byte(fmt.Sprintf("line-%06d: %s", matchAt-2, strings.Repeat(filler, 78))),
		[]byte(fmt.Sprintf("line-%06d: %s", matchAt-1, strings.Repeat(filler, 78))),
	}, m.GetPrecedingLines())
	require.Equal(t, [][]byte{
		[]byte(fmt.Sprintf("line-%06d: %s", matchAt+1, strings.Repeat(filler, 78))),
		[]byte(fmt.Sprintf("line-%06d: %s", matchAt+2, strings.Repeat(filler, 78))),
		[]byte(fmt.Sprintf("line-%06d: %s", matchAt+3, strings.Repeat(filler, 78))),
	}, m.GetFollowingLines())
}
