package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTaskOperationCoordinator_CoalescesMatchingOperations(t *testing.T) {
	coordinator := newTaskOperationCoordinator()
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32

	firstResult := make(chan error, 1)
	go func() {
		firstResult <- coordinator.Run(t.Context(), "task-1", taskOperationReconnect, true,
			func(context.Context) error {
				runs.Add(1)
				close(started)
				<-release
				return nil
			})
	}()
	<-started

	secondResult := make(chan error, 1)
	go func() {
		secondResult <- coordinator.Run(t.Context(), "task-1", taskOperationReconnect, true,
			func(context.Context) error {
				runs.Add(1)
				return nil
			})
	}()

	select {
	case err := <-secondResult:
		t.Fatalf("matching operation returned before the active operation completed: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)

	require.NoError(t, <-firstResult)
	require.NoError(t, <-secondResult)
	require.Equal(t, int32(1), runs.Load())
}

// A caller that joins a running operation gets that operation's result, its
// error included, rather than run the operation again.
func TestTaskOperationCoordinator_AJoiningCallerGetsTheRunningOperationsError(t *testing.T) {
	coordinator := newTaskOperationCoordinator()
	started := make(chan struct{})
	release := make(chan struct{})
	failed := errors.New("tmux failed")
	firstResult := make(chan error, 1)
	go func() {
		firstResult <- coordinator.Run(t.Context(), "task-1", taskOperationReconnect, true,
			func(context.Context) error {
				close(started)
				<-release
				return failed
			})
	}()
	<-started

	// The running operation ends only once this caller has had time to join.
	time.AfterFunc(25*time.Millisecond, func() { close(release) })
	err := coordinator.Run(t.Context(), "task-1", taskOperationReconnect, true, func(context.Context) error {
		t.Error("a joining caller must not run the operation again")
		return nil
	})

	require.ErrorIs(t, err, failed)
	require.ErrorIs(t, <-firstResult, failed)
}

// An operation that does not join is refused while one of its own kind runs,
// as a second retry of a creation is.
func TestTaskOperationCoordinator_RefusesAnOperationOfTheRunningKindThatDoesNotJoin(t *testing.T) {
	for name, runningJoins := range map[string]bool{
		"the running operation takes joiners": true,
		"the running operation takes none":    false,
	} {
		t.Run(name, func(t *testing.T) {
			coordinator := newTaskOperationCoordinator()
			started := make(chan struct{})
			release := make(chan struct{})
			firstResult := make(chan error, 1)
			go func() {
				firstResult <- coordinator.Run(t.Context(), "task-1", taskOperationRetryCreation, runningJoins,
					func(context.Context) error {
						close(started)
						<-release
						return nil
					})
			}()
			<-started

			refused := make(chan error, 1)
			go func() {
				refused <- coordinator.Run(t.Context(), "task-1", taskOperationRetryCreation, false,
					func(context.Context) error {
						t.Error("a refused operation must not run")
						return nil
					})
			}()

			select {
			case err := <-refused:
				require.ErrorIs(t, err, ErrTaskOperationInProgress)
				require.ErrorContains(t, err, "already retrying task creation")
			case <-time.After(2 * time.Second):
				close(release)
				t.Fatal("the operation waited for the running one instead of being refused")
			}

			close(release)
			require.NoError(t, <-firstResult)
		})
	}
}

func TestTaskOperationCoordinator_RejectsConflictingOperation(t *testing.T) {
	coordinator := newTaskOperationCoordinator()
	started := make(chan struct{})
	release := make(chan struct{})
	firstResult := make(chan error, 1)
	go func() {
		firstResult <- coordinator.Run(t.Context(), "task-1", taskOperationReconnect, true,
			func(context.Context) error {
				close(started)
				<-release
				return nil
			})
	}()
	<-started

	err := coordinator.Run(t.Context(), "task-1", taskOperationDelete, false, func(context.Context) error {
		t.Fatal("conflicting operation must not run")
		return nil
	})

	require.ErrorIs(t, err, ErrTaskOperationInProgress)
	var inProgress *taskOperationInProgressError
	require.ErrorAs(t, err, &inProgress)
	require.Equal(t, "task-1", inProgress.TaskID)
	require.Equal(t, taskOperationReconnect, inProgress.Active)
	require.ErrorContains(t, err, "already reconnecting its session")
	require.ErrorContains(t, err, "wait for it to finish")

	close(release)
	require.NoError(t, <-firstResult)
}

func TestTaskOperationCoordinator_AllowsDifferentTasksToRunConcurrently(t *testing.T) {
	coordinator := newTaskOperationCoordinator()
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	release := make(chan struct{})
	results := make(chan error, 2)

	go func() {
		results <- coordinator.Run(t.Context(), "task-1", taskOperationReconnect, true,
			func(context.Context) error {
				close(firstStarted)
				<-release
				return nil
			})
	}()
	<-firstStarted
	go func() {
		results <- coordinator.Run(t.Context(), "task-2", taskOperationReconnect, true,
			func(context.Context) error {
				close(secondStarted)
				<-release
				return nil
			})
	}()

	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("operation for another task was blocked")
	}
	close(release)
	require.NoError(t, <-results)
	require.NoError(t, <-results)
}

func TestTaskOperationCoordinator_CoalescedWaitHonorsContextCancellation(t *testing.T) {
	coordinator := newTaskOperationCoordinator()
	started := make(chan struct{})
	release := make(chan struct{})
	firstResult := make(chan error, 1)
	go func() {
		firstResult <- coordinator.Run(t.Context(), "task-1", taskOperationReconnect, true,
			func(context.Context) error {
				close(started)
				<-release
				return nil
			})
	}()
	<-started

	waitCtx, cancel := context.WithCancel(t.Context())
	cancel()
	err := coordinator.Run(waitCtx, "task-1", taskOperationReconnect, true, func(context.Context) error {
		t.Fatal("coalesced operation must not run")
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)

	close(release)
	require.NoError(t, <-firstResult)
}

// An operation begun outside Run, as a new task's creation is, holds its task
// like one Run runs, until it is ended.
func TestTaskOperationCoordinator_ABegunOperationHoldsItsTaskUntilItEnds(t *testing.T) {
	coordinator := newTaskOperationCoordinator()
	reconnect := func() error {
		return coordinator.Run(t.Context(), "task-1", taskOperationReconnect, true, func(context.Context) error {
			return nil
		})
	}

	end, err := coordinator.Begin("task-1", taskOperationCreate)
	require.NoError(t, err)

	_, err = coordinator.Begin("task-1", taskOperationCreate)
	require.ErrorIs(t, err, ErrTaskOperationInProgress)
	require.EqualError(
		t,
		reconnect(),
		`task "task-1" is already being created; wait for it to finish before trying again`,
	)

	end(nil)
	require.NoError(t, reconnect())
}
