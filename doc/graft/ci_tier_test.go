package graft

// Black-box behavior test for the branch module of the forge CI
// (deploy/ci-tier.sh). The branch module is the one place that maps a
// branch or a tag to a depth tier — the pipeline, the checkpoint publisher
// and the release gate all read it, so a drift here silently changes what
// gates a push. The mapping is pinned by driving the script directly.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func ciTier(t *testing.T, branch, tag string) string {
	t.Helper()
	script := filepath.Join("..", "..", "deploy", "ci-tier.sh")
	cmd := exec.Command("bash", script)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"CI_COMMIT_BRANCH=" + branch,
		"CI_COMMIT_TAG=" + tag,
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ci-tier.sh exited nonzero for branch=%q tag=%q: %v", branch, tag, err)
	}
	return strings.TrimSpace(string(out))
}

func TestTierScriptMapsBranchesToTiers(t *testing.T) {
	for _, tc := range []struct {
		branch, tag, want string
	}{
		{"main", "", "deep"},
		{"release/0.11", "", "deep"},
		{"ci/pipeline", "", "deep"},
		{"feat/slider", "", "fast"},
		{"feature/other", "", "fast"},
		{"fix/typo", "", "fast"},
		{"main", "v0.11.0", "strict"},        // a tag is a release: it wins over the branch
		{"feat/slider", "v0.11.0", "strict"}, // a tag is a release: it wins over the branch
		{"", "v0.11.0", "strict"},
		{"", "v0.11.0-rc1", "rc"},
		{"", "v0.11.0-rc12", "rc"},
		{"feat/slider", "v0.11.0-rc1", "rc"},
	} {
		t.Run(tc.branch+"|"+tc.tag, func(t *testing.T) {
			if got := ciTier(t, tc.branch, tc.tag); got != tc.want {
				t.Errorf("tier of branch=%q tag=%q: got %q, want %q", tc.branch, tc.tag, got, tc.want)
			}
		})
	}
}
