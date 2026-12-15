package core

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const queuedCreationRetryInterval = 5 * time.Minute

// RunTaskCreationQueue retries waiting tasks while the daemon is running. Only
// start it after the daemon has exclusive ownership of the task database.
func (s *service) RunTaskCreationQueue(ctx context.Context) {
	ticker := time.NewTicker(queuedCreationRetryInterval)
	defer ticker.Stop()
	for {
		s.creation.retryQueuedCreations(ctx, s.reportWarning)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *taskCreation) retryQueuedCreations(ctx context.Context, warn func(error)) {
	tasks, err := c.tasks.ListTasks(ctx)
	if err != nil {
		if ctx.Err() == nil {
			warn(fmt.Errorf("list waiting tasks: %w", err))
		}
		return
	}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		if task == nil || task.CreationStatus != TaskCreationStatusWaiting {
			continue
		}
		_, _, err := c.retryTaskCreation(ctx, task.ID, "", nil)
		if err != nil && ctx.Err() == nil && !errors.Is(err, ErrTaskNotFound) &&
			!errors.Is(err, ErrTaskOperationInProgress) {
			warn(fmt.Errorf("create waiting task %s: %w", task.ID, err))
		}
	}
}

func (c *taskCreation) resumePromptTask(
	ctx context.Context, task *Task, reporter TaskCreateProgressReporter,
) (*Task, string, error) {
	reportTaskCreateProgress(reporter, TaskCreateProgressSuggestingName, task)
	nameCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, provider, err := c.launcher.resolveProvider(nameCtx, task.Provider)
	var suggestion TaskSuggestion
	if err == nil {
		suggestion, err = suggestTaskName(nameCtx, provider, task.RepoRoot, task.Prompt)
	}
	if ctx.Err() != nil {
		return task, "", ctx.Err()
	}
	if errors.Is(err, ErrClaudeCreditExhausted) {
		if task.CreationStatus == TaskCreationStatusWaiting {
			return task, "", nil
		}
		task.CreationStatus = TaskCreationStatusWaiting
		task.CreationError = ""
		task.UpdatedAt = time.Now().UTC()
		return task, "", c.tasks.UpdateTask(ctx, task)
	}
	if err != nil {
		return task, "", c.markFailed(ctx, task, TaskCreateProgressSuggestingName, err)
	}

	submitPrompt := task.SubmitQueuedPrompt
	if err := c.reservePromptWorkspace(ctx, task, suggestion); err != nil {
		return task, "", err
	}
	notice, err := c.createPromptWorkspace(ctx, task, reporter, submitPrompt)
	return task, notice, err
}

func (c *taskCreation) reservePromptWorkspace(ctx context.Context, task *Task, suggestion TaskSuggestion) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	tasks, err := c.tasks.ListTasks(ctx)
	if err != nil {
		return err
	}
	named := *task
	assignPromptTaskWorkspace(&named, suggestion, tasks)
	named.SubmitQueuedPrompt = false
	if err := c.markStep(ctx, &named, TaskCreateProgressCreatingWorktree); err != nil {
		return err
	}
	*task = named
	return nil
}
