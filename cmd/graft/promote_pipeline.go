package main

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"

	"github.com/feder-cr/git-ai/internal/graft/workspace"
	"github.com/feder-cr/git-ai/sdk"
)

// pipelineFileName is the pipeline file a promoted scratch carries: the
// repo-carried CI wiring of a formal repository (doc/graft/LIMITATIONS.md,
// the scratch section). The pipeline is read from the repo root by the CI
// system; nothing on the server serves it.
const pipelineFileName = ".woodpecker.yaml"

// pipelineCommitMessage is the message of the commit that lands the pipeline file.
const pipelineCommitMessage = "Add .woodpecker.yaml (wire CI)"

// pipelineTemplate is the .woodpecker.yaml a promoted scratch is wired with.
// Two of its placeholders carry the address of the server the promote ran against
// and the relative path of the promoted repository; the token is never
// inlined (the runner mounts it read-only at /run/graft/token), and the
// image is pinned to latest so the operator replaces it with the image the
// deployment actually builds (doc/graft/LIMITATIONS.md). The build step is
// a placeholder that fails on purpose: a green checkpoint for a tree that
// was never tested is a lie, and the checkpoint is what a land is allowed
// to depend on.
const pipelineTemplate = `# .woodpecker.yaml — Woodpecker CI for this repository of graft (git-ai).
# Wired by ` + "`graft scratch promote`" + ` (doc/graft/LIMITATIONS.md): the pipeline
# materializes the build's commit from graft (` + "`graft clone --at $CI_COMMIT_SHA`" + `) — the tree graft
# landed, not what the forge holds — and publishes the outcome as the branch's
# verification checkpoint (` + "`graft green set`" + `). A branch whose rule sets
# require_verified takes no land until that checkpoint covers it
# (doc/graft/BRANCHES.md).
#
# The build step below is a placeholder that fails on purpose. Insert the real
# build steps of this repository between graft-clone and checkpoint (its test
# suite), delete this placeholder and the exit code, then land the change.
# Until you do, the pipeline is red by design and no checkpoint is published:
# a checkpoint for a tree that was never tested is worthless.
#
# The token is never in this file: the runner mounts it read-only at
# /run/graft/token (WOODPECKER_BACKEND_DOCKER_VOLUMES on the agent). Edit
# GRAFT_ADDRESS and the image to fit the deployment, then land it.
when:
  - event: push

steps:
  - name: graft-clone
    image: graft-ci:latest
    environment:
      GRAFT_ADDRESS: %s
      GRAFT_REPO: %s
      GRAFT_TOKEN_FILE: /run/graft/token
    commands:
      - export GRAFT_TOKEN="$(cat "$GRAFT_TOKEN_FILE")"
      - graft version | head -1
      - graft clone "$GRAFT_ADDRESS" "$GRAFT_REPO" "$CI_WORKSPACE/graft-src" --at "$CI_COMMIT_SHA"
      - echo "graft served commit $CI_COMMIT_SHA for $CI_REPO#$CI_PIPELINE_NUMBER"

  - name: build
    image: graft-ci:latest
    commands:
      - cd "$CI_WORKSPACE/graft-src"
      - echo "Insert the real build steps between graft-clone and checkpoint:"
      - echo "the test suite of this repository. This placeholder exists so that"
      - echo "the pipeline cannot go green on a tree that was never tested."
      - exit 1

  - name: checkpoint
    image: graft-ci:latest
    environment:
      GRAFT_TOKEN_FILE: /run/graft/token
    commands:
      - export GRAFT_TOKEN="$(cat "$GRAFT_TOKEN_FILE")"
      - cd "$CI_WORKSPACE/graft-src"
      - graft green set --branch "$CI_COMMIT_BRANCH" --commit "$CI_COMMIT_SHA"
      - graft green show --branch "$CI_COMMIT_BRANCH"
`

// pipelineFileContent renders pipelineTemplate with the address the promote
// ran against and the relative path of the promoted repository.
func pipelineFileContent(address, relativePath string) []byte {
	return []byte(fmt.Sprintf(pipelineTemplate, address, relativePath))
}

// pipelineWiring describes what the promote did with the pipeline file.
type pipelineWiring struct {
	// Branch is the branch the pipeline file was landed on. Empty when the
	// repo already carried the file.
	Branch string
	// Commit is the ID of the commit that landed the pipeline file. Empty
	// when the repo already carried the file.
	Commit string
	// AlreadyPresent is true when the repo already carried a pipeline file,
	// kept as-is: the wiring is in place either way.
	AlreadyPresent bool
}

// wireCI lands the pipeline file on the branch that HEAD of the promoted
// scratch points to. The promote has already flipped the kind of the
// repository at this point: an error here does not undo it.
func wireCI(ctx context.Context, scratch *sdk.Scratch, address, relativePath string, user sdk.User, author workspace.Signature) (pipelineWiring, error) {
	repo := scratch.Git
	head, err := repo.Head(ctx)
	if err != nil {
		return pipelineWiring{}, fmt.Errorf("reading HEAD: %w", err)
	}
	branch, ok := strings.CutPrefix(head, "refs/heads/")
	if !ok || branch == "" {
		return pipelineWiring{}, fmt.Errorf("HEAD points to %q, not a branch: no pipeline file is landed", head)
	}
	ref := "refs/heads/" + branch

	content := pipelineFileContent(address, relativePath)

	// A best-effort loop: the branch may move between the read and the commit
	// (an agent may land on the promoted repository). Each retry re-reads the
	// tip and commits the same file content on the new tip, which is a new
	// commit with the same tree.
	for attempt := 0; attempt < 3; attempt++ {
		expected, err := expectedTip(ctx, repo, ref)
		if err != nil {
			return pipelineWiring{Branch: branch}, err
		}
		commit, err := repo.CommitFiles(ctx, sdk.CommitOptions{
			Branch:         branch,
			ExpectedOldOID: expected,
			Message:        pipelineCommitMessage,
			Author:         sdk.Signature{Name: author.Name, Email: author.Email},
			User:           user,
			Actions:        []sdk.Action{sdk.Put{Path: pipelineFileName, Content: content, Overwrite: false}},
		})
		if err == nil {
			return pipelineWiring{Branch: branch, Commit: commit.CommitID}, nil
		}
		switch sdk.Code(err) {
		case codes.AlreadyExists:
			// The repo already carries the file: the wiring is in place.
			return pipelineWiring{Branch: branch, AlreadyPresent: true}, nil
		case codes.FailedPrecondition:
			// The branch moved between the read and the commit: retry.
			continue
		}
		return pipelineWiring{Branch: branch}, fmt.Errorf("landing the pipeline file on %s: %w", branch, err)
	}
	return pipelineWiring{Branch: branch}, fmt.Errorf("the branch %s moved too often: the pipeline file was not landed", branch)
}

// expectedTip returns the expected old object ID for the commit of the
// pipeline file on ref: the current tip of the branch, or the zero object
// ID when the branch does not exist yet (the pipeline file's commit then
// creates it).
func expectedTip(ctx context.Context, repo *sdk.Repo, ref string) (string, error) {
	exists, err := repo.ReferenceExists(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("checking %s: %w", ref, err)
	}
	if !exists {
		zero, err := repo.ZeroOID(ctx)
		if err != nil {
			return "", fmt.Errorf("reading the object format: %w", err)
		}
		return zero, nil
	}
	tip, err := repo.ResolveRevision(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("reading the tip of %s: %w", ref, err)
	}
	return tip, nil
}
