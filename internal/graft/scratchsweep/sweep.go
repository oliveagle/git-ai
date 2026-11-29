// Package scratchsweep sweeps the expired scratch repositories of the
// storage.
//
// A scratch repository lives a short life and is swept when its expiry
// passes (doc/graft/PLAN17.md). The sweep lists the scratch repositories,
// finds the ones whose expiry passed, and archives each through the archive
// lifecycle (PLAN13): a swept scratch repository is archived and then purged
// by the archive lifecycle, never deleted directly, so the archive retention
// and the tombstone rules hold for it as for any repository.
//
// One worker, two callers. The `graft scratch sweep` command runs it by
// hand, and the Temporal job of a deployment runs it on a schedule. There is
// a single implementation, so the two cannot drift apart.
//
// The package holds no secret: it reaches the server with the shared token
// of the operator, which the callers name in the configuration.
package scratchsweep

import (
	"context"
	"fmt"
	"time"

	"github.com/feder-cr/git-ai/sdk"
)

// DefaultTaskTimeout bounds the archiving of one scratch repository, so that
// a server that hangs cannot hold the sweep — and with it the schedule of
// every other scratch — for as long as its own client keeps waiting.
const DefaultTaskTimeout = 2 * time.Minute

// Config is how the sweep reaches the storage core.
type Config struct {
	// Address is the server the sweep reads and archives from.
	Address string
	// Token is the shared token of the operator.
	Token string
	// Storage is the storage the scratch repositories live in.
	Storage string
}

// Options are the choices of one run.
type Options struct {
	// Storage overrides the storage of the configuration.
	Storage string
	// TaskTimeout bounds the archiving of one scratch repository. Zero takes
	// DefaultTaskTimeout.
	TaskTimeout time.Duration
}

// Result is what a sweep did.
type Result struct {
	// Scratches is how many scratch repositories the storage held.
	Scratches int
	// Expired is how many were past their expiry.
	Expired int
	// Archived is how many the sweep archived.
	Archived int
	// Tasks holds what every archive did.
	Tasks []Task
}

// Task is what the sweep did to one expired scratch repository.
type Task struct {
	// Repository is the relative path of the scratch repository.
	Repository string
	// Status is ok or failed.
	Status string
	// Error is the reason of a failure.
	Error string `json:"error,omitempty"`
}

// Statuses of a task of the sweep.
const (
	TaskOK     = "ok"
	TaskFailed = "failed"
)

// Runner sweeps the expired scratch repositories of a storage.
type Runner struct {
	// Config reaches the storage core.
	Config Config
	// Now is the clock the sweep decides expiry with. It is set by the tests;
	// a nil Now takes time.Now.
	Now func() time.Time
}

// Sweep archives the expired scratch repositories of the storage and returns
// what it did. A repository whose expiry has not passed is left alone, and a
// repository whose archive failed keeps its failure in the task and does not
// stop the sweep.
func (r *Runner) Sweep(ctx context.Context, opts Options) (Result, error) {
	timeout := opts.TaskTimeout
	if timeout <= 0 {
		timeout = DefaultTaskTimeout
	}

	client, err := r.dial(ctx)
	if err != nil {
		return Result{}, err
	}
	defer client.Close()

	scratches, err := client.ListScratches(ctx, pick(opts.Storage, r.Config.Storage))
	if err != nil {
		return Result{}, fmt.Errorf("scratch sweep: list the scratch repositories: %w", err)
	}

	result := Result{Scratches: len(scratches)}
	now := r.now()
	for _, scratch := range scratches {
		if scratch.ExpiresAt.IsZero() || !scratch.ExpiresAt.Before(now) {
			continue
		}
		result.Expired++

		task := Task{Repository: scratch.RelativePath}
		archiveCtx, cancel := context.WithTimeout(ctx, timeout)
		_, err := scratch.Repo.StorageArchive(archiveCtx)
		cancel()
		if err != nil {
			task.Status = TaskFailed
			task.Error = err.Error()
		} else {
			task.Status = TaskOK
			result.Archived++
		}
		result.Tasks = append(result.Tasks, task)
	}
	return result, nil
}

// dial reaches the server of the configuration.
func (r *Runner) dial(ctx context.Context) (*sdk.Client, error) {
	opts := []sdk.DialOption{sdk.WithStorage(r.Config.Storage)}
	if r.Config.Token != "" {
		opts = append(opts, sdk.WithToken(r.Config.Token))
	}
	return sdk.Dial(ctx, r.Config.Address, opts...)
}

// now returns the clock of the runner, time.Now when none is set.
func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// pick returns a when it is not empty, else b.
func pick(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
