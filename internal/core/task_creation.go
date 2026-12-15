package core

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	slugpkg "github.com/BaronBonet/rig/internal/pkg/slug"
)

// taskCreation is the Task creation module: it turns a prompt or pull request
// source into a persisted task record, an isolated worktree, a prepared
// workspace, and a started provider session, reporting coarse-grained
// progress along the way. It saves each step on the task's record as the step
// starts, so every reader of the record sees where the creation is. Failed
// creations persist the failed step and are retryable from that step. A
// creation is its task's running Task operation, so nothing else acts on the
// task until it is ready or failed. A new task's Launch choice becomes its
// Launch provider's Launch default.
type taskCreation struct {
	tasks       TaskRepository
	gitWorktree GitWorktreeClient
	userConfig  UserConfigStore
	// repos resolves a target repository given by name.
	repos      *knownRepos
	launcher   *sessionLauncher
	operations *taskOperationCoordinator
	// saveMu serializes reserving workspace names, including for queued tasks.
	saveMu sync.Mutex
}

func newTaskCreation(
	tasks TaskRepository,
	gitWorktree GitWorktreeClient,
	userConfig UserConfigStore,
	repos *knownRepos,
	launcher *sessionLauncher,
	operations *taskOperationCoordinator,
) *taskCreation {
	return &taskCreation{
		tasks:       tasks,
		gitWorktree: gitWorktree,
		userConfig:  userConfig,
		repos:       repos,
		launcher:    launcher,
		operations:  operations,
	}
}

type taskCreationStepAction struct {
	step TaskCreateProgressStep
	// run runs the step. A step that succeeds may return a notice: something
	// the creation's caller should know that does not fail the creation.
	run func(context.Context) (string, error)
}

// CreateTaskStream creates a new task and streams progress events followed by
// exactly one terminal result event. The stream lifetime is owned by ctx.
func (c *taskCreation) CreateTaskStream(
	ctx context.Context,
	input CreateTaskInput,
) (<-chan TaskCreateEvent, error) {
	return c.taskCreateEventStream(
		ctx,
		func(ctx context.Context, reporter TaskCreateProgressReporter) (*Task, string, error) {
			return c.createTask(ctx, input, reporter)
		},
	)
}

// RetryTaskCreationStream resumes a failed task creation and streams the same
// progress milestones as initial creation, followed by exactly one terminal
// result event.
func (c *taskCreation) RetryTaskCreationStream(
	ctx context.Context,
	taskID string,
	existingBranch ExistingBranchAction,
) (<-chan TaskCreateEvent, error) {
	return c.taskCreateEventStream(
		ctx,
		func(ctx context.Context, reporter TaskCreateProgressReporter) (*Task, string, error) {
			return c.retryTaskCreation(ctx, taskID, existingBranch, reporter)
		},
	)
}

// CreateTaskWithProgress creates a new task while reporting coarse-grained
// creation milestones to the provided reporter when non-nil. It drops the
// creation's notice, which CreateTaskStream carries.
func (c *taskCreation) CreateTaskWithProgress(
	ctx context.Context,
	input CreateTaskInput,
	reporter TaskCreateProgressReporter,
) (*Task, error) {
	task, _, err := c.createTask(ctx, input, reporter)
	return task, err
}

// createTask creates a new task, reporting its steps to reporter when
// non-nil. Besides the task it returns the creation's notice: what the caller
// of a creation that succeeded should know about it, or "".
func (c *taskCreation) createTask(
	ctx context.Context,
	input CreateTaskInput,
	reporter TaskCreateProgressReporter,
) (*Task, string, error) {
	input, err := normalizeTaskLaunchChoice(input)
	if err != nil {
		return nil, "", err
	}

	repoCtx, err := c.targetRepo(ctx, input)
	if err != nil {
		return nil, "", err
	}

	provider, providerClient, err := c.launcher.resolveProvider(ctx, input.Provider)
	if err != nil {
		return nil, "", err
	}
	c.saveLaunchDefault(ctx, input)

	if input.Source.PullRequest != nil {
		return c.createTaskFromPullRequest(ctx, repoCtx, provider, input, reporter)
	}

	return c.createTaskFromPrompt(ctx, repoCtx, provider, providerClient, input, reporter)
}

// saveLaunchDefault makes a new task's Launch choice, even an empty one, its
// Launch provider's Launch default, as the provider CLIs keep the last model
// picked. Only a creation that asks to remember its choice, as the TUI's Task
// draft does, and whose input names its provider saves one: a task from the
// CLI makes no choice of model, and a task that falls to the Default provider
// made no choice for it, which is also why normalizeTaskLaunchChoice refuses
// a choice without an explicit provider.
//
// It runs once the provider is resolved and before the long creation steps,
// so the next task starts from it whatever becomes of this one, and retries,
// which make no new choice, never run it. Saving is best-effort and its error
// is dropped: the default is a convenience, and must never fail or block
// creating a task.
func (c *taskCreation) saveLaunchDefault(ctx context.Context, input CreateTaskInput) {
	if c.userConfig == nil || !input.RememberLaunchChoice || input.Provider == "" {
		return
	}
	choice := LaunchChoice{Model: input.Model, ReasoningLevel: input.ReasoningLevel}
	_ = c.userConfig.SaveLaunchDefault(ctx, input.Provider, choice)
}

// RetryTaskCreationWithProgress resumes a failed task creation from its
// recorded failed step while reporting the same progress milestones as
// initial creation. It drops the retry's notice, which
// RetryTaskCreationStream carries.
func (c *taskCreation) RetryTaskCreationWithProgress(
	ctx context.Context,
	taskID string,
	reporter TaskCreateProgressReporter,
) (*Task, error) {
	task, _, err := c.retryTaskCreation(ctx, taskID, "", reporter)
	return task, err
}

// retryTaskCreation resumes a failed task creation as the task's running Task
// operation. Besides the task it returns the retry's notice, as createTask
// does.
func (c *taskCreation) retryTaskCreation(
	ctx context.Context,
	taskID string,
	existingBranch ExistingBranchAction,
	reporter TaskCreateProgressReporter,
) (*Task, string, error) {
	var (
		task   *Task
		notice string
	)
	err := c.operations.Run(ctx, taskID, taskOperationRetryCreation, false, func(ctx context.Context) error {
		var runErr error
		task, notice, runErr = c.retryFailedSteps(ctx, taskID, existingBranch, reporter)
		return runErr
	})
	return task, notice, err
}

func (c *taskCreation) retryFailedSteps(
	ctx context.Context,
	taskID string,
	existingBranch ExistingBranchAction,
	reporter TaskCreateProgressReporter,
) (*Task, string, error) {
	task, err := taskByID(ctx, c.tasks, taskID)
	if err != nil {
		return nil, "", err
	}
	if task.CreationStatus != TaskCreationStatusFailed && task.CreationStatus != TaskCreationStatusWaiting {
		return nil, "", fmt.Errorf("task creation is not failed")
	}
	if task.CreationStep == TaskCreateProgressSuggestingName && task.WorktreePath == "" {
		return c.resumePromptTask(ctx, task, reporter)
	}

	// After workspace creation begins, a retry never submits the prompt.
	steps, ok := taskCreationStepsFrom(c.creationSteps(
		task,
		task.RepoRoot,
		func(ctx context.Context) error {
			return c.createPromptWorktree(ctx, task, existingBranch)
		},
		false,
	), task.CreationStep)
	if !ok {
		return nil, "", fmt.Errorf("task creation failed step %q is not retryable", task.CreationStep)
	}
	keepExistingSessionOnRetry(steps)

	notice, err := c.runSteps(ctx, task, reporter, steps)
	return task, notice, err
}

func (c *taskCreation) createTaskFromPrompt(
	ctx context.Context,
	repoCtx RepoContext,
	provider Provider,
	providerClient ProviderClient,
	input CreateTaskInput,
	reporter TaskCreateProgressReporter,
) (*Task, string, error) {
	reportTaskCreateProgress(reporter, TaskCreateProgressSuggestingName, nil)
	suggestion, suggestErr := suggestTaskName(ctx, providerClient, repoCtx.Root, input.Prompt)
	waiting := errors.Is(suggestErr, ErrClaudeCreditExhausted)
	if suggestErr != nil && !waiting {
		return nil, "", suggestErr
	}

	task, endCreation, err := c.saveNewTask(ctx, func(existingTasks []*Task) (*Task, error) {
		now := time.Now().UTC()
		task := &Task{
			ID:             fmt.Sprintf("%d", now.UnixNano()),
			RepoRoot:       repoCtx.Root,
			RepoName:       repoCtx.Name,
			Provider:       provider,
			Prompt:         input.Prompt,
			Model:          input.Model,
			ReasoningLevel: input.ReasoningLevel,
			ParentTaskID:   parentTaskID(input, existingTasks),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if waiting {
			task.CreationStatus = TaskCreationStatusWaiting
			task.CreationStep = TaskCreateProgressSuggestingName
			task.SubmitQueuedPrompt = input.SubmitPrompt
		} else {
			assignPromptTaskWorkspace(task, suggestion, existingTasks)
		}
		return task, nil
	})
	if err != nil {
		return nil, "", err
	}

	if waiting {
		endCreation(nil)
		return task, "", nil
	}
	notice, err := c.createPromptWorkspace(ctx, task, reporter, input.SubmitPrompt)
	endCreation(err)
	return task, notice, err
}

func (c *taskCreation) createPromptWorkspace(
	ctx context.Context,
	task *Task,
	reporter TaskCreateProgressReporter,
	submitPrompt bool,
) (string, error) {
	return c.runSteps(ctx, task, reporter, c.creationSteps(
		task,
		task.RepoRoot,
		func(ctx context.Context) error {
			return c.createPromptWorktree(ctx, task, "")
		},
		submitPrompt,
	))
}

// createPromptWorktree creates the task's worktree on a new branch. A branch
// of the task's name may exist already, as one a removed task left: then
// existingBranch says whether to delete it or to move the task to a free
// name, and with neither the creation fails with ErrBranchExists.
func (c *taskCreation) createPromptWorktree(
	ctx context.Context,
	task *Task,
	existingBranch ExistingBranchAction,
) error {
	exists, err := c.gitWorktree.BranchExists(ctx, task.RepoRoot, task.BranchName)
	if err != nil {
		return err
	}
	if exists {
		switch existingBranch {
		case ExistingBranchDelete:
			err = c.gitWorktree.DeleteBranch(ctx, task.RepoRoot, task.BranchName)
		case ExistingBranchRename:
			err = c.renameToFreeBranch(ctx, task)
		default:
			err = fmt.Errorf("%w: %s", ErrBranchExists, task.BranchName)
		}
		if err != nil {
			return err
		}
	}
	return c.gitWorktree.CreateTaskWorkspace(ctx, task)
}

// renameToFreeBranch moves the task to the first name after its own, -2, -3
// and on, that no task in its repository has and whose branch does not
// exist, and saves it. Its display name stays.
func (c *taskCreation) renameToFreeBranch(ctx context.Context, task *Task) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	tasks, err := c.tasks.ListTasks(ctx)
	if err != nil {
		return err
	}
	taken := taskSlugs(task.RepoRoot, tasks)
	base := slugpkg.FromDisplayName(task.DisplayName)
	for {
		slug := slugpkg.EnsureUnique(base, taken)
		branch := strings.TrimSuffix(task.BranchName, task.Slug) + slug
		exists, err := c.gitWorktree.BranchExists(ctx, task.RepoRoot, branch)
		if err != nil {
			return err
		}
		if !exists {
			repo := RepoContext{Root: task.RepoRoot, Name: task.RepoName}
			task.Slug, task.BranchName = slug, branch
			task.WorktreePath = taskWorktreePath(repo, slug)
			task.TmuxSession = taskSessionName(repo, slug)
			task.UpdatedAt = time.Now().UTC()
			return c.tasks.UpdateTask(ctx, task)
		}
		taken[slug] = struct{}{}
	}
}

func (c *taskCreation) createTaskFromPullRequest(
	ctx context.Context,
	repoCtx RepoContext,
	provider Provider,
	input CreateTaskInput,
	reporter TaskCreateProgressReporter,
) (*Task, string, error) {
	pr := input.Source.PullRequest
	if pr == nil {
		return nil, "", fmt.Errorf("pull request source is required")
	}

	var existingWorktree string
	task, endCreation, err := c.saveNewTask(ctx, func(existingTasks []*Task) (*Task, error) {
		if existingTaskForBranch(existingTasks, repoCtx.Root, pr.BranchName) != nil {
			return nil, fmt.Errorf("PR already has workspace")
		}

		var err error
		existingWorktree, err = c.gitWorktree.BranchWorktree(ctx, repoCtx.Root, pr.BranchName)
		if err != nil {
			return nil, err
		}
		if existingWorktree == repoCtx.Root {
			return nil, fmt.Errorf("PR branch is checked out in the main checkout")
		}

		taskSlug := uniqueTaskSlug(repoCtx.Root, pr.BranchName, existingTasks)
		task := newPullRequestTaskRecord(
			repoCtx,
			provider,
			prDisplayName(*pr),
			taskSlug,
			pr.BranchName,
		)
		if existingWorktree != "" {
			// The branch is in a worktree no task has, such as one a removed task left: the task takes it over.
			task.WorktreePath = existingWorktree
		}
		task.Model = input.Model
		task.ReasoningLevel = input.ReasoningLevel
		task.ParentTaskID = parentTaskID(input, existingTasks)
		return task, nil
	})
	if err != nil {
		return nil, "", err
	}

	createWorktree := func(ctx context.Context) error {
		return c.gitWorktree.CreateTaskWorkspaceFromPullRequest(ctx, task, pr.Number)
	}
	if existingWorktree != "" {
		createWorktree = nil
	}
	steps := c.creationSteps(task, repoCtx.Root, createWorktree, input.SubmitPrompt)
	notice, err := c.runSteps(ctx, task, reporter, steps)
	endCreation(err)
	return task, notice, err
}

// saveNewTask saves the task newTask makes from the tasks saved so far. It
// lets one creation at a time list, pick and save, as creations run at once
// and two picking from the same list could take the same slug, and so the
// same branch, worktree and session.
//
// It makes the creation the task's running Task operation before it saves the
// record, so no other operation, such as a Reconnect from a TUI that lists the
// new task, can take the task first. The caller ends the operation by calling
// the returned function with the creation's result.
func (c *taskCreation) saveNewTask(
	ctx context.Context,
	newTask func(existingTasks []*Task) (*Task, error),
) (*Task, func(error), error) {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	existingTasks, err := c.tasks.ListTasks(ctx)
	if err != nil {
		return nil, nil, err
	}
	task, err := newTask(existingTasks)
	if err != nil {
		return nil, nil, err
	}
	endCreation, err := c.operations.Begin(task.ID, taskOperationCreate)
	if err != nil {
		return nil, nil, err
	}
	if err := c.tasks.CreateTask(ctx, task); err != nil {
		endCreation(err)
		return nil, nil, err
	}
	return task, endCreation, nil
}

// creationSteps returns the retryable steps that turn a task record into a
// ready task. submitPrompt submits the task's prompt once it is pasted into
// the session's agent; only an initial creation that asked for it sets it. A
// nil createWorktree means the task's worktree exists already: it is neither
// created nor seeded, as seeding replaces the files it copies. Starting the
// session is the step with a notice: what became of the task's prompt when it
// did not reach the agent as asked.
func (c *taskCreation) creationSteps(
	task *Task,
	repoRoot string,
	createWorktree func(context.Context) error,
	submitPrompt bool,
) []taskCreationStepAction {
	return []taskCreationStepAction{
		{
			step: TaskCreateProgressCreatingWorktree,
			run: func(ctx context.Context) (string, error) {
				if createWorktree == nil {
					return "", nil
				}
				if err := createWorktree(ctx); err != nil {
					return "", fmt.Errorf("create worktree: %w", err)
				}
				return "", nil
			},
		},
		{
			step: TaskCreateProgressPreparingWorkspace,
			run: func(ctx context.Context) (string, error) {
				return "", c.launcher.prepareWorkspace(ctx, task, repoRoot, createWorktree != nil)
			},
		},
		{
			step: TaskCreateProgressStartingSession,
			run: func(ctx context.Context) (string, error) {
				return c.launcher.startSession(ctx, task, submitPrompt)
			},
		},
	}
}

// keepExistingSessionOnRetry lets a retried task finish when its Session
// exists by the time retry starts it: the failed attempt left it, or Enter
// reconnected it since, so the task's agent already runs there. Retry then
// neither launches into it nor prefills the prompt.
func keepExistingSessionOnRetry(steps []taskCreationStepAction) {
	for i := range steps {
		if steps[i].step != TaskCreateProgressStartingSession {
			continue
		}
		start := steps[i].run
		steps[i].run = func(ctx context.Context) (string, error) {
			notice, err := start(ctx)
			if errors.Is(err, ErrTaskSessionExists) {
				return "", nil
			}
			return notice, err
		}
	}
}

func taskCreationStepsFrom(
	steps []taskCreationStepAction,
	step TaskCreateProgressStep,
) ([]taskCreationStepAction, bool) {
	for index, action := range steps {
		if action.step == step {
			return steps[index:], true
		}
	}
	return nil, false
}

// runSteps runs a creation's steps in order, then marks its task ready, and
// returns the notices of its steps for the creation's caller. It saves each
// step on the task's record before running it, so the record says where the
// creation is while it runs, and where it stopped when the daemon stops
// before it ends. A step that fails marks the task failed at that step.
//
// A save that fails ends the creation, which marks the task failed like a
// step that fails: left as being created, with no creation running, the task
// would take no retry. A step that could not be saved does not run and is the
// one a retry starts from. A task that could not be saved as ready fails at
// its last step, starting the session, whose retry keeps the Session that runs
// and marks the task ready.
func (c *taskCreation) runSteps(
	ctx context.Context,
	task *Task,
	reporter TaskCreateProgressReporter,
	steps []taskCreationStepAction,
) (string, error) {
	var (
		step    TaskCreateProgressStep
		notices []string
	)
	for _, action := range steps {
		step = action.step
		reportTaskCreateProgress(reporter, step, task)
		if err := c.markStep(ctx, task, step); err != nil {
			return "", c.markFailed(ctx, task, step, fmt.Errorf("save creation step: %w", err))
		}
		notice, err := action.run(ctx)
		if err != nil {
			return "", c.markFailed(ctx, task, step, err)
		}
		if notice != "" {
			notices = append(notices, notice)
		}
	}

	if err := c.markReady(ctx, task); err != nil {
		return "", c.markFailed(ctx, task, step, fmt.Errorf("save task as ready: %w", err))
	}
	return strings.Join(notices, "; "), nil
}

func reportTaskCreateProgress(reporter TaskCreateProgressReporter, step TaskCreateProgressStep, task *Task) {
	if reporter == nil {
		return
	}

	reporter.ReportTaskCreateProgress(step, task)
}

// taskCreateChanReporter bridges the workflow's progress reporter onto a
// TaskCreateEvent channel without blocking past ctx cancellation.
type taskCreateChanReporter struct {
	ctx    context.Context
	events chan<- TaskCreateEvent
}

func (r taskCreateChanReporter) ReportTaskCreateProgress(step TaskCreateProgressStep, task *Task) {
	progress := &TaskCreateProgressEvent{Step: step}
	if task != nil {
		// A copy, as the creation goes on changing its task while the event is
		// sent.
		snapshot := *task
		progress.Task = &snapshot
	}
	select {
	case <-r.ctx.Done():
	case r.events <- TaskCreateEvent{Progress: progress}:
	}
}

func (c *taskCreation) taskCreateEventStream(
	ctx context.Context,
	run func(context.Context, TaskCreateProgressReporter) (*Task, string, error),
) (<-chan TaskCreateEvent, error) {
	events := make(chan TaskCreateEvent, 8)

	go func() {
		defer close(events)

		task, notice, err := run(ctx, taskCreateChanReporter{ctx: ctx, events: events})
		terminal := TaskCreateEvent{Task: task, Notice: notice}
		if err != nil {
			terminal = TaskCreateEvent{Err: err, Task: task}
		}
		select {
		case <-ctx.Done():
		case events <- terminal:
		}
	}()

	return events, nil
}

// normalizeTaskLaunchChoice trims and checks a new task's Launch choice, as
// normalizeLaunchChoice does. A choice also needs an explicit provider: it was
// chosen for that provider's CLI, and must not fall to the Default provider.
func normalizeTaskLaunchChoice(input CreateTaskInput) (CreateTaskInput, error) {
	choice := LaunchChoice{
		Model:          strings.TrimSpace(input.Model),
		ReasoningLevel: strings.TrimSpace(input.ReasoningLevel),
	}
	if !choice.IsZero() && strings.TrimSpace(string(input.Provider)) == "" {
		return input, fmt.Errorf("a model or reasoning level needs an explicit provider")
	}
	choice, err := normalizeLaunchChoice(choice)
	if err != nil {
		return input, err
	}
	input.Model, input.ReasoningLevel = choice.Model, choice.ReasoningLevel
	return input, nil
}

// normalizeLaunchChoice trims a Launch model and Launch reasoning level and
// checks them, for a new task and for a Launch default alike. Each is passed to the
// provider CLI as one argument, so neither may hold whitespace or control
// characters, nor start with "-", which the CLI would read as a flag. They are
// not checked against the provider's models: the CLI does that at launch, and
// a cached model list may be stale.
func normalizeLaunchChoice(choice LaunchChoice) (LaunchChoice, error) {
	choice.Model = strings.TrimSpace(choice.Model)
	choice.ReasoningLevel = strings.TrimSpace(choice.ReasoningLevel)
	if err := checkLaunchChoiceValue("model", choice.Model); err != nil {
		return choice, err
	}
	if err := checkLaunchChoiceValue("reasoning level", choice.ReasoningLevel); err != nil {
		return choice, err
	}
	return choice, nil
}

// checkLaunchChoiceValue checks that value reaches the provider CLI as one
// argument, and as the value of its flag rather than as another flag.
func checkLaunchChoiceValue(name string, value string) error {
	if strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("%s %q must not contain whitespace or control characters", name, value)
	}
	if strings.HasPrefix(value, "-") {
		return fmt.Errorf("%s %q must not start with a dash, which the provider CLI reads as a flag", name, value)
	}
	return nil
}

func suggestTaskName(
	ctx context.Context,
	providerClient ProviderClient,
	repoRoot string,
	prompt string,
) (TaskSuggestion, error) {
	suggestion, err := providerClient.SuggestTaskName(ctx, repoRoot, prompt)
	if err != nil {
		return TaskSuggestion{}, fmt.Errorf("suggest task name: %w", err)
	}

	suggestion.Name = suggestion.DisplayName()
	if suggestion.Name == "" {
		return TaskSuggestion{}, fmt.Errorf("suggest task name: empty task name")
	}

	return suggestion, nil
}

func (c *taskCreation) markStep(
	ctx context.Context,
	task *Task,
	step TaskCreateProgressStep,
) error {
	task.CreationStatus = TaskCreationStatusCreating
	task.CreationStep = step
	task.CreationError = ""
	task.UpdatedAt = time.Now().UTC()
	return c.tasks.UpdateTask(ctx, task)
}

func (c *taskCreation) markFailed(
	ctx context.Context,
	task *Task,
	step TaskCreateProgressStep,
	cause error,
) error {
	if err := c.saveFailed(ctx, task, step, cause); err != nil {
		return fmt.Errorf("%w; persist task creation failure: %w", cause, err)
	}
	return cause
}

// saveFailed saves the task as failed at step, with cause as its creation
// error.
func (c *taskCreation) saveFailed(
	ctx context.Context,
	task *Task,
	step TaskCreateProgressStep,
	cause error,
) error {
	task.CreationStatus = TaskCreationStatusFailed
	task.CreationStep = step
	if cause != nil {
		task.CreationError = cause.Error()
	}
	task.UpdatedAt = time.Now().UTC()
	return c.tasks.UpdateTask(ctx, task)
}

// errCreationCutOff is the creation error of a task whose creation was still
// running when the daemon stopped.
var errCreationCutOff = errors.New("the rig daemon stopped while the task was being created")

// failUnfinished marks failed every task whose record says it is being
// created. The daemon runs it as it starts, once it is the only daemon and
// before it serves, so before any creation can run: the creation of such a
// task ended with the daemon that ran it, so nothing would finish it, and it
// could not be retried while it is not failed. Each task fails at the step it
// was at, which a retry resumes from. A task that cannot be saved does not
// keep the others from failing.
func (c *taskCreation) failUnfinished(ctx context.Context) []error {
	tasks, err := c.tasks.ListTasks(ctx)
	if err != nil {
		return []error{fmt.Errorf("list tasks for unfinished task creations: %w", err)}
	}

	var errs []error
	for _, task := range tasks {
		if task == nil || task.CreationStatus != TaskCreationStatusCreating {
			continue
		}
		step, stepErr := c.unfinishedStep(ctx, task)
		if stepErr != nil {
			errs = append(errs, fmt.Errorf("find the step to retry task %s from: %w", task.ID, stepErr))
		}
		if saveErr := c.saveFailed(ctx, task, step, errCreationCutOff); saveErr != nil {
			errs = append(errs, fmt.Errorf("fail task %s unfinished creation: %w", task.ID, saveErr))
		}
	}
	return errs
}

// unfinishedStep is the step a task whose creation was cut off is retried
// from: the one its record names. A record names none when an older Rig made
// it, or when its creation was cut off before its first step.
//
// A task without a step that has ever had an agent session has been used: an
// older Rig showed it as an ordinary task, which its user could reconnect and
// work in. Its retry starts at starting the session, which only starts the
// Session if it is missing. An earlier step would seed its worktree again,
// replacing files there, and run the setup script over the work in it.
//
// Any other task without a step is retried from preparing the workspace when
// its branch has a worktree and from creating the worktree otherwise, as git
// refuses to create a worktree that exists and a retry from there could never
// succeed.
//
// When a lookup fails, the error says why and the step is the one whose retry
// changes least: starting the session when the agent sessions cannot be read,
// and creating the worktree when git cannot say.
func (c *taskCreation) unfinishedStep(ctx context.Context, task *Task) (TaskCreateProgressStep, error) {
	if task.CreationStep != "" {
		return task.CreationStep, nil
	}

	agentSession, err := c.tasks.LatestAgentSession(ctx, task.ID)
	if err != nil {
		return TaskCreateProgressStartingSession, fmt.Errorf("read its agent sessions: %w", err)
	}
	if agentSession != nil {
		return TaskCreateProgressStartingSession, nil
	}

	worktree, err := c.gitWorktree.BranchWorktree(ctx, task.RepoRoot, task.BranchName)
	if err != nil {
		return TaskCreateProgressCreatingWorktree, fmt.Errorf("find its branch's worktree: %w", err)
	}
	if worktree != "" {
		return TaskCreateProgressPreparingWorkspace, nil
	}
	return TaskCreateProgressCreatingWorktree, nil
}

func (c *taskCreation) markReady(ctx context.Context, task *Task) error {
	task.CreationStatus = TaskCreationStatusReady
	task.CreationStep = ""
	task.CreationError = ""
	task.UpdatedAt = time.Now().UTC()
	return c.tasks.UpdateTask(ctx, task)
}

func assignPromptTaskWorkspace(task *Task, suggestion TaskSuggestion, existingTasks []*Task) {
	repo := RepoContext{Root: task.RepoRoot, Name: task.RepoName}
	task.Slug = uniqueTaskSlug(repo.Root, suggestion.Name, existingTasks)
	task.DisplayName = suggestion.Name
	task.BranchName = branchNameForTask(task.Slug, suggestion.BranchType)
	task.WorktreePath = taskWorktreePath(repo, task.Slug)
	task.TmuxSession = taskSessionName(repo, task.Slug)
	task.CreationStatus = TaskCreationStatusCreating
}

func newPullRequestTaskRecord(
	repoCtx RepoContext,
	provider Provider,
	displayName string,
	taskSlug string,
	branchName string,
) *Task {
	now := time.Now().UTC()
	taskID := fmt.Sprintf("%d", now.UnixNano())

	return &Task{
		ID:             taskID,
		Slug:           taskSlug,
		DisplayName:    displayName,
		RepoRoot:       repoCtx.Root,
		RepoName:       repoCtx.Name,
		BranchName:     strings.TrimSpace(branchName),
		WorktreePath:   taskWorktreePath(repoCtx, taskSlug),
		TmuxSession:    taskSessionName(repoCtx, taskSlug),
		Provider:       provider,
		CreationStatus: TaskCreationStatusCreating,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
}

func branchNameForTask(taskSlug string, branchType string) string {
	return TaskSuggestion{BranchType: branchType}.BranchTypeOrDefault() + "/" + taskSlug
}

func taskWorktreePath(repoCtx RepoContext, taskSlug string) string {
	return filepath.Join(filepath.Dir(repoCtx.Root), taskRuntimeStem(repoCtx, taskSlug))
}

func taskSessionName(repoCtx RepoContext, taskSlug string) string {
	return taskRuntimeStem(repoCtx, taskSlug)
}

func taskRuntimeStem(repoCtx RepoContext, taskSlug string) string {
	return repoCtx.Name + "_" + taskSlug
}

func uniqueTaskSlug(repoRoot string, raw string, tasks []*Task) string {
	return slugpkg.EnsureUnique(slugpkg.FromDisplayName(raw), taskSlugs(repoRoot, tasks))
}

// taskSlugs returns the slugs the named tasks in the repository at repoRoot
// hold.
func taskSlugs(repoRoot string, tasks []*Task) map[string]struct{} {
	existing := make(map[string]struct{})
	for _, task := range tasks {
		if task == nil || task.RepoRoot != repoRoot || task.CreationStep == TaskCreateProgressSuggestingName {
			continue
		}
		slug := strings.TrimSpace(task.Slug)
		if slug == "" {
			slug = slugpkg.FromDisplayName(task.DisplayName)
		}
		existing[slug] = struct{}{}
	}
	return existing
}

func existingTaskForBranch(tasks []*Task, repoRoot string, branchName string) *Task {
	for _, task := range tasks {
		if task == nil {
			continue
		}
		if task.RepoRoot == repoRoot && task.BranchName == branchName {
			return task
		}
	}
	return nil
}

func prDisplayName(pr RepoPullRequest) string {
	title := strings.TrimSpace(pr.Title)
	if title != "" {
		return title
	}
	return strings.TrimSpace(pr.BranchName)
}
