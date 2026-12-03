package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/feder-cr/git-ai/proto/go/gitalypb"
	"github.com/feder-cr/git-ai/sdk"
)

// LocalGitBackendOptions describes the local backend of a run.
type LocalGitBackendOptions struct {
	// Address is the server address, e.g. "unix:/run/gitaly.sock". The SSH
	// transport of the git commands points at it.
	Address string
	// Storage is the storage name of the repository.
	Storage string
	// GitalySSH is the path of the gitaly-ssh binary.
	GitalySSH string
	// GitBin is the path of the git binary used for the clone, fetch, push
	// and the local commands of the agent's clone. It must read the
	// reftable-backed repositories of the server — the bundled Git of the
	// repository root in tests. The empty string takes git from PATH, the
	// classic invocation.
	GitBin string
	// SharedToken is the shared operator token: the credential of the SSH
	// transport. An agent key cannot fetch over gitaly-ssh — the server
	// refuses a signed upload-pack — so the classic workflow runs with the
	// operator credential, the same one the SDK backend uses.
	SharedToken string
	// WorkDir is the root directory of the agent clones. Every agent gets
	// its own clone, so an agent is never disturbed by another agent.
	WorkDir string
}

// LocalGitBackend runs the benchmark the classic way: each agent clones the
// repository once, works in its clone with plain git — one private branch per
// change, one rebase-and-push per land — over the SSH transport of
// gitaly-ssh, authenticated with the shared operator token. The one-time
// setup of the branch goes through the SDK (ensureBenchBranch), exactly as
// the SDK backend does, so a run does the same before the measurement
// starts and differs only in the transport of the per-change work.
//
// The clone happens lazily on the first Commit of each agent: the classic
// workflow clones before the first change, so the first change of every
// agent pays the clone inside its own latency.
type LocalGitBackend struct {
	// repo is the SDK handle used for the one-time setup only.
	repo     *sdk.Repo
	repoPath string
	opts     LocalGitBackendOptions

	mu     sync.Mutex
	clones map[int]*localAgentClone

	// execPathDir is the directory a GIT_EXEC_PATH points at for the bundled
	// git binary: it holds a "git" symlink to the binary. Empty until the
	// first bundled-git invocation needs it.
	execPathDir string
}

type localAgentClone struct {
	dir string
}

// NewLocalGitBackend returns a backend for the repository repo on the server
// at opts.Address. The client is not closed by the backend; the caller owns it.
func NewLocalGitBackend(repo *sdk.Repo, opts LocalGitBackendOptions) *LocalGitBackend {
	return &LocalGitBackend{repo: repo, repoPath: repo.RelativePath(), opts: opts}
}

// execPath returns the directory a GIT_EXEC_PATH points at for the bundled
// git binary: it holds a "git" symlink to the binary. Git resolves its
// subcommands through GIT_EXEC_PATH (the bundled binary is not installed
// in a directory git searches by name), so the benchmark exposes it through
// an exec path of its own. The directory lives in the system temp directory;
// it is never deleted by the backend. Returns "" when the backend uses the
// classic PATH git, which needs no exec path.
func (b *LocalGitBackend) execPath() (string, error) {
	if b.opts.GitBin == "" {
		return "", nil
	}
	if b.execPathDir != "" {
		return b.execPathDir, nil
	}
	dir, err := os.MkdirTemp("", "graft-bench-git-exec-*")
	if err != nil {
		return "", err
	}
	if err := os.Symlink(b.opts.GitBin, filepath.Join(dir, "git")); err != nil {
		return "", err
	}
	b.execPathDir = dir
	return dir, nil
}

// env returns the neutral environment of the backend with GIT_EXEC_PATH
// set for the bundled git binary. A bundled-Git failure is reported.
func (b *LocalGitBackend) env() ([]string, error) {
	env := agentNeutralEnv()
	path, err := b.execPath()
	if err != nil {
		return nil, fmt.Errorf("setting up the exec path of the bundled Git: %w", err)
	}
	if path != "" {
		env = append(env, "GIT_EXEC_PATH="+path)
	}
	return env, nil
}

// gitBin returns the git binary of the backend: the one of the options,
// or "git" from PATH when none is set.
func (b *LocalGitBackend) gitBin() string {
	if b.opts.GitBin != "" {
		return b.opts.GitBin
	}
	return "git"
}

// Prepare returns the tip of the branch. It ensures the branch exists, using
// the same setup as the SDK backend.
func (b *LocalGitBackend) Prepare(ctx context.Context, cfg Config) (string, error) {
	return ensureBenchBranch(ctx, b.repo, cfg)
}

// ensureClone returns the clone of the agent, creating it on first use.
func (b *LocalGitBackend) ensureClone(ctx context.Context, c Change) (*localAgentClone, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.clones == nil {
		b.clones = map[int]*localAgentClone{}
	}
	if clone, ok := b.clones[c.Agent]; ok {
		return clone, nil
	}

	dir := filepath.Join(b.opts.WorkDir, fmt.Sprintf("agent-%03d", c.Agent))
	if _, err := os.Stat(dir); err == nil {
		// The clone already exists: reuse it. A reused clone keeps the state
		// of an earlier run of the same work directory, so it is the caller's
		// responsibility to point a fresh work directory at a fresh branch.
		b.clones[c.Agent] = &localAgentClone{dir: dir}
		return b.clones[c.Agent], nil
	}

	payload, err := b.uploadPackPayload(c.Agent)
	if err != nil {
		return nil, err
	}

	cmdEnv, err := b.transportEnv("upload-pack", payload)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, b.gitBin(), "clone", "--quiet", "--branch", c.Target, b.repoURL(), dir)
	cmd.Env = cmdEnv
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("clone: %w: %s", err, strings.TrimSpace(string(out)))
	}

	// The clone has no identity of its own: set the one of the agent here,
	// so the rebase of a land can commit.
	user := benchUser(c.Agent)
	if err := b.run(ctx, dir, []string{"config", "user.name", user.Name}); err != nil {
		return nil, fmt.Errorf("config user.name: %w", err)
	}
	if err := b.run(ctx, dir, []string{"config", "user.email", user.Email}); err != nil {
		return nil, fmt.Errorf("config user.email: %w", err)
	}

	clone := &localAgentClone{dir: dir}
	b.clones[c.Agent] = clone
	return clone, nil
}

// repoURL is the remote URL of the repository. The URL is not used for the
// transport: gitaly-ssh reads the repository and the address from the
// GITALY_PAYLOAD and GITALY_ADDRESS environment, so any URL that git accepts
// for an SSH URL works. It is the same URL the e2e push tests use.
func (b *LocalGitBackend) repoURL() string {
	return "git@localhost:graft/push.git"
}

// glRepo is the GlRepository value of the payloads.
func (b *LocalGitBackend) glRepo() string {
	return "graft:" + b.opts.Storage + "/" + b.repoPath
}

// gitalySSHCommand returns the GIT_SSH_COMMAND value of the transport.
func (b *LocalGitBackend) gitalySSHCommand(command string) string {
	return b.opts.GitalySSH + " " + command
}

// transportEnv is the environment of the commands that talk to the server
// over the SSH transport: the clone, the fetch and the push.
func (b *LocalGitBackend) transportEnv(command string, payload []byte) ([]string, error) {
	env, err := b.env()
	if err != nil {
		return nil, err
	}
	return append(env,
		"GITALY_ADDRESS="+b.opts.Address,
		"GITALY_PAYLOAD="+string(payload),
		"GIT_SSH_COMMAND="+b.gitalySSHCommand(command),
		"GITALY_TOKEN="+b.opts.SharedToken,
	), nil
}

// uploadPackPayload is the payload of git-upload-pack (clone and fetch).
func (b *LocalGitBackend) uploadPackPayload(agent int) ([]byte, error) {
	return protojson.Marshal(&gitalypb.SSHUploadPackWithSidechannelRequest{
		Repository: &gitalypb.Repository{
			StorageName:  b.opts.Storage,
			RelativePath: b.repoPath,
			GlRepository: b.glRepo(),
		},
	})
}

// receivePackPayload is the payload of git-receive-pack (push). GlId and
// GlUsername are the name of the agent, as the e2e push tests send it, so
// the changeset of the run attributes its updates to the agent that made the
// change, like the SDK backend does.
func (b *LocalGitBackend) receivePackPayload(agent int) ([]byte, error) {
	name := benchUser(agent).Name
	return protojson.Marshal(&gitalypb.SSHReceivePackRequest{
		Repository: &gitalypb.Repository{
			StorageName:  b.opts.Storage,
			RelativePath: b.repoPath,
			GlRepository: b.glRepo(),
		},
		GlId:         name,
		GlUsername:   name,
		GlRepository: b.glRepo(),
	})
}

// Commit writes the change on a private branch of the agent's clone, based on
// base. The private branch is never pushed.
func (b *LocalGitBackend) Commit(ctx context.Context, c Change, base string) (string, error) {
	clone, err := b.ensureClone(ctx, c)
	if err != nil {
		return "", err
	}

	branch := fmt.Sprintf("graft-bench/%s/agent-%03d/change-%04d", c.Target, c.Agent, c.Seq)

	// The private branch starts at the base of the change, as the SDK
	// backend does.
	if err := b.run(ctx, clone.dir, []string{
		"switch", "--quiet", "-c", branch, base,
	}); err != nil {
		return "", fmt.Errorf("create branch: %w", err)
	}

	// The files of the change.
	user := benchUser(c.Agent)
	if err := os.MkdirAll(filepath.Join(clone.dir, agentsDir, fmt.Sprintf("agent-%03d", c.Agent)), 0o755); err != nil {
		return "", fmt.Errorf("mkdir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(clone.dir, c.Path()), c.Content(), 0o644); err != nil {
		return "", fmt.Errorf("write file: %w", err)
	}
	if c.Shared {
		if err := os.MkdirAll(filepath.Join(clone.dir, "shared"), 0o755); err != nil {
			return "", fmt.Errorf("mkdir: %w", err)
		}
		if err := os.WriteFile(filepath.Join(clone.dir, sharedFilePath), c.SharedContent(), 0o644); err != nil {
			return "", fmt.Errorf("write shared file: %w", err)
		}
	}

	if err := b.run(ctx, clone.dir, []string{"add", "-A"}); err != nil {
		return "", fmt.Errorf("add: %w", err)
	}
	if err := b.run(ctx, clone.dir, []string{
		"-c", "user.name=" + user.Name,
		"-c", "user.email=" + user.Email,
		"-c", "committer.name=" + user.Name,
		"-c", "committer.email=" + user.Email,
		"commit", "--quiet", "-m", fmt.Sprintf("graft-bench: agent %d change %d", c.Agent, c.Seq),
	}); err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}

	out, err := b.runCapture(ctx, clone.dir, []string{"rev-parse", "HEAD"})
	if err != nil {
		return "", fmt.Errorf("rev-parse: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// Land lands the commit of change c on its target branch with the classic
// rebase-and-push: fetch the tip, rebase the private branch onto it, push.
// Every attempt is a fetch-rebase-push, so the attempts of a land mean the
// number of times it was attempted, the same way as in the SDK arm.
func (b *LocalGitBackend) Land(ctx context.Context, cfg Config, c Change, commit string) (LandOutcome, error) {
	clone, err := b.ensureClone(ctx, c)
	if err != nil {
		return LandOutcome{}, err
	}

	maxAttempts := int(cfg.MaxAttempts)
	if maxAttempts == 0 {
		maxAttempts = 20
	}

	// The head of the private branch before the rebase, used to tell a
	// rebased land from a fast-forward.
	before, err := b.runCapture(ctx, clone.dir, []string{"rev-parse", "HEAD"})
	if err != nil {
		return LandOutcome{}, fmt.Errorf("rev-parse: %w", err)
	}
	before = strings.TrimSpace(before)

	lastPushErr := error(nil)

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		payload, err := b.uploadPackPayload(c.Agent)
		if err != nil {
			return LandOutcome{}, err
		}
		cmdEnv, err := b.transportEnv("upload-pack", payload)
		if err != nil {
			return LandOutcome{Attempts: int32(attempt)}, err
		}
		cmd := exec.CommandContext(ctx, b.gitBin(), "fetch", "--quiet", "origin", c.Target)
		cmd.Dir = clone.dir
		cmd.Env = cmdEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			return LandOutcome{Attempts: int32(attempt)}, fmt.Errorf("fetch: %w: %s", err, strings.TrimSpace(string(out)))
		}

		// The rebase may fail on a merge conflict: the classic answer. A
		// conflict means the change conflicts with the tip, and the classic
		// workflow reports it rather than retrying — a different tip cannot
		// dissolve a conflict between the change and the branch.
		_, rebaseErr := b.runCapture(ctx, clone.dir, []string{"rebase", "--quiet", "origin/" + c.Target})
		if rebaseErr != nil {
			// Restore the clone to the pre-rebase state.
			_ = b.run(ctx, clone.dir, []string{"rebase", "--abort"})
			return LandOutcome{Attempts: int32(attempt), Conflict: true}, fmt.Errorf("rebase: %w", rebaseErr)
		}

		payload, err = b.receivePackPayload(c.Agent)
		if err != nil {
			return LandOutcome{Attempts: int32(attempt)}, err
		}
		pushEnv, err := b.transportEnv("receive-pack", payload)
		if err != nil {
			return LandOutcome{Attempts: int32(attempt)}, err
		}
		pushCmd := exec.CommandContext(ctx, b.gitBin(), "push", "origin", "HEAD:refs/heads/"+c.Target)
		pushCmd.Dir = clone.dir
		pushCmd.Env = pushEnv
		pushOut, pushErr := pushCmd.CombinedOutput()
		if pushErr == nil {
			after, err := b.runCapture(ctx, clone.dir, []string{"rev-parse", "HEAD"})
			if err != nil {
				return LandOutcome{Attempts: int32(attempt)}, fmt.Errorf("rev-parse: %w", err)
			}
			return LandOutcome{
				Attempts:  int32(attempt),
				Rewritten: strings.TrimSpace(after) != before,
			}, nil
		}
		// The push failed: the tip moved under the branch or the push was
		// refused. The classic workflow is to rebase again and push again.
		lastPushErr = fmt.Errorf("push: %s: %s", pushErr, strings.TrimSpace(string(pushOut)))
	}

	return LandOutcome{Attempts: int32(maxAttempts)}, fmt.Errorf("branch %q kept moving, giving up after %d attempts: %w", c.Target, maxAttempts, lastPushErr)
}

// run executes git in dir with the given arguments and reports an error
// carrying the output.
func (b *LocalGitBackend) run(ctx context.Context, dir string, args []string) error {
	_, err := b.runCapture(ctx, dir, args)
	return err
}

// runCapture is run that returns the trimmed output of the command.
func (b *LocalGitBackend) runCapture(ctx context.Context, dir string, args []string) (string, error) {
	env, err := b.env()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, b.gitBin(), args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// agentNeutralEnv returns the environment of the local commands of the
// backend: the inherited environment minus the variables that select the
// transport or the repository, plus neutral config locations, so the child
// git runs as a plain user-level git in the clone.
func agentNeutralEnv() []string {
	keep := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_SSH_COMMAND", "GITALY_ADDRESS", "GITALY_PAYLOAD", "GITALY_WD", "GITALY_FEATUREFLAGS", "GITALY_TOKEN",
			"GRAFT_AGENT_KEY", "GRAFT_TOKEN", "GIT_CEILING_DIRECTORIES", "GIT_WORK_TREE",
			"GIT_DIR", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM":
			continue
		}
		keep = append(keep, kv)
	}
	return append(keep,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
	)
}
