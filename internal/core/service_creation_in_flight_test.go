package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A task being created has no Session yet, as while its repository's setup
// script runs. Enter on its row in a TUI that lists it calls Reconnect, which
// would launch the agent without the task's prompt and leave the creation to
// fail on the Session it finds, and x would delete the task under the
// creation.
func TestTaskServiceCreateTask_RefusesOtherOperationsUntilTheCreationEnds(t *testing.T) {
	pullRequest := &RepoPullRequest{Number: 42, Title: "Auth rewrite", BranchName: "feat/auth"}
	for name, test := range map[string]struct {
		input       CreateTaskInput
		wantPrefill []string
	}{
		"from a prompt": {
			input:       CreateTaskInput{Cwd: "/tmp/repo", Prompt: "add billing retry flow", SubmitPrompt: true},
			wantPrefill: []string{"add billing retry flow"},
		},
		"from a pull request": {
			input: CreateTaskInput{
				Cwd:          "/tmp/repo",
				Provider:     ProviderCodex,
				Source:       CreateTaskSource{PullRequest: pullRequest},
				SubmitPrompt: true,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc := newTestTaskService(t)
			svc.providerRepo.suggestedName = "billing retry flow"
			svc.sessionClient.inspectState = TaskSessionRuntimeState{}
			settingUp, finishSetup := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(finishSetup) })
			defer release()
			svc.workspace.setupRan = func() {
				close(settingUp)
				<-finishSetup
			}

			created := make(chan error, 1)
			go func() {
				_, err := svc.service.CreateTaskWithProgress(t.Context(), test.input, nil)
				created <- err
			}()
			<-settingUp

			// The record says where the creation is while its step runs.
			taskID := svc.taskRepo.createdTask.ID
			tasks, err := svc.service.ListTasks(t.Context())
			require.NoError(t, err)
			require.Len(t, tasks, 1)
			require.Equal(t, taskID, tasks[0].ID)
			require.Equal(t, TaskCreationStatusCreating, tasks[0].CreationStatus)
			require.Equal(t, TaskCreateProgressPreparingWorkspace, tasks[0].CreationStep)

			wantErr := fmt.Sprintf(
				"task %q is already being created; wait for it to finish before trying again",
				taskID,
			)
			for operation, run := range map[string]func() error{
				"reconnect": func() error { return svc.service.ReconnectTaskSession(t.Context(), taskID) },
				"delete":    func() error { return svc.service.DeleteTask(t.Context(), taskID) },
				"remove agent": func() error {
					return svc.service.RemoveAgentSession(t.Context(), taskID, "agent-1")
				},
				"retry": func() error {
					_, err := svc.service.RetryTaskCreationWithProgress(t.Context(), taskID, nil)
					return err
				},
			} {
				// An operation that waited for the creation instead would never
				// return here, as the creation ends only once it is released.
				refused := make(chan error, 1)
				go func() { refused <- run() }()
				select {
				case err := <-refused:
					require.ErrorIs(t, err, ErrTaskOperationInProgress, operation)
					require.EqualError(t, err, wantErr, operation)
				case <-time.After(2 * time.Second):
					t.Fatalf("%s waited for the creation to end instead of being refused", operation)
				}
			}
			require.Nil(t, svc.sessionClient.startedTask, "no operation may start the Session of a task being created")
			require.Nil(t, svc.sessionClient.deletedTask)
			require.Nil(t, svc.repoClient.removedTask)
			require.Empty(t, svc.taskRepo.deletedTaskID)

			release()
			require.NoError(t, <-created)

			// The creation alone started the Session, with the task's prompt.
			starts := slices.DeleteFunc(slices.Clone(svc.events), func(event string) bool {
				return event != "start_task_session"
			})
			require.Len(t, starts, 1)
			require.Equal(t, TaskSessionLaunchSpec{
				Command:       []string{"codex"},
				ReadyMarker:   "›",
				PrefillInput:  test.wantPrefill,
				SubmitPrefill: true,
			}, svc.sessionClient.startedLaunch)

			// Once created, the task takes other operations again.
			require.NoError(t, svc.service.DeleteTask(t.Context(), taskID))
			require.Equal(t, taskID, svc.taskRepo.deletedTaskID)
		})
	}
}

// A creation that fails is over too: its task can then be retried.
func TestTaskServiceCreateTask_AFailedCreationLetsTheTaskBeRetried(t *testing.T) {
	svc := newTestTaskService(t)
	svc.providerRepo.suggestedName = "billing retry flow"
	svc.workspace.setupErr = errors.New("setup script failed")
	failed, err := svc.service.CreateTaskWithProgress(t.Context(), CreateTaskInput{
		Cwd:    "/tmp/repo",
		Prompt: "add billing retry flow",
	}, nil)
	require.EqualError(t, err, "setup workspace: setup script failed")
	svc.workspace.setupErr = nil

	task, err := svc.service.RetryTaskCreationWithProgress(t.Context(), failed.ID, nil)

	require.NoError(t, err)
	require.Equal(t, TaskCreationStatusReady, task.CreationStatus)
}

// A new task's creation is its running operation by the time its record is
// saved, so an operation that learns of the task from its record cannot take
// the task before the creation does.
func TestTaskCreationSeam_HoldsANewTaskFromBeforeItsRecordIsSaved(t *testing.T) {
	operations := newTaskOperationCoordinator()
	reconnect := func() error {
		return operations.Run(t.Context(), "task-1", taskOperationReconnect, true, func(context.Context) error {
			return nil
		})
	}
	var reconnectWhileSaving error
	repo := NewMockTaskRepository(t)
	repo.EXPECT().ListTasks(mock.Anything).Return(nil, nil)
	repo.EXPECT().CreateTask(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, *Task) error {
		reconnectWhileSaving = reconnect()
		return nil
	})
	creation := &taskCreation{tasks: repo, operations: operations}

	_, endCreation, err := creation.saveNewTask(t.Context(), func([]*Task) (*Task, error) {
		return &Task{ID: "task-1"}, nil
	})

	require.NoError(t, err)
	require.ErrorIs(t, reconnectWhileSaving, ErrTaskOperationInProgress)
	require.ErrorIs(t, reconnect(), ErrTaskOperationInProgress)
	endCreation(nil)
	require.NoError(t, reconnect())
}

// A task whose record could not be saved has no creation to wait for.
func TestTaskCreationSeam_ATaskThatCannotBeSavedHasNoOperationRunning(t *testing.T) {
	operations := newTaskOperationCoordinator()
	repo := NewMockTaskRepository(t)
	repo.EXPECT().ListTasks(mock.Anything).Return(nil, nil)
	repo.EXPECT().CreateTask(mock.Anything, mock.Anything).Return(errors.New("database is locked"))
	creation := &taskCreation{tasks: repo, operations: operations}

	_, _, err := creation.saveNewTask(t.Context(), func([]*Task) (*Task, error) {
		return &Task{ID: "task-1"}, nil
	})

	require.EqualError(t, err, "database is locked")
	_, err = operations.Begin("task-1", taskOperationCreate)
	require.NoError(t, err)
}

// unfinishedTask is a task whose record says its creation is at step, as the
// daemon finds it when it stopped during that step.
func unfinishedTask(step TaskCreateProgressStep) *Task {
	task := failedTaskFixture(step)
	task.CreationStatus = TaskCreationStatusCreating
	task.CreationError = ""
	return task
}

const creationCutOffMessage = "the rig daemon stopped while the task was being created"

// A creation the daemon stopped under fails at the step it was at, and a
// retry then finishes it from that step.
func TestFailUnfinishedTaskCreations_FailsATaskAtItsStepSoItCanBeRetried(t *testing.T) {
	everyStep := []TaskCreateProgressStep{
		TaskCreateProgressCreatingWorktree,
		TaskCreateProgressPreparingWorkspace,
		TaskCreateProgressStartingSession,
	}
	for name, test := range map[string]struct {
		recordedStep TaskCreateProgressStep
		// branchHasWorktree is whether git has a worktree for the task's
		// branch.
		branchHasWorktree bool
		wantStep          TaskCreateProgressStep
		wantRetried       []TaskCreateProgressStep
	}{
		"stopped while creating the worktree": {
			recordedStep: TaskCreateProgressCreatingWorktree,
			wantStep:     TaskCreateProgressCreatingWorktree,
			wantRetried:  everyStep,
		},
		"stopped while preparing the workspace": {
			recordedStep:      TaskCreateProgressPreparingWorkspace,
			branchHasWorktree: true,
			wantStep:          TaskCreateProgressPreparingWorkspace,
			wantRetried:       everyStep[1:],
		},
		"stopped while starting the session": {
			recordedStep:      TaskCreateProgressStartingSession,
			branchHasWorktree: true,
			wantStep:          TaskCreateProgressStartingSession,
			wantRetried:       everyStep[2:],
		},
		"no step recorded and no worktree": {
			wantStep:    TaskCreateProgressCreatingWorktree,
			wantRetried: everyStep,
		},
		"no step recorded and the worktree exists": {
			branchHasWorktree: true,
			wantStep:          TaskCreateProgressPreparingWorkspace,
			wantRetried:       everyStep[1:],
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc := newTestTaskService(t)
			unfinished := unfinishedTask(test.recordedStep)
			svc.taskRepo.listTasks = []*Task{unfinished}
			if test.branchHasWorktree {
				svc.repoClient.branchWorktree[unfinished.BranchName] = unfinished.WorktreePath
			}

			errs := svc.service.FailUnfinishedTaskCreations(t.Context())

			require.Empty(t, errs)
			tasks, err := svc.service.ListTasks(t.Context())
			require.NoError(t, err)
			require.Equal(t, TaskCreationStatusFailed, tasks[0].CreationStatus)
			require.Equal(t, test.wantStep, tasks[0].CreationStep)
			require.Equal(t, creationCutOffMessage, tasks[0].CreationError)

			var retried []TaskCreateProgressStep
			reporter := NewMockTaskCreateProgressReporter(t)
			reporter.EXPECT().
				ReportTaskCreateProgress(mock.Anything, mock.Anything).
				Run(func(step TaskCreateProgressStep, _ *Task) {
					retried = append(retried, step)
				}).
				Return()

			task, err := svc.service.RetryTaskCreationWithProgress(t.Context(), unfinished.ID, reporter)

			require.NoError(t, err)
			require.Equal(t, TaskCreationStatusReady, task.CreationStatus)
			require.Empty(t, task.CreationError)
			require.Equal(t, test.wantRetried, retried)
			require.Equal(t, test.wantStep == TaskCreateProgressCreatingWorktree, svc.repoClient.createdTask != nil)
			require.Equal(t, []string{unfinished.Prompt}, svc.sessionClient.startedLaunch.PrefillInput)
		})
	}
}

func TestFailUnfinishedTaskCreations_LeavesReadyAndFailedTasksAlone(t *testing.T) {
	svc := newTestTaskService(t)
	ready := backendTask()
	failed := failedTaskFixture(TaskCreateProgressPreparingWorkspace)
	svc.taskRepo.listTasks = []*Task{ready, failed}

	errs := svc.service.FailUnfinishedTaskCreations(t.Context())

	require.Empty(t, errs)
	require.Zero(t, svc.taskRepo.updateCount)
	tasks, err := svc.service.ListTasks(t.Context())
	require.NoError(t, err)
	require.Equal(t, []*Task{ready, failed}, tasks)
}

// A task whose record has no step and that has ever had an agent session has
// been used: an older Rig, which saved no steps, showed it as an ordinary
// task that its user could reconnect and work in. Retrying it must not seed
// its worktree again or run the setup script over the work in it.
func TestFailUnfinishedTaskCreations_ATaskWithoutAStepThatHasBeenUsedIsRetriedFromStartingItsSession(
	t *testing.T,
) {
	for name, endedAt := range map[string]time.Time{
		"its agent still runs": {},
		"its agent has ended":  time.Now(),
	} {
		t.Run(name, func(t *testing.T) {
			svc := newTestTaskService(t)
			unfinished := unfinishedTask("")
			svc.taskRepo.listTasks = []*Task{unfinished}
			svc.repoClient.branchWorktree[unfinished.BranchName] = unfinished.WorktreePath
			svc.taskRepo.agentSessions = []AgentSession{{
				ID:        "agent-1",
				TaskID:    unfinished.ID,
				Provider:  ProviderCodex,
				StartedAt: time.Now().Add(-time.Hour),
				EndedAt:   endedAt,
			}}

			errs := svc.service.FailUnfinishedTaskCreations(t.Context())

			require.Empty(t, errs)
			require.Equal(t, []creationSave{
				{TaskCreationStatusFailed, TaskCreateProgressStartingSession},
			}, svc.taskRepo.creationSaves())

			// Its Session still runs, so the retry only marks it ready.
			svc.sessionClient.startErr = fmt.Errorf("%w: %s", ErrTaskSessionExists, unfinished.TmuxSession)
			task, err := svc.service.RetryTaskCreationWithProgress(t.Context(), unfinished.ID, nil)

			require.NoError(t, err)
			require.Equal(t, TaskCreationStatusReady, task.CreationStatus)
			require.Nil(t, svc.repoClient.createdTask)
			require.False(t, svc.workspace.setupCalled)
			require.False(t, svc.workspace.bootstrapCalled)
		})
	}
}

// A task still fails, so that it can be retried or removed, when a lookup that
// picks its step fails. It fails at the step whose retry changes least.
func TestFailUnfinishedTaskCreations_FailsATaskWhoseStepCannotBeLookedUp(t *testing.T) {
	t.Run("git cannot say whether its worktree exists", func(t *testing.T) {
		svc := newTestTaskService(t)
		svc.taskRepo.listTasks = []*Task{unfinishedTask("")}
		svc.repoClient.branchInUseErr = errors.New("not a git repository")

		errs := svc.service.FailUnfinishedTaskCreations(t.Context())

		require.Len(t, errs, 1)
		require.EqualError(
			t,
			errs[0],
			"find the step to retry task task-1 from: find its branch's worktree: not a git repository",
		)
		require.Equal(t, []creationSave{
			{TaskCreationStatusFailed, TaskCreateProgressCreatingWorktree},
		}, svc.taskRepo.creationSaves())
	})

	t.Run("its agent sessions cannot be read", func(t *testing.T) {
		svc := newTestTaskService(t)
		unfinished := unfinishedTask("")
		svc.taskRepo.listTasks = []*Task{unfinished}
		svc.repoClient.branchWorktree[unfinished.BranchName] = unfinished.WorktreePath
		svc.taskRepo.latestAgentSessionErr = errors.New("database is locked")

		errs := svc.service.FailUnfinishedTaskCreations(t.Context())

		require.Len(t, errs, 1)
		require.EqualError(
			t,
			errs[0],
			"find the step to retry task task-1 from: read its agent sessions: database is locked",
		)
		require.Equal(t, []creationSave{
			{TaskCreationStatusFailed, TaskCreateProgressStartingSession},
		}, svc.taskRepo.creationSaves())
	})
}

// A task that cannot be failed does not keep the tasks after it from failing.
func TestFailUnfinishedTaskCreations_GoesOnPastATaskItCannotSave(t *testing.T) {
	svc := newTestTaskService(t)
	first := unfinishedTask(TaskCreateProgressPreparingWorkspace)
	second := unfinishedTask("")
	second.ID = "task-2"
	second.BranchName = "feat/other-task"
	svc.taskRepo.listTasks = []*Task{first, second}
	svc.taskRepo.updateErr = errors.New("database is locked")
	svc.taskRepo.updateErrAt = 1
	svc.repoClient.branchInUseErr = errors.New("not a git repository")

	errs := svc.service.FailUnfinishedTaskCreations(t.Context())

	require.Len(t, errs, 2)
	require.EqualError(t, errs[0], "fail task task-1 unfinished creation: database is locked")
	require.EqualError(
		t,
		errs[1],
		"find the step to retry task task-2 from: find its branch's worktree: not a git repository",
	)
	tasks, err := svc.service.ListTasks(t.Context())
	require.NoError(t, err)
	require.Equal(t, TaskCreationStatusCreating, tasks[0].CreationStatus)
	require.Equal(t, TaskCreationStatusFailed, tasks[1].CreationStatus)
	require.Equal(t, TaskCreateProgressCreatingWorktree, tasks[1].CreationStep)
	require.Equal(t, creationCutOffMessage, tasks[1].CreationError)
}

func TestFailUnfinishedTaskCreations_ReportsTheTasksItCouldNotFail(t *testing.T) {
	t.Run("task list unavailable", func(t *testing.T) {
		svc := newTestTaskService(t)
		svc.taskRepo.listErr = errors.New("database is locked")

		errs := svc.service.FailUnfinishedTaskCreations(t.Context())

		require.Len(t, errs, 1)
		require.EqualError(t, errs[0], "list tasks for unfinished task creations: database is locked")
	})

	t.Run("record not saved", func(t *testing.T) {
		svc := newTestTaskService(t)
		svc.taskRepo.listTasks = []*Task{unfinishedTask(TaskCreateProgressPreparingWorkspace)}
		svc.taskRepo.updateErr = errors.New("database is locked")

		errs := svc.service.FailUnfinishedTaskCreations(t.Context())

		require.Len(t, errs, 1)
		require.EqualError(t, errs[0], "fail task task-1 unfinished creation: database is locked")
	})
}
