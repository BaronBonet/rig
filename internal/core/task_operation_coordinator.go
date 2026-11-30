package core

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

type taskOperation string

const (
	taskOperationCreate        taskOperation = "create"
	taskOperationDelete        taskOperation = "delete"
	taskOperationReconnect     taskOperation = "reconnect"
	taskOperationRemoveAgent   taskOperation = "remove agent"
	taskOperationRetryCreation taskOperation = "retry creation"
)

func (o taskOperation) progressLabel() string {
	switch o {
	case taskOperationCreate:
		return "being created"
	case taskOperationDelete:
		return "deleting the task"
	case taskOperationReconnect:
		return "reconnecting its session"
	case taskOperationRemoveAgent:
		return "removing an agent"
	case taskOperationRetryCreation:
		return "retrying task creation"
	default:
		return "running another operation"
	}
}

type taskOperationInProgressError struct {
	TaskID string
	Active taskOperation
}

func (e *taskOperationInProgressError) Error() string {
	return fmt.Sprintf(
		"task %q is already %s; wait for it to finish before trying again",
		e.TaskID,
		e.Active.progressLabel(),
	)
}

func (e *taskOperationInProgressError) Unwrap() error {
	return ErrTaskOperationInProgress
}

type activeTaskOperation struct {
	done chan struct{}
	err  error
	kind taskOperation
}

// taskOperationCoordinator owns the invariant that only one Task lifecycle
// mutation runs for a Task at a time. Matching idempotent operations may join
// the active operation; mutations for different Tasks remain independent.
type taskOperationCoordinator struct {
	mu     sync.Mutex
	active map[string]*activeTaskOperation
}

func newTaskOperationCoordinator() *taskOperationCoordinator {
	return &taskOperationCoordinator{active: make(map[string]*activeTaskOperation)}
}

func (c *taskOperationCoordinator) Run(
	ctx context.Context,
	taskID string,
	kind taskOperation,
	coalesce bool,
	run func(context.Context) error,
) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return run(ctx)
	}

	c.mu.Lock()
	if active := c.active[taskID]; active != nil && coalesce && active.kind == kind {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-active.done:
			return active.err
		}
	}
	end, err := c.beginLocked(taskID, kind)
	c.mu.Unlock()
	if err != nil {
		return err
	}

	err = run(ctx)
	end(err)

	return err
}

// Begin makes kind the task's running operation until the returned function is
// called with the operation's result. It is for an operation that cannot run
// inside Run: a new task's creation, which must hold its task from before the
// task's record is saved. Begin refuses a task that has an operation running.
func (c *taskOperationCoordinator) Begin(taskID string, kind taskOperation) (func(error), error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return func(error) {}, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	return c.beginLocked(taskID, kind)
}

func (c *taskOperationCoordinator) beginLocked(taskID string, kind taskOperation) (func(error), error) {
	if active := c.active[taskID]; active != nil {
		return nil, &taskOperationInProgressError{TaskID: taskID, Active: active.kind}
	}

	active := &activeTaskOperation{done: make(chan struct{}), kind: kind}
	c.active[taskID] = active
	return func(err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		active.err = err
		delete(c.active, taskID)
		close(active.done)
	}, nil
}
