package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPipelineFileContentRendersTheWiring pins the contract of the pipeline
// file a promoted scratch is wired with (doc/graft/PLAN17.md): the build is
// materialized from graft at the commit it tests, the build step fails closed
// until the operator inserts the real steps, and the checkpoint is published
// from the tested workspace — never with --repo, which would skip the
// whole-tree check.
func TestPipelineFileContentRendersTheWiring(t *testing.T) {
	t.Parallel()

	content := string(pipelineFileContent("tcp://192.168.2.190:8076", "ab12cd34ef56789a.git"))

	// The placeholders carry the address and the relative path of the
	// promoted repository.
	require.Contains(t, content, "GRAFT_ADDRESS: tcp://192.168.2.190:8076")
	require.Contains(t, content, "GRAFT_REPO: ab12cd34ef56789a.git")
	// All placeholders are consumed: the file carries no %s at all.
	require.NotContains(t, content, "%s")

	// The runner mounts the token read-only; the file never inlines it.
	require.Contains(t, content, "GRAFT_TOKEN_FILE: /run/graft/token")
	require.Contains(t, content, `export GRAFT_TOKEN="$(cat "$GRAFT_TOKEN_FILE")"`)

	// The build is materialized from graft at the commit the CI names.
	require.Contains(t, content, `graft clone "$GRAFT_ADDRESS" "$GRAFT_REPO" "$CI_WORKSPACE/graft-src" --at "$CI_COMMIT_SHA"`)

	// The build step fails closed: an operator that never inserts the real
	// steps leaves the pipeline red on purpose, so no checkpoint is published
	// for a tree that was never tested.
	require.Contains(t, content, "exit 1")

	// The checkpoint is published from the tested workspace, which the
	// whole-tree check reads. A --repo argument would run the checkpoint
	// without the workspace and skip that check, certifying nothing.
	var greenSetLine string
	for _, line := range strings.Split(content, "\n") {
		if strings.Contains(line, "graft green set") {
			greenSetLine = line
		}
	}
	require.NotEmpty(t, greenSetLine, "the pipeline publishes the checkpoint")
	require.NotContains(t, greenSetLine, "--repo", "the checkpoint runs inside the tested workspace")
	require.Contains(t, greenSetLine, "graft green set --branch")

	require.Contains(t, content, "cd \"$CI_WORKSPACE/graft-src\"")
}
