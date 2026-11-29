package jobs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/feder-cr/git-ai/internal/graft/scratchsweep"
)

// TestScratchSweepArchivesTheExpiredScratches runs the sweep workflow: the
// activity archives the expired scratch repositories, and the history of the
// run says what it did.
func TestScratchSweepArchivesTheExpiredScratches(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(ScratchSweepWorkflow, workflow.RegisterOptions{Name: WorkflowScratchSweep})
	env.RegisterActivity(Activities{}.ScratchSweep)

	env.OnActivity(ActivityScratchSweep, mock.Anything, mock.Anything).Return(ScratchSweepResult{
		Scratches: 3,
		Expired:   2,
		Archived:  2,
		Tasks: []scratchsweep.Task{
			{Repository: "a.git", Status: scratchsweep.TaskOK},
			{Repository: "b.git", Status: scratchsweep.TaskOK},
		},
	}, nil)

	env.ExecuteWorkflow(ScratchSweepWorkflow, ScratchSweepInput{})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result ScratchSweepResult
	require.NoError(t, env.GetWorkflowResult(&result))
	require.Equal(t, 3, result.Scratches)
	require.Equal(t, 2, result.Expired)
	require.Equal(t, 2, result.Archived)
	require.Len(t, result.Tasks, 2)
}

// TestTheScratchSweepIsOnTheScheduleOfANodeThatNamesAGraftServer checks that
// the sweep is on the calendar of a node whose worker names the graft server
// it reads from, and only of such a node.
func TestTheScratchSweepIsOnTheScheduleOfANodeThatNamesAGraftServer(t *testing.T) {
	schedules := Schedules(Options{
		TaskQueue: "graft-jobs",
		Scratch: ScratchOptions{
			Address: "127.0.0.1:1234",
			Token:   "shared",
			Storage: "default",
		},
	})
	byID := map[string]Schedule{}
	for _, s := range schedules {
		byID[s.ID] = s
	}

	sweep, ok := byID[ScheduleScratchSweep]
	require.True(t, ok, "a node with a graft server has the scratch sweep")
	require.Equal(t, WorkflowScratchSweep, sweep.Workflow)
	require.Equal(t, "graft-jobs", sweep.TaskQueue)
	require.Equal(t, 30*time.Minute, sweep.Every)

	// A node whose worker names no graft server has no scratch sweep.
	without := Schedules(Options{TaskQueue: "graft-jobs"})
	for _, s := range without {
		require.NotEqual(t, ScheduleScratchSweep, s.ID)
	}
}
