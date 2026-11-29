package jobs

import (
	"context"
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/feder-cr/git-ai/internal/graft/scratchsweep"
)

// The names of the activity and the workflow of the scratch sweep.
const (
	// ActivityScratchSweep archives the expired scratch repositories.
	ActivityScratchSweep = "ScratchSweep"
	// WorkflowScratchSweep is the sweep of the expired scratch repositories.
	WorkflowScratchSweep = "ScratchSweep"
)

// ScratchSweepInput asks for the expired scratch repositories to be swept.
type ScratchSweepInput struct{}

// ScratchSweepResult is what a sweep did.
type ScratchSweepResult struct {
	// Scratches is how many scratch repositories the storage held.
	Scratches int `json:"scratches"`
	// Expired is how many were past their expiry.
	Expired int `json:"expired"`
	// Archived is how many the sweep archived.
	Archived int `json:"archived"`
	// Tasks holds what every archive did.
	Tasks []scratchsweep.Task `json:"tasks,omitempty"`
}

// ScratchSweepWorkflow sweeps the expired scratch repositories of the
// storage: it archives each one through the archive lifecycle, never deletes
// directly (doc/graft/PLAN17.md, the sweep). A failure of one archive is a
// task of the run, not a failure of the sweep: the next run tries it again.
func ScratchSweepWorkflow(ctx workflow.Context, in ScratchSweepInput) (ScratchSweepResult, error) {
	var result ScratchSweepResult
	activityCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: scratchSweepTimeout,
		RetryPolicy:         scratchSweepRetryPolicy(),
	})
	err := workflow.ExecuteActivity(activityCtx, ActivityScratchSweep, in).Get(ctx, &result)
	return result, err
}

// ScratchSweep archives the expired scratch repositories of the storage the
// worker names. The archiving of one repository is bounded, so that a server
// that hangs cannot hold the sweep.
func (a Activities) ScratchSweep(ctx context.Context, in ScratchSweepInput) (ScratchSweepResult, error) {
	if a.Options.Scratch.Address == "" {
		return ScratchSweepResult{}, fmt.Errorf("the worker names no scratch server: set GRAFT_WORKER_GRAFT_ADDRESS")
	}
	result, err := (&scratchsweep.Runner{
		Config: scratchsweep.Config{
			Address: a.Options.Scratch.Address,
			Token:   a.Options.Scratch.Token,
			Storage: a.Options.Scratch.Storage,
		},
	}).Sweep(ctx, scratchsweep.Options{})
	if err != nil {
		return ScratchSweepResult{}, err
	}
	return ScratchSweepResult{
		Scratches: result.Scratches,
		Expired:   result.Expired,
		Archived:  result.Archived,
		Tasks:     result.Tasks,
	}, nil
}

// scratchSweepTimeout bounds one sweep: the archiving of every expired
// scratch repository of the storage, each one bounded by the runner.
const scratchSweepTimeout = 10 * time.Minute

// scratchSweepRetryPolicy is how a sweep is retried: a server that was busy
// is a moment, and the schedule will sweep the rest on its next run anyway.
func scratchSweepRetryPolicy() *temporal.RetryPolicy {
	return &temporal.RetryPolicy{
		InitialInterval:    time.Minute,
		BackoffCoefficient: 2,
		MaximumInterval:    10 * time.Minute,
		MaximumAttempts:    3,
	}
}
