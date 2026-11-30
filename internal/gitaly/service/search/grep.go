package search

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/feder-cr/git-ai/internal/git"
	"github.com/feder-cr/git-ai/internal/git/gitcmd"
	"github.com/feder-cr/git-ai/internal/git/localrepo"
)

// grepCommand returns the git grep invocation that lists matching lines of the given commit.
//
// Context lines are not requested from git grep: with --null, git separates the file name, the
// line number and the line with NUL bytes for match and context lines alike, so the two cannot be
// told apart in the output. Context is instead read from the blobs by contextReader.
func grepCommand(commitID, query string, regex, caseSensitive bool, paths []string) gitcmd.Command {
	flags := []gitcmd.Option{
		gitcmd.Flag{Name: "--null"},
		gitcmd.Flag{Name: "--line-number"},
		gitcmd.Flag{Name: "--full-name"},
		gitcmd.Flag{Name: "--no-color"},
		gitcmd.Flag{Name: "-I"},
	}

	if regex {
		flags = append(flags, gitcmd.Flag{Name: "--extended-regexp"})
	} else {
		flags = append(flags, gitcmd.Flag{Name: "--fixed-strings"})
	}

	if !caseSensitive {
		flags = append(flags, gitcmd.Flag{Name: "--ignore-case"})
	}

	flags = append(flags, gitcmd.ValueFlag{Name: "-e", Value: query})

	return gitcmd.Command{
		Name:        "grep",
		Flags:       flags,
		Args:        []string{commitID},
		PostSepArgs: paths,
	}
}

// grepRecord is one matching line reported by git grep.
type grepRecord struct {
	path       string
	lineNumber int
	text       []byte
}

// readGrepRecord reads one record in the form "<commit>:<path>\0<line number>\0<line>\n" as
// produced by `git grep --null --line-number`. It returns io.EOF once the output is exhausted.
func readGrepRecord(r *bufio.Reader) (grepRecord, error) {
	name, err := r.ReadString(0)
	if errors.Is(err, io.EOF) && name == "" {
		return grepRecord{}, io.EOF
	}
	if err != nil {
		return grepRecord{}, fmt.Errorf("reading file name: %w", unexpectedEOF(err))
	}

	// The commit ID is hexadecimal and therefore never contains a colon, so the first colon
	// separates it from the path. The path itself may contain any byte except NUL.
	_, filePath, ok := strings.Cut(strings.TrimSuffix(name, "\x00"), ":")
	if !ok {
		return grepRecord{}, fmt.Errorf("malformed grep record name %q", name)
	}

	lineField, err := r.ReadString(0)
	if err != nil {
		return grepRecord{}, fmt.Errorf("reading line number: %w", unexpectedEOF(err))
	}
	lineNumber, err := strconv.Atoi(strings.TrimSuffix(lineField, "\x00"))
	if err != nil {
		return grepRecord{}, fmt.Errorf("parsing line number %q: %w", lineField, err)
	}

	text, err := readCappedLine(r, maxLineBytes)
	if err != nil {
		return grepRecord{}, fmt.Errorf("reading line: %w", unexpectedEOF(err))
	}

	return grepRecord{
		path:       filePath,
		lineNumber: lineNumber,
		text:       text,
	}, nil
}

// readCappedLine reads the rest of the current line, up to and including its newline, and
// returns it without the newline, cut by truncateLine to at most limit bytes. The part of an
// overlong line beyond the limit is discarded as it is read, so that a single huge line, as in
// a minified or generated file, never has to be held in memory. A line that is not terminated
// by a newline is an error.
func readCappedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')

		data := chunk
		if err == nil {
			data = chunk[:len(chunk)-1]
		}
		// One byte beyond the limit is kept so that truncateLine can see where the
		// character at the limit starts.
		if room := limit + 1 - len(line); room > 0 {
			line = append(line, data[:min(room, len(data))]...)
		}

		switch {
		case err == nil:
			if line == nil {
				line = []byte{}
			}
			return truncateLine(line, limit), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return nil, err
		}
	}
}

// truncateLine cuts line to at most limit bytes. When the cut would split a UTF-8 encoded
// character, it moves back to the start of that character, so that valid UTF-8 text stays
// valid. Lines of at most limit bytes are returned unchanged.
func truncateLine(line []byte, limit int) []byte {
	if len(line) <= limit {
		return line
	}

	cut := limit
	for i := 0; i < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(line[cut]); i++ {
		cut--
	}
	return line[:cut:cut]
}

func unexpectedEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// wholeBlobLimit is the largest blob read whole for context lines. A larger
// blob is streamed, one pass per match, keeping only the window around the
// match: the memory per large file is bounded by 2*contextLines+1 lines (and
// one line in flight) instead of by the size of the blob.
const wholeBlobLimit = 8 << 20

// contextReader provides the lines surrounding a match.
//
// The blob for a matched file is read lazily, one file at a time, so that a
// search over a large tree never walks the tree. Only the blobs of files that
// actually matched are read, and a file matched many times costs one read of
// its blob.
type contextReader struct {
	ctx          context.Context
	repo         *localrepo.Repo
	commitID     string
	contextLines int

	sessions map[string]*fileSession
}

// fileSession is the per-file context state: the blob identity, its size, and
// the loaded lines of a small blob kept whole.
type fileSession struct {
	oid   git.ObjectID
	size  int64
	whole bool
	lines [][]byte
}

// newContextReader returns a context reader that keeps at most contextLines
// lines before and after each match.
func newContextReader(ctx context.Context, repo *localrepo.Repo, commitID string, contextLines int) *contextReader {
	return &contextReader{
		ctx:          ctx,
		repo:         repo,
		commitID:     commitID,
		contextLines: contextLines,
		sessions:     make(map[string]*fileSession),
	}
}

// surrounding returns the preceding and following lines of the given 1-based
// line of a file. A file with no blob in the tree — one that moved between the
// grep and the read — has no context.
func (r *contextReader) surrounding(filePath string, lineNumber int) ([][]byte, [][]byte, error) {
	if r.contextLines == 0 {
		return nil, nil, nil
	}

	session, err := r.sessionFor(filePath)
	if err != nil {
		return nil, nil, err
	}
	if session == nil {
		return nil, nil, nil
	}

	var before, after [][]byte
	switch {
	case session.whole:
		before, after = keepingFromWhole(session.lines, lineNumber, r.contextLines)
	default:
		before, after, err = r.streamContext(session, lineNumber)
		if err != nil {
			return nil, nil, err
		}
	}
	before = truncateLines(before, maxLineBytes)
	after = truncateLines(after, maxLineBytes)
	return before, after, nil
}

// sessionFor resolves the blob of the file, loading its lines when the blob is
// small enough to keep whole. A path with no blob in the tree has no session.
func (r *contextReader) sessionFor(filePath string) (*fileSession, error) {
	if session, ok := r.sessions[filePath]; ok {
		return session, nil
	}

	oid, ok, err := r.resolveBlob(filePath)
	if err != nil {
		return nil, err
	}
	if !ok {
		r.sessions[filePath] = nil
		return nil, nil
	}

	var size int64
	size, err = r.blobSize(oid)
	if err != nil {
		return nil, fmt.Errorf("reading size of blob of %q: %w", filePath, err)
	}

	session := &fileSession{oid: oid, size: size}
	if size <= wholeBlobLimit {
		data, err := r.repo.ReadObject(r.ctx, oid)
		if err != nil {
			return nil, fmt.Errorf("reading blob of %q: %w", filePath, err)
		}
		session.whole = true
		session.lines = splitBlob(data)
	}

	r.sessions[filePath] = session
	return session, nil
}

// resolveBlob maps the path to its blob object ID by listing that single path:
// only the blobs of files that matched are read, never the tree. ok is false
// when the path is not a blob in the tree.
func (r *contextReader) resolveBlob(filePath string) (oid git.ObjectID, ok bool, err error) {
	var stdout bytes.Buffer
	if err := r.repo.ExecAndWait(r.ctx,
		gitcmd.Command{
			Name:        "ls-tree",
			Flags:       []gitcmd.Option{gitcmd.Flag{Name: "-z"}},
			Args:        []string{r.commitID},
			PostSepArgs: []string{filePath},
		},
		gitcmd.WithStdout(&stdout),
	); err != nil {
		return "", false, fmt.Errorf("listing blob of %q: %w", filePath, err)
	}

	for _, entry := range bytes.Split(stdout.Bytes(), []byte{0}) {
		meta, path, valid := bytes.Cut(entry, []byte("\t"))
		if !valid || string(path) != filePath {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 3 || fields[1] != "blob" {
			continue
		}
		return git.ObjectID(fields[2]), true, nil
	}
	return "", false, nil
}

// blobSize resolves the size of a blob.
func (r *contextReader) blobSize(oid git.ObjectID) (int64, error) {
	info, err := r.repo.ReadObjectInfo(r.ctx, oid.Revision())
	if err != nil {
		return 0, err
	}
	return info.Size, nil
}

// streamContext returns the lines of the blob of the file within the window of
// [lineNumber-contextLines, lineNumber+contextLines]. The blob is streamed
// through cat-file, one pass per match, keeping only the window lines: a very
// large text file with a match costs the bytes it has read, not the size of
// the blob, in memory. The process is drained to EOF so the writer never
// blocks on a full pipe; the counting loop is O(the size of the blob).
func (r *contextReader) streamContext(session *fileSession, lineNumber int) ([][]byte, [][]byte, error) {
	ctx := r.ctx
	cmd, err := r.repo.Exec(ctx,
		gitcmd.Command{
			Name: "cat-file",
			Args: []string{"blob", session.oid.String()},
		},
		gitcmd.WithSetupStdout(),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("reading blob of %q: %w", session.oid, err)
	}
	defer func() { _ = cmd.Wait() }()

	wstart := max(1, lineNumber-r.contextLines)
	wend := lineNumber + r.contextLines

	before, after := [][]byte{}, [][]byte{}
	lineNum := 0
	br := bufio.NewReaderSize(cmd, 64*1024)
	for {
		line, last, err := readCappedLineEOF(br, maxLineBytes)
		if err != nil {
			// Drain the stream so that the command can exit before Wait returns.
			_, _ = io.Copy(io.Discard, br)
			return nil, nil, fmt.Errorf("reading blob of %q: %w", session.oid, err)
		}
		lineNum++
		if lineNum >= wstart && lineNum <= wend {
			if lineNum < lineNumber {
				before = append(before, line)
			} else if lineNum > lineNumber {
				after = append(after, line)
			}
		}
		if last {
			break
		}
	}
	return before, after, nil
}

// keepingFromWhole returns the context lines of the given line from the lines
// of a whole-blob session. Lines that are not part of the window are absent,
// as with the streaming path.
func keepingFromWhole(lines [][]byte, lineNumber, contextLines int) ([][]byte, [][]byte) {
	if lineNumber < 1 || lineNumber > len(lines) {
		return nil, nil
	}
	before, after := [][]byte{}, [][]byte{}
	for i := max(1, lineNumber-contextLines); i < lineNumber; i++ {
		before = append(before, lines[i-1])
	}
	for i := lineNumber + 1; i <= min(len(lines), lineNumber+contextLines); i++ {
		after = append(after, lines[i-1])
	}
	return before, after
}

// splitBlob splits a blob into lines, dropping the empty segment that follows
// a trailing newline — a final line without a newline is kept.
func splitBlob(data []byte) [][]byte {
	lines := bytes.Split(data, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// truncateLines cuts each line to limit bytes, like a match line is cut.
func truncateLines(lines [][]byte, limit int) [][]byte {
	if lines == nil {
		return nil
	}
	out := make([][]byte, 0, len(lines))
	for _, line := range lines {
		out = append(out, truncateLine(line, limit))
	}
	return out
}

// readCappedLineStream reads one line from r, discarding the part beyond limit,
// and without requiring the line to end with a newline: a final line that is
// not terminated is returned whole. The last return of a stream is signalled
// by the last bool.
func readCappedLineEOF(r *bufio.Reader, limit int) (line []byte, last bool, err error) {
	for {
		chunk, err := r.ReadSlice('\n')
		data := chunk
		if err == nil {
			data = chunk[:len(chunk)-1]
		}
		if room := limit + 1 - len(line); room > 0 {
			line = append(line, data[:min(room, len(data))]...)
		}

		switch {
		case err == nil:
			if line == nil {
				line = []byte{}
			}
			return line, false, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return line, true, nil
		default:
			return nil, false, err
		}
	}
}
