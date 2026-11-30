package tui

import (
	"errors"
	"testing"

	"github.com/BaronBonet/rig/internal/core"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
)

// repoTask is a ready task in /tmp/repo.
func repoTask(id string, name string) *core.Task {
	return &core.Task{ID: id, DisplayName: name, RepoRoot: "/tmp/repo", RepoName: "repo", Provider: core.ProviderCodex}
}

// creatingRepoTask is a task in /tmp/repo whose creation is under way.
func creatingRepoTask(id string, name string) *core.Task {
	task := repoTask(id, name)
	task.CreationStatus = core.TaskCreationStatusCreating
	return task
}

func creationProgress(id int, step core.TaskCreateProgressStep, task *core.Task) tea.Msg {
	return taskCreateEventMsg{creation: id, event: core.TaskCreateEvent{
		Progress: &core.TaskCreateProgressEvent{Step: step, Task: task},
	}}
}

func update(t *testing.T, m model, msg tea.Msg) model {
	t.Helper()
	next, _ := m.Update(msg)
	return asModel(t, next)
}

func TestModel_CreationRowShowsItsStepThenItsTasksName(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{repoTask("task-1", "first task")}
	m := newLoadedModel(frontend)
	id := m.addCreationRow("/tmp/repo", core.Task{Provider: core.ProviderCodex, Prompt: "fix the retry loop"})
	layout := taskRowLayoutFor(100)

	// Until it is named, the row shows only its step, under its repository.
	require.Equal(t, 1, m.selected)
	require.Contains(t, rowContent(m.renderRow(1, m.rows[1], layout)), "creating task")
	m = update(t, m, creationProgress(id, core.TaskCreateProgressSuggestingName, nil))
	require.Contains(t, rowContent(m.renderRow(1, m.rows[1], layout)), "suggesting name")

	m = update(t, m, creationProgress(
		id, core.TaskCreateProgressCreatingWorktree, creatingRepoTask("task-2", "retry loop fix"),
	))

	row := m.selectedRow()
	require.Equal(t, "task-2", row.task.ID)
	require.NotNil(t, row.creating)
	require.Contains(t, rowContent(m.renderRow(1, *row, layout)), "retry loop fix  creating worktree")
	require.Contains(t, stripANSI(m.selectedTaskDetailView()), "Creating worktree")
}

func TestModel_TwoCreationsFinishIndependently(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{repoTask("task-1", "first task")}
	m := newLoadedModel(frontend)
	first := m.addCreationRow("/tmp/repo", core.Task{})
	second := m.addCreationRow("/tmp/repo", core.Task{})
	require.Len(t, m.rows, 3)
	require.Equal(t, 2, m.selected)

	m = update(t, m, taskCreateEventMsg{creation: second, event: core.TaskCreateEvent{
		Task: repoTask("task-3", "second task"),
	}})

	require.Equal(t, -1, m.creationRow(second))
	require.Equal(t, "task-3", m.rows[2].task.ID)
	require.Nil(t, m.rows[2].creating)
	require.Equal(t, first, m.rows[1].creating.id)
	require.Equal(t, "task-3", m.selectedRow().task.ID)

	m = update(t, m, taskCreateEventMsg{creation: first, event: core.TaskCreateEvent{Err: errors.New("boom")}})

	require.ErrorContains(t, m.err, "boom")
	require.Len(t, m.rows, 2)
	require.Equal(t, "task-3", m.selectedRow().task.ID)
	require.False(t, m.anyWorking())
}

func TestModel_ReloadKeepsCreationRows(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{repoTask("task-1", "first task")}
	m := newLoadedModel(frontend)
	unnamed := m.addCreationRow("/tmp/repo", core.Task{})
	named := m.addCreationRow("/tmp/repo", core.Task{})
	m.advanceCreation(named, core.TaskCreateProgressEvent{
		Step: core.TaskCreateProgressCreatingWorktree,
		Task: creatingRepoTask("task-2", "named task"),
	})

	m = update(t, m, tasksLoadedMsg{tasks: []*core.Task{
		repoTask("task-1", "first task"),
		creatingRepoTask("task-2", "named task"),
	}})

	// The named creation goes on on its task's reloaded row, and the unnamed
	// one keeps its own row.
	require.Len(t, m.rows, 3)
	require.Equal(t, "task-2", m.rows[1].task.ID)
	require.Equal(t, named, m.rows[1].creating.id)
	require.Equal(t, core.TaskCreateProgressCreatingWorktree, m.rows[1].creating.step)
	require.Equal(t, unnamed, m.rows[2].creating.id)
	require.Equal(t, 1, m.selected)
}

// A reload can list a new task before the progress that names its row.
func TestModel_CreationTakesOverTheRowAReloadGaveItsTask(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{repoTask("task-1", "first task")}
	m := newLoadedModel(frontend)
	id := m.addCreationRow("/tmp/repo", core.Task{})
	m = update(t, m, tasksLoadedMsg{tasks: []*core.Task{
		repoTask("task-1", "first task"),
		creatingRepoTask("task-2", "new task"),
	}})
	require.Len(t, m.rows, 3)

	m = update(
		t,
		m,
		creationProgress(id, core.TaskCreateProgressCreatingWorktree, creatingRepoTask("task-2", "new task")),
	)

	require.Len(t, m.rows, 2)
	require.Equal(t, "task-2", m.rows[1].task.ID)
	require.Equal(t, id, m.rows[1].creating.id)
	require.Equal(t, 1, m.selected)
}

func TestModel_CreationRowGoesUnderTheRepositoryHoldingItsCwd(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoRoot: "/src/app", RepoName: "app", WorktreePath: "/src/app_feature"},
		{ID: "task-2", RepoRoot: "/src/api", RepoName: "api"},
	}
	m := newLoadedModel(frontend)

	for cwd, want := range map[string][2]string{
		"/src/app":           {"/src/app", "app"},
		"/src/app/internal":  {"/src/app", "app"},
		"/src/app_feature/x": {"/src/app", "app"},
		"/src/api":           {"/src/api", "api"},
		"/src/apple":         {"/src/apple", "apple"},
	} {
		root, name := m.creationRepo(cwd)
		require.Equal(t, want, [2]string{root, name}, cwd)
	}
}

// A retry that ends without a task, refused or cut off, leaves the failed
// task's row as it was, ready to retry again.
func TestModel_RetryEndingWithoutATaskKeepsTheFailedRow(t *testing.T) {
	for name, end := range map[string]func(id int) tea.Msg{
		"stream refused": func(id int) tea.Msg {
			return taskCreateStreamStartFailedMsg{creation: id, err: errors.New("operation in progress")}
		},
		"error only": func(id int) tea.Msg {
			return taskCreateEventMsg{creation: id, event: core.TaskCreateEvent{Err: errors.New("operation in progress")}}
		},
		"stream closed": func(id int) tea.Msg { return taskCreateStreamClosedMsg{creation: id} },
	} {
		t.Run(name, func(t *testing.T) {
			failed := repoTask("task-2", "failed task")
			failed.CreationStatus = core.TaskCreationStatusFailed
			failed.CreationStep = core.TaskCreateProgressPreparingWorkspace
			frontend := newFrontendHarness()
			frontend.listTasks = []*core.Task{repoTask("task-1", "first task"), failed}
			m := newLoadedModel(frontend)
			require.True(t, m.selectRow("task-2"))

			m = update(t, m, tea.KeyPressMsg{Text: "R"})
			require.NotNil(t, m.selectedRow().creating)
			m = update(t, m, end(m.selectedRow().creating.id))

			require.Error(t, m.err)
			require.Len(t, m.rows, 2)
			row := m.selectedRow()
			require.Equal(t, "task-2", row.task.ID)
			require.Nil(t, row.creating)
			symbol, _ := m.taskRowSymbol(*row)
			require.Equal(t, iconFailed, symbol)
		})
	}
}

func TestModel_RetryWaitsWhileASessionOpens(t *testing.T) {
	failed := repoTask("task-1", "failed task")
	failed.CreationStatus = core.TaskCreationStatusFailed
	failed.CreationStep = core.TaskCreateProgressPreparingWorkspace
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{failed}
	m := newLoadedModel(frontend)
	m.opening = true

	next, cmd := m.Update(tea.KeyPressMsg{Text: "R"})

	require.Nil(t, cmd)
	require.Nil(t, asModel(t, next).rows[0].creating)
	require.Zero(t, frontend.retryTaskStreamCalls)
}

// taskCreatedElsewhere is a task in /tmp/repo that something other than this
// TUI is creating, as `rig task create` does: only its record says so, with
// the step its creation is at.
func taskCreatedElsewhere(id string, name string, step core.TaskCreateProgressStep) *core.Task {
	task := creatingRepoTask(id, name)
	task.CreationStep = step
	return task
}

// cmdMsgs runs cmd, and each command of a batch, for the messages they yield.
func cmdMsgs(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Msg{msg}
	}
	var msgs []tea.Msg
	for _, batchCmd := range batch {
		msgs = append(msgs, cmdMsgs(batchCmd)...)
	}
	return msgs
}

func TestModel_RowOfATaskCreatedElsewhereShowsItsStep(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		repoTask("task-1", "first task"),
		taskCreatedElsewhere("task-2", "retry loop fix", core.TaskCreateProgressPreparingWorkspace),
	}
	m := newLoadedModel(frontend)
	require.True(t, m.selectRow("task-2"))
	row := *m.selectedRow()
	require.Nil(t, row.creating)

	symbol, _ := m.taskRowSymbol(row)
	require.Equal(t, spinnerFrames[0], symbol)
	text := "retry loop fix  preparing workspace"
	require.Contains(t, rowContent(m.renderRow(1, row, taskRowLayoutFor(100))), text)
	require.GreaterOrEqual(t, m.widestNameArea(), len(text)+len(nameGap))
	require.Contains(t, stripANSI(m.selectedTaskDetailView()), "Preparing workspace")
	require.NotContains(t, stripANSI(m.listKeybindText()), "retry")
	require.True(t, m.anyWorking())
}

// A record without a step, as one is until its creation's first step starts,
// still shows as being created.
func TestModel_RowOfATaskCreatedElsewhereWithoutAStepShowsAsBeingCreated(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{taskCreatedElsewhere("task-1", "retry loop fix", "")}
	m := newLoadedModel(frontend)

	symbol, _ := m.taskRowSymbol(m.rows[0])
	require.Equal(t, spinnerFrames[0], symbol)
	require.Contains(t, rowContent(m.renderRow(0, m.rows[0], taskRowLayoutFor(100))), "retry loop fix  creating task")
}

// Enter on such a row would reconnect a Session the creation has not started
// yet, and so launch the agent without the task's prompt.
func TestModel_RowOfATaskCreatedElsewhereIgnoresEnterCleanupAndRetry(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.attachTaskSessionErr = core.ErrTaskSessionNotFound
	frontend.listTasks = []*core.Task{
		repoTask("task-1", "first task"),
		taskCreatedElsewhere("task-2", "retry loop fix", core.TaskCreateProgressPreparingWorkspace),
	}
	m := newLoadedModel(frontend)
	require.True(t, m.selectRow("task-2"))

	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyEnter}, {Text: "x"}, {Text: "R"}} {
		next, cmd := m.Update(key)
		got := asModel(t, next)
		require.Nil(t, cmd, key.String())
		require.Equal(t, modeBrowse, got.mode, key.String())
		require.False(t, got.opening, key.String())
		require.Nil(t, got.selectedRow().creating, key.String())
	}
	require.Zero(t, frontend.attachTaskSessionCalls)
	require.Zero(t, frontend.reconnectTaskSessionCalls)
	require.Zero(t, frontend.retryTaskStreamCalls)
	require.Empty(t, frontend.deleteTaskIDs)
}

// The periodic reload brings each task's record, so the row of a task created
// elsewhere follows its creation, and becomes an ordinary row once it is over.
func TestModel_ReloadFollowsATaskCreatedElsewhere(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{repoTask("task-1", "first task")}
	m := newLoadedModel(frontend)
	layout := taskRowLayoutFor(100)
	reload := func(m model, task *core.Task) (model, []tea.Msg) {
		next, cmd := m.Update(tasksLoadedMsg{
			tasks:      []*core.Task{repoTask("task-1", "first task"), task},
			background: true,
		})
		return asModel(t, next), cmdMsgs(cmd)
	}

	// The reload that first lists the task starts the spinner its row turns.
	m, msgs := reload(m, taskCreatedElsewhere("task-2", "retry loop fix", core.TaskCreateProgressCreatingWorktree))
	require.Len(t, msgsOfType[spinnerTickMsg](msgs), 1)
	require.True(t, m.spinnerRunning)
	require.Contains(t, rowContent(m.renderRow(1, m.rows[1], layout)), "retry loop fix  creating worktree")
	m = update(t, m, spinnerTickMsg{})
	symbol, _ := m.taskRowSymbol(m.rows[1])
	require.Equal(t, spinnerFrames[1], symbol)

	m, msgs = reload(m, taskCreatedElsewhere("task-2", "retry loop fix", core.TaskCreateProgressPreparingWorkspace))
	require.Empty(t, msgsOfType[spinnerTickMsg](msgs))
	require.Contains(t, rowContent(m.renderRow(1, m.rows[1], layout)), "retry loop fix  preparing workspace")

	t.Run("ready", func(t *testing.T) {
		m, _ := reload(m, repoTask("task-2", "retry loop fix"))
		require.True(t, m.selectRow("task-2"))

		symbol, _ := m.taskRowSymbol(m.rows[1])
		require.Equal(t, iconStatusNone, symbol)
		require.NotContains(t, rowContent(m.renderRow(1, m.rows[1], layout)), "preparing workspace")
		require.False(t, m.anyWorking())
		next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, cmd)
		require.True(t, asModel(t, next).opening)
	})

	t.Run("failed", func(t *testing.T) {
		failed := repoTask("task-2", "retry loop fix")
		failed.CreationStatus = core.TaskCreationStatusFailed
		failed.CreationStep = core.TaskCreateProgressPreparingWorkspace
		failed.CreationError = "setup workspace: setup script failed"
		m, _ := reload(m, failed)
		require.True(t, m.selectRow("task-2"))

		symbol, _ := m.taskRowSymbol(m.rows[1])
		require.Equal(t, iconFailed, symbol)
		require.False(t, m.anyWorking())
		require.Contains(t, stripANSI(m.listKeybindText()), "R retry")
		detail := stripANSI(m.selectedTaskDetailView())
		require.Contains(t, detail, "Failed while preparing workspace")
		require.Contains(t, detail, "setup workspace: setup script failed")
		m = update(t, m, tea.KeyPressMsg{Text: "R"})
		require.NotNil(t, m.selectedRow().creating)
	})
}

// A task first listed while it is being created is tracked from then on, so
// the status its Session's start publishes reaches its row, and shows once the
// task is ready, without a key press.
func TestModel_TaskListedWhileBeingCreatedShowsItsStatusOnceItsSessionStarts(t *testing.T) {
	frontend := newFrontendHarness()
	updates := make(chan core.TaskStatusUpdate, 1)
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{"task-1": updates}
	m := newLoadedModel(frontend)

	next, cmd := m.Update(tasksLoadedMsg{
		tasks: []*core.Task{
			taskCreatedElsewhere("task-1", "retry loop fix", core.TaskCreateProgressStartingSession),
		},
		background: true,
	})
	m = asModel(t, next)
	subscribed := requireMsgType[taskStatusSubscriptionReadyMsg](t, cmdMsgs(cmd))
	require.Equal(t, []string{"task-1"}, frontend.subscribeTaskStatusCalls)
	next, waitCmd := m.Update(subscribed)
	m = asModel(t, next)

	// The creation starts the task's Session, with two agents here so that
	// they show as sub-rows.
	updates <- core.TaskStatusUpdate{
		TaskID: "task-1",
		Phase:  core.TaskStatusPhaseStarting,
		AgentSessions: []core.LiveAgentSession{
			{ID: "agent-1", Provider: core.ProviderCodex},
			{ID: "agent-2", Provider: core.ProviderClaude},
		},
	}
	m = update(t, m, runCmd(t, waitCmd))

	// Its record still says it is being created until the next reload.
	symbol, _ := m.taskRowSymbol(m.rows[0])
	require.Equal(t, spinnerFrames[0], symbol)

	next, cmd = m.Update(tasksLoadedMsg{tasks: []*core.Task{repoTask("task-1", "retry loop fix")}, background: true})
	m = asModel(t, next)
	cmdMsgs(cmd)

	symbol, _ = m.taskRowSymbol(m.rows[0])
	require.Equal(t, iconStatusStarting, symbol)
	require.Len(t, agentSubRows(m.rows[0]), 2)
	require.Equal(t, []string{"task-1"}, frontend.subscribeTaskStatusCalls)
}
