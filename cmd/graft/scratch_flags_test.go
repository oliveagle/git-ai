package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestScratchChecksItsArgumentsBeforeTheServer covers the scratch subcommands
// that are refused without a server or with a wrong number of arguments.
func TestScratchChecksItsArgumentsBeforeTheServer(t *testing.T) {
	t.Parallel()

	// A subcommand that needs a repository path refuses the wrong number of
	// arguments, before any server is contacted.
	for _, args := range [][]string{
		{"scratch", "export"},
		{"scratch", "export", "a.git", "b.git"},
		{"scratch", "publish"},
		{"scratch", "publish", "a.git", "b.git"},
		{"scratch", "promote"},
		{"scratch", "promote", "a.git", "b.git"},
	} {
		code, _, stderr := runCLI(t, args...)
		require.Equal(t, exitUsage, code, args)
		require.Contains(t, stderr, "takes one repository path", args)
	}

	// The subcommands that need a server refuse to run without one.
	for _, args := range [][]string{
		{"scratch", "create"},
		{"scratch", "list"},
		{"scratch", "sweep"},
	} {
		code, _, stderr := runCLI(t, args...)
		require.Equal(t, exitUsage, code, args)
		require.Contains(t, stderr, "needs the server address", args)
	}

	// An unknown subcommand is refused with the usage.
	code, _, stderr := runCLI(t, "scratch", "explode")
	require.Equal(t, exitUsage, code)
	require.Contains(t, stderr, "unknown scratch subcommand")
}
