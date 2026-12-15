package tui

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BaronBonet/rig/internal/core"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestModel_InitLoadsAllTasksAcrossRepos(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			RepoName:    "repo-a",
			DisplayName: "first task",
			Provider:    core.ProviderCodex,
		},
		{
			ID:          "task-2",
			RepoName:    "repo-b",
			DisplayName: "second task",
			Provider:    core.ProviderCodex,
		},
	}

	m := newTestModel(frontend.mock)
	m, msg := initModel(t, m)
	next, _ := m.Update(msg)

	got, ok := next.(model)
	require.True(t, ok)
	require.Len(t, got.rows, 2)
	require.Equal(t, []string{"task-1", "task-2"}, []string{got.rows[0].task.ID, got.rows[1].task.ID})
	require.Equal(t, 1, frontend.listTasksCalls)
}

func TestModel_ViewRendersTaskMetadata(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			RepoName:    "repo-a",
			DisplayName: "first task",
			BranchName:  "feat/first-task",
			Provider:    core.ProviderCodex,
			Model:       "gpt-6-sol",
			CreatedAt:   time.Now().Add(-15 * time.Minute),
		},
	}

	m := newTestModel(frontend.mock)
	m, msg := initModel(t, m)
	next, _ := m.Update(msg)

	got, ok := next.(model)
	require.True(t, ok)

	// Details are hidden by default; expand them with space first.
	next, _ = got.Update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	got, ok = next.(model)
	require.True(t, ok)

	view := stripANSI(got.View().Content)
	require.Contains(t, view, "RIG dev")
	require.Contains(t, view, "n new   m main   r refresh   c copy prompt   space details   x clean   q quit")
	require.Contains(t, view, "first task")
	require.Contains(t, view, "repo-a")
	require.Contains(t, view, "codex")
	require.Contains(t, view, "15m")
	require.Contains(t, view, "\n"+detailGutter+"gpt-6-sol")
}

func TestModel_SpaceTogglesTaskDetailPanel(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			RepoName:    "repo-a",
			DisplayName: "first task",
			BranchName:  "feat/first-task",
			Provider:    core.ProviderCodex,
			Prompt:      "first task prompt",
		},
	}

	m := newTestModel(frontend.mock)
	m, msg := initModel(t, m)
	next, _ := m.Update(msg)
	got, ok := next.(model)
	require.True(t, ok)
	require.NotContains(t, stripANSI(got.View().Content), "PROMPT")

	next, _ = got.Update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	shown, ok := next.(model)
	require.True(t, ok)
	require.Contains(t, stripANSI(shown.View().Content), "PROMPT")

	next, _ = shown.Update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	hidden, ok := next.(model)
	require.True(t, ok)
	require.NotContains(t, stripANSI(hidden.View().Content), "PROMPT")
}

func TestModel_ViewRendersConfiguredVersionInHeader(t *testing.T) {
	frontend := newFrontendHarness()

	m := newModel(frontend.mock, "/tmp/repo", "1.2.3")
	m, msg := initModel(t, m)
	next, _ := m.Update(msg)

	got, ok := next.(model)
	require.True(t, ok)

	view := stripANSI(got.View().Content)
	require.Contains(t, view, "RIG 1.2.3")
}

func TestModel_ViewRendersFailedCreationTaskWithRetryHint(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:             "task-1",
			RepoName:       "repo-a",
			DisplayName:    "first task",
			BranchName:     "feat/first-task",
			Provider:       core.ProviderCodex,
			CreationStatus: core.TaskCreationStatusFailed,
			CreationStep:   core.TaskCreateProgressPreparingWorkspace,
			CreationError:  "setup workspace: docker daemon unavailable",
		},
	}

	m := newLoadedModel(frontend)

	view := stripANSI(m.View().Content)
	require.Contains(t, view, "R retry")
	require.Contains(t, view, iconFailed+" first task")
	require.Contains(t, view, "Failed while preparing workspace")
	require.Contains(t, view, "setup workspace: docker daemon unavailable")
}

func TestModel_ConstrainedViewRendersSessionFailureRetryHint(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:             "task-1",
			RepoName:       "repo-a",
			DisplayName:    "first task",
			BranchName:     "feat/first-task",
			Provider:       core.ProviderCodex,
			CreationStatus: core.TaskCreationStatusFailed,
			CreationStep:   core.TaskCreateProgressStartingSession,
			CreationError:  "start task session: tmux failed",
		},
	}

	m := newLoadedModel(frontend)
	m.width = 120
	m.height = 30

	view := stripANSI(m.View().Content)
	require.Contains(t, view, "R retry")
	require.Contains(t, view, iconFailed+" first task")
	require.Contains(t, view, "Failed while starting session")
}

func TestModel_ViewSplitsTaskOverviewByRepo(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			RepoRoot:    "/tmp/repo-a",
			RepoName:    "repo-a",
			DisplayName: "first task",
			Provider:    core.ProviderCodex,
		},
		{
			ID:          "task-2",
			RepoRoot:    "/tmp/repo-a",
			RepoName:    "repo-a",
			DisplayName: "second task",
			Provider:    core.ProviderCodex,
		},
		{
			ID:          "task-3",
			RepoRoot:    "/tmp/repo-b",
			RepoName:    "repo-b",
			DisplayName: "third task",
			Provider:    core.ProviderCodex,
		},
	}

	m := newTestModel(frontend.mock)
	m, msg := initModel(t, m)
	next, _ := m.Update(msg)

	got, ok := next.(model)
	require.True(t, ok)

	view := stripANSI(got.View().Content)
	require.Less(t, strings.Index(view, "repo-a"), strings.Index(view, "first task"))
	require.Less(t, strings.Index(view, "second task"), strings.Index(view, "repo-b"))
	require.Less(t, strings.Index(view, "repo-b"), strings.Index(view, "third task"))
	require.NotContains(t, view, "/tmp/repo-a")
	require.NotContains(t, view, "/tmp/repo-b")
}

func TestModel_ViewKeepsCreationRowVisibleWhenRowsExceedHeight(t *testing.T) {
	frontend := newFrontendHarness()
	for i := range 20 {
		suffix := strconv.Itoa(i)
		frontend.listTasks = append(frontend.listTasks, &core.Task{
			ID:          "task-" + suffix,
			RepoRoot:    "/tmp/repo",
			RepoName:    "repo",
			DisplayName: "task " + suffix,
			Provider:    core.ProviderCodex,
		})
	}

	m := newLoadedModel(frontend)
	m.width = 96
	m.height = 14
	id := m.addCreationRow("/tmp/repo", core.Task{Provider: core.ProviderCodex})
	m.advanceCreation(id, core.TaskCreateProgressEvent{Step: core.TaskCreateProgressStartingSession})

	view := stripANSI(m.View().Content)
	require.Contains(t, view, "starting session")
	require.LessOrEqual(t, len(strings.Split(view, "\n")), m.height)
}

func TestModel_ViewClearsCreationStepOnceTheTaskIsCreated(t *testing.T) {
	frontend := newFrontendHarness()
	for i := range 20 {
		suffix := strconv.Itoa(i)
		frontend.listTasks = append(frontend.listTasks, &core.Task{
			ID:          "task-" + suffix,
			RepoRoot:    "/tmp/repo",
			RepoName:    "repo",
			DisplayName: "task " + suffix,
			Provider:    core.ProviderCodex,
		})
	}

	m := newLoadedModel(frontend)
	m.width = 96
	m.height = 16
	id := m.addCreationRow("/tmp/repo", core.Task{Provider: core.ProviderCodex})
	m.advanceCreation(id, core.TaskCreateProgressEvent{Step: core.TaskCreateProgressStartingSession})

	next, _ := m.Update(taskCreateEventMsg{creation: id, event: core.TaskCreateEvent{
		Task: &core.Task{
			ID:          "task-new",
			RepoRoot:    "/tmp/repo",
			RepoName:    "repo",
			DisplayName: "new selected task",
			Provider:    core.ProviderCodex,
		},
	}})

	got, ok := next.(model)
	require.True(t, ok)

	require.Equal(t, "task-new", got.selectedRow().task.ID)
	require.Nil(t, got.selectedRow().creating)
	view := stripANSI(got.View().Content)
	require.Contains(t, view, "new selected task")
	require.NotContains(t, view, "starting session")
	require.LessOrEqual(t, len(strings.Split(view, "\n")), got.height)
}

func TestModel_ViewKeepsSelectedTaskDetailsVisibleWhenRowsExceedHeight(t *testing.T) {
	frontend := newFrontendHarness()
	for i := range 20 {
		suffix := strconv.Itoa(i)
		frontend.listTasks = append(frontend.listTasks, &core.Task{
			ID:           "task-" + suffix,
			RepoName:     "repo",
			DisplayName:  "task " + suffix,
			BranchName:   "feat/task-" + suffix,
			WorktreePath: "/tmp/task-" + suffix,
			Provider:     core.ProviderCodex,
			Prompt:       "prompt for task " + suffix,
		})
	}

	m := newLoadedModel(frontend)
	m.width = 96
	m.height = 18
	m.selected = 15

	view := stripANSI(m.View().Content)
	require.Contains(t, view, "PROMPT\n"+detailGutter+"prompt for task 15")
	require.LessOrEqual(t, len(strings.Split(view, "\n")), m.height)
}

func TestModel_ViewRendersTaskListScrollbarWhenRowsExceedHeight(t *testing.T) {
	frontend := newFrontendHarness()
	for i := range 20 {
		suffix := strconv.Itoa(i)
		frontend.listTasks = append(frontend.listTasks, &core.Task{
			ID:          "task-" + suffix,
			RepoName:    "repo",
			DisplayName: "task " + suffix,
			Provider:    core.ProviderCodex,
		})
	}

	m := newLoadedModel(frontend)
	m.width = 96
	m.height = 14

	view := m.View().Content
	require.Contains(t, stripANSI(view), "█")
	for _, line := range strings.Split(view, "\n") {
		require.LessOrEqual(t, lipgloss.Width(line), m.totalWidth(), stripANSI(line))
	}
}

func TestModel_ViewOmitsTaskListScrollbarWhenRowsFitHeight(t *testing.T) {
	frontend := newFrontendHarness()
	for i := range 2 {
		suffix := strconv.Itoa(i)
		frontend.listTasks = append(frontend.listTasks, &core.Task{
			ID:          "task-" + suffix,
			RepoName:    "repo",
			DisplayName: "task " + suffix,
			Provider:    core.ProviderCodex,
		})
	}

	m := newLoadedModel(frontend)
	m.width = 96
	m.height = 32

	require.NotContains(t, stripANSI(m.View().Content), "█")
}

func TestModel_PageKeysMoveSelectionByVisibleTaskPage(t *testing.T) {
	frontend := newFrontendHarness()
	for i := range 20 {
		suffix := strconv.Itoa(i)
		frontend.listTasks = append(frontend.listTasks, &core.Task{
			ID:          "task-" + suffix,
			RepoName:    "repo",
			DisplayName: "task " + suffix,
			Provider:    core.ProviderCodex,
		})
	}

	m := newLoadedModel(frontend)
	m.width = 96
	m.height = 18
	m.selected = 0

	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	pagedDown, ok := next.(model)
	require.True(t, ok)
	require.Greater(t, pagedDown.selected, 1)

	next, _ = pagedDown.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	pagedUp, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, 0, pagedUp.selected)
}

func TestModel_PullRequestsShownInOverviewRowsAndDetailPanel(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			RepoRoot:    "/tmp/repo",
			RepoName:    "repo",
			DisplayName: "auth rewrite",
			BranchName:  "feat/auth",
			Provider:    core.ProviderCodex,
		},
	}
	frontend.taskPullRequests = map[string]core.TaskPullRequests{
		"task-1": {PullRequests: []core.PullRequest{
			{Number: 40, State: core.PRStateMerged, HeadBranch: "feat/auth"},
			{Number: 42, State: core.PRStateOpen, HeadBranch: "feat/auth-2"},
		}},
	}

	frontend.storedTaskPullRequests = map[string]core.TaskPullRequests{
		"task-1": {PullRequests: []core.PullRequest{{Number: 40, State: core.PRStateOpen, HeadBranch: "feat/auth"}}},
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)

	// The pull requests saved last time show first, while the daemon looks
	// them up again.
	msgs := runBatchCmd(t, cmd)
	require.Empty(t, frontend.taskPullRequestsCalls)
	next, cmd = got.Update(requireMsgType[taskPullRequestsLoadedMsg](t, msgs))
	got, ok = next.(model)
	require.True(t, ok)
	require.Equal(t, frontend.storedTaskPullRequests["task-1"].PullRequests, got.rows[0].pullRequests)

	next, _ = got.Update(runCmd(t, cmd))
	got, ok = next.(model)
	require.True(t, ok)

	require.Equal(t, frontend.taskPullRequests["task-1"].PullRequests, got.rows[0].pullRequests)
	require.Equal(t, []string{"task-1"}, frontend.storedTaskPullRequestsCalls)
	require.Equal(t, []string{"task-1"}, frontend.taskPullRequestsCalls)

	// The row shows the pull requests' state symbols and the current one's
	// number; the detail panel names their states.
	view := stripANSI(got.View().Content)
	require.Contains(t, view, "auth rewrite  "+iconDone+iconStatusActive+"#42")
	require.NotContains(t, view, "open")
	got.detailsHidden = false
	view = stripANSI(got.View().Content)
	require.Contains(t, view, "#40 merged  feat/auth")
	require.Contains(t, view, "#42 open    feat/auth-2")
}

func TestModel_AfterLoadUsesSubscriptionsAsInitialStatusSource(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
		{ID: "task-2", RepoName: "repo-b", DisplayName: "second task", Provider: core.ProviderCodex},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate, 1),
		"task-2": make(chan core.TaskStatusUpdate, 1),
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)

	_, ok := next.(model)
	require.True(t, ok)

	msgs := runBatchCmd(t, cmd)
	require.Len(t, msgs, 8)
	require.Empty(t, frontend.latestTaskStatusCalls)
	require.Equal(t, []string{"task-1:60", "task-2:60"}, frontend.getTaskActivityCalls)
	require.Equal(t, []string{"task-1", "task-2"}, frontend.getTaskUsageCalls)
	require.Equal(t, []string{"task-1", "task-2"}, frontend.subscribeTaskStatusCalls)
}

func TestModel_ReloadDoesNotDuplicateStatusSubscriptions(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate, 1),
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)
	got, ok := next.(model)
	require.True(t, ok)
	runBatchCmd(t, cmd)

	// A second load, as from a refresh, must not open another status
	// subscription for a task that already has one.
	next, cmd = got.Update(loadMsg)
	_, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, cmd)
	runBatchCmd(t, cmd)

	require.Equal(t, []string{"task-1"}, frontend.subscribeTaskStatusCalls)
}

func TestModel_RefreshPreservesTaskStatus(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
	}

	m := newLoadedModel(frontend)
	m.statusSubscribed["task-1"] = true
	status := core.TaskStatusUpdate{
		TaskID:   "task-1",
		Provider: core.ProviderCodex,
		Phase:    core.TaskStatusPhaseWorking,
	}
	next, _ := m.Update(taskStatusUpdatedMsg{
		taskID:  "task-1",
		update:  status,
		updates: make(chan core.TaskStatusUpdate),
	})
	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, &status, got.rows[0].status)

	next, cmd := got.Update(tea.KeyPressMsg{Text: "r"})
	refreshing, ok := next.(model)
	require.True(t, ok)
	require.True(t, refreshing.loading)

	loaded := runCmd(t, cmd)
	next, _ = refreshing.Update(loaded)
	refreshed, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, &status, refreshed.rows[0].status)
	require.Empty(t, frontend.subscribeTaskStatusCalls)
}

func TestModel_CopyKeyPutsSelectedTaskPromptOnClipboard(t *testing.T) {
	m := model{width: 500, rows: []taskRow{{task: &core.Task{ID: "task-1", Prompt: "fix the flaky test"}}}}

	next, cmd := m.Update(tea.KeyPressMsg{Text: "c"})
	got := asModel(t, next)
	require.Equal(t, "copied to clipboard", got.notice)
	require.Contains(t, stripANSI(got.listView()), "copied to clipboard")
	// The short notice must not shrink the screen the key bar sized.
	require.Equal(t, m.totalWidth(), got.totalWidth())

	msgs := runBatchCmd(t, cmd)
	require.Len(t, msgs, 2)
	require.Contains(t, msgs, tea.Msg(clearNoticeMsg{}))
	for _, msg := range msgs {
		if msg != tea.Msg(clearNoticeMsg{}) {
			require.EqualValues(t, "fix the flaky test", msg)
		}
	}

	next, _ = got.Update(clearNoticeMsg{})
	require.Empty(t, asModel(t, next).notice)

	empty := model{rows: []taskRow{{task: &core.Task{ID: "task-2"}}}}
	_, cmd = empty.Update(tea.KeyPressMsg{Text: "c"})
	require.Nil(t, cmd)
}

func TestModel_ReloadCancelsStatusSubscriptionForRemovedTask(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate),
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)
	got, ok := next.(model)
	require.True(t, ok)
	msgs := runBatchCmd(t, cmd)
	ready := requireMsgType[taskStatusSubscriptionReadyMsg](t, msgs)
	next, _ = got.Update(ready)
	got, ok = next.(model)
	require.True(t, ok)

	subscriptionCtx := frontend.subscribeTaskStatusContexts["task-1"]
	require.NotNil(t, subscriptionCtx)
	next, _ = got.Update(tasksLoadedMsg{tasks: nil})
	got, ok = next.(model)
	require.True(t, ok)
	require.Empty(t, got.rows)

	select {
	case <-subscriptionCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for removed task subscription cancellation")
	}
}

func TestModel_ClosedStatusStreamResubscribesOnlyWhileTaskRemainsTracked(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate),
	}
	m := newLoadedModel(frontend)
	m.statusSubscribed["task-1"] = true
	_, cancel := context.WithCancel(m.statusContext)
	m.statusCancels["task-1"] = cancel

	next, cmd := m.Update(taskStatusSubscriptionClosedMsg{taskID: "task-1"})
	got, ok := next.(model)
	require.True(t, ok)
	require.NotNil(t, cmd)
	require.IsType(t, taskStatusSubscriptionReadyMsg{}, runCmd(t, cmd))
	require.Equal(t, []string{"task-1"}, frontend.subscribeTaskStatusCalls)
	require.True(t, got.statusSubscribed["task-1"])

	got.removeTaskRow("task-1")
	next, cmd = got.Update(taskStatusSubscriptionClosedMsg{taskID: "task-1"})
	got, ok = next.(model)
	require.True(t, ok)
	require.Nil(t, cmd)
	require.False(t, got.statusSubscribed["task-1"])
	require.Equal(t, []string{"task-1"}, frontend.subscribeTaskStatusCalls)
}

func TestModel_AfterLoadRequestsTaskActivityForEachTask(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
		{ID: "task-2", RepoName: "repo-b", DisplayName: "second task", Provider: core.ProviderCodex},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate),
		"task-2": make(chan core.TaskStatusUpdate),
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)

	_, ok := next.(model)
	require.True(t, ok)

	_ = runBatchCmd(t, cmd)
	require.Equal(t, []string{"task-1:60", "task-2:60"}, frontend.getTaskActivityCalls)
}

func TestModel_InitialSubscriptionUpdateRendersPhase(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate, 1),
	}
	frontend.subscribeTaskStatus["task-1"] <- core.TaskStatusUpdate{
		TaskID: "task-1",
		Phase:  core.TaskStatusPhaseWorking,
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)

	msgs := runBatchCmd(t, cmd)
	ready := requireMsgType[taskStatusSubscriptionReadyMsg](t, msgs)
	next, wait := got.Update(ready)
	got, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, wait)
	statusMsg := runCmd(t, wait)

	next, _ = got.Update(statusMsg)
	got, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, got.rows[0].status)
	require.Equal(t, core.TaskStatusPhaseWorking, got.rows[0].status.Phase)
	require.Contains(t, stripANSI(got.View().Content), spinnerFrames[0]+" first task")
}

func TestModel_ViewRendersTaskActivity(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			RepoName:    "repo-a",
			DisplayName: "first task",
			Prompt:      "top-level task prompt",
			Provider:    core.ProviderCodex,
		},
	}
	frontend.getTaskActivity = map[string][]core.TaskActivityEvent{
		"task-1": {
			{
				TaskID:     "task-1",
				TurnID:     "turn-1",
				EventName:  "UserPromptSubmit",
				Role:       core.TaskActivityRoleUser,
				Text:       "restore the task preview",
				ObservedAt: time.Date(2026, time.April, 23, 10, 0, 0, 0, time.UTC),
			},
			{
				TaskID:     "task-1",
				TurnID:     "turn-1",
				EventName:  "PostToolUse",
				Role:       core.TaskActivityRoleAssistant,
				Text:       "rg -n task detail",
				ObservedAt: time.Date(2026, time.April, 23, 10, 0, 30, 0, time.UTC),
			},
			{
				TaskID:     "task-1",
				TurnID:     "turn-1",
				EventName:  "PostToolUse",
				Role:       core.TaskActivityRoleAssistant,
				Text:       "go test ./internal/adapters/handler/tui",
				ObservedAt: time.Date(2026, time.April, 23, 10, 0, 45, 0, time.UTC),
			},
			{
				TaskID:     "task-1",
				TurnID:     "turn-1",
				EventName:  "Stop",
				Role:       core.TaskActivityRoleAssistant,
				Text:       "Restored the task detail preview.",
				ObservedAt: time.Date(2026, time.April, 23, 10, 1, 0, 0, time.UTC),
			},
		},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate),
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)

	for _, msg := range runBatchCmd(t, cmd) {
		next, _ = got.Update(msg)
		got = next.(model)
	}

	// Details are hidden by default; expand them with space first.
	next, _ = got.Update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	got = next.(model)

	view := stripANSI(got.View().Content)
	require.Contains(t, view, "PROMPT")
	require.Contains(t, view, "LATEST")
	require.Contains(t, view, "top-level task prompt")
	require.Contains(t, view, "restore the task preview")
	require.Contains(t, view, "rg -n task detail")
	require.Contains(t, view, "go test")
	require.Contains(t, view, "./internal/adapters/handler/tui")
	require.Contains(t, view, "Restored the task detail preview.")
	require.Less(t, strings.Index(view, "PROMPT"), strings.Index(view, "LATEST"))
	require.Less(
		t,
		strings.Index(view, "Restored the task detail preview."),
		strings.Index(view, "go test"),
	)
	require.Less(
		t,
		strings.Index(view, "go test"),
		strings.Index(view, "rg -n task detail"),
	)
}

func TestModel_ViewConstrainsTaskActivityColumnsWithLongWords(t *testing.T) {
	task := &core.Task{
		ID:          "task-1",
		RepoName:    "repo-a",
		DisplayName: "first task",
		Provider:    core.ProviderCodex,
	}
	longURL := "https://sendbird.com/docs/chat/sdk/v4/ios/channel/managing-channels/hide-or-archive-a-group-channel"
	m := model{
		width: 96,
		rows: []taskRow{{
			task: task,
			activity: []core.TaskActivityEvent{
				{
					TaskID:     task.ID,
					Role:       core.TaskActivityRoleUser,
					Text:       "reference " + longURL,
					ObservedAt: time.Date(2026, time.April, 23, 10, 0, 0, 0, time.UTC),
				},
				{
					TaskID:     task.ID,
					Role:       core.TaskActivityRoleAssistant,
					Text:       "assistant response stays readable",
					ObservedAt: time.Date(2026, time.April, 23, 10, 0, 30, 0, time.UTC),
				},
			},
		}},
	}

	for _, line := range strings.Split(m.selectedTaskDetailView(), "\n") {
		require.LessOrEqual(t, lipgloss.Width(line), m.totalWidth(), stripANSI(line))
	}
}

// rowContent is a rendered row without styling or its left gutter, which holds
// the selection border.
func rowContent(line string) string {
	return strings.TrimLeft(stripANSI(line), "│ ")
}

func rowTask() *core.Task {
	return &core.Task{
		ID:          "task-1",
		DisplayName: "first task",
		Provider:    core.ProviderCodex,
		CreatedAt:   time.Now().Add(-15 * time.Minute),
	}
}

func TestFormatElapsed_ShowsTheTwoLargestUnits(t *testing.T) {
	for duration, want := range map[time.Duration]string{
		-time.Minute:                    "0m",
		35 * time.Minute:                "35m",
		7*time.Hour + 5*time.Minute:     "7h 05m",
		23*time.Hour + 59*time.Minute:   "23h 59m",
		24 * time.Hour:                  "1d 00h",
		3175*time.Hour + 35*time.Minute: "132d 07h",
	} {
		require.Equal(t, want, formatElapsed(duration), duration)
	}
}

func TestRenderRow_StartsWithASymbolForEachStatus(t *testing.T) {
	cases := []struct {
		name   string
		status *core.TaskStatusUpdate
		symbol string
		label  string
	}{
		{"no status", nil, iconStatusNone, "no status"},
		{"starting", &core.TaskStatusUpdate{Phase: core.TaskStatusPhaseStarting}, iconStatusStarting, "starting"},
		{
			"needs input while background work runs",
			&core.TaskStatusUpdate{
				Phase:          core.TaskStatusPhaseWaitingForInput,
				BackgroundWork: core.TaskBackgroundWork{Subagents: 1},
			},
			iconStatusProgress,
			"subagent",
		},
		{
			"needs input",
			&core.TaskStatusUpdate{Phase: core.TaskStatusPhaseWaitingForInput},
			iconStatusNeedsInput,
			"needs input",
		},
		{"stopped", &core.TaskStatusUpdate{Phase: core.TaskStatusPhaseStopped}, iconStatusIdle, "stopped"},
	}

	seen := map[string]string{}
	for _, tc := range cases {
		for _, selected := range []int{0, 1} {
			row := taskRow{task: rowTask(), status: tc.status}
			line := rowContent(model{selected: selected}.renderRow(0, row, taskRowLayoutFor(100)))
			require.True(t, strings.HasPrefix(line, tc.symbol+" first task"), "%s: %q", tc.name, line)
			require.NotContains(t, line, tc.label, tc.name)
		}
		if other, ok := seen[tc.symbol]; ok && tc.symbol != iconStatusIdle {
			t.Fatalf("%s and %s share the symbol %q", tc.name, other, tc.symbol)
		}
		seen[tc.symbol] = tc.name
	}
}

func TestRenderRow_WorkingStatusSpins(t *testing.T) {
	for _, rawEvent := range []string{"UserPromptSubmit", "PreToolUse"} {
		row := taskRow{
			task:   rowTask(),
			status: &core.TaskStatusUpdate{Phase: core.TaskStatusPhaseWorking, RawEventName: rawEvent},
		}

		first := rowContent(model{spinnerFrame: 0}.renderRow(0, row, taskRowLayoutFor(100)))
		second := rowContent(model{spinnerFrame: 1}.renderRow(0, row, taskRowLayoutFor(100)))

		require.True(t, strings.HasPrefix(first, spinnerFrames[0]+" first task"), first)
		require.True(t, strings.HasPrefix(second, spinnerFrames[1]+" first task"), second)
		require.NotContains(t, first, "working")
	}
}

func TestRenderRow_FailedCreationShowsTheFailedSymbol(t *testing.T) {
	task := rowTask()
	task.CreationStatus = core.TaskCreationStatusFailed
	task.CreationStep = core.TaskCreateProgressStartingSession

	line := rowContent(model{}.renderRow(0, taskRow{task: task}, taskRowLayoutFor(100)))

	require.True(t, strings.HasPrefix(line, iconFailed+" first task"), line)
}

func TestRenderRow_PullRequestFollowsTheNameAsSymbolAndNumber(t *testing.T) {
	cases := map[core.PRState]string{
		core.PRStateOpen:   iconStatusActive + "#42",
		core.PRStateDraft:  iconStatusProgress + "#42",
		core.PRStateMerged: iconDone + "#42",
		core.PRStateClosed: iconFailed + "#42",
	}
	for state, marker := range cases {
		line := rowContent(model{}.renderRow(0, taskRow{
			task:         rowTask(),
			pullRequests: []core.PullRequest{{State: state, Number: 42}},
		}, taskRowLayoutFor(100)))

		require.Contains(t, line, "first task  "+marker, line)
		require.NotContains(t, line, string(state), line)
	}

	withoutPR := rowContent(model{}.renderRow(0, taskRow{task: rowTask()}, taskRowLayoutFor(100)))
	require.NotContains(t, withoutPR, "#")
	require.NotContains(t, withoutPR, iconPRNone)
}

// compactedRow is a task row needing input whose one live agent compacted its
// context twice.
func compactedRow() taskRow {
	return taskRow{
		task: rowTask(),
		status: &core.TaskStatusUpdate{
			Phase:              core.TaskStatusPhaseWaitingForInput,
			LeadAgentSessionID: "agent-1",
			AgentSessions:      []core.LiveAgentSession{{ID: "agent-1", Provider: core.ProviderCodex}},
		},
		usage: &core.TaskUsage{AgentCompactions: map[string]core.Compactions{"agent-1": {Total: 2}}},
	}
}

func TestRenderRow_ColumnsFollowTheNameInOrder(t *testing.T) {
	for _, selected := range []int{0, 1} {
		row := compactedRow()
		row.pullRequests = []core.PullRequest{{State: core.PRStateOpen, Number: 42}}
		line := model{selected: selected}.renderRow(0, row, taskRowLayoutFor(120))

		require.Less(t, lipgloss.Width(line), 120)
		view := rowContent(line)
		columns := []string{iconStatusNeedsInput, "first task", "#42", "codex", iconCompacted + "2", "15m"}
		previous := -1
		for _, column := range columns {
			index := strings.Index(view, column)
			require.Greater(t, index, previous, "%q out of order in %q", column, view)
			previous = index
		}
	}
}

func TestRenderRow_RightColumnsStayAligned(t *testing.T) {
	m := model{selected: 2}
	bare := stripANSI(m.renderRow(0, taskRow{task: rowTask()}, taskRowLayoutFor(120)))
	fullRow := compactedRow()
	fullRow.pullRequests = []core.PullRequest{{State: core.PRStateMerged, Number: 12345}}
	fullRow.usage.AgentCompactions["agent-1"] = core.Compactions{Total: 999}
	full := stripANSI(m.renderRow(1, fullRow, taskRowLayoutFor(120)))

	for _, column := range []string{"codex", "15m"} {
		require.Equal(
			t,
			lipgloss.Width(strings.SplitN(bare, column, 2)[0]),
			lipgloss.Width(strings.SplitN(full, column, 2)[0]),
			column,
		)
	}
}

func TestRenderRow_LongNameKeepsItsPullRequest(t *testing.T) {
	task := rowTask()
	task.DisplayName = strings.Repeat("very long task name ", 10)
	task.Provider = core.ProviderClaude

	line := model{}.renderRow(0, taskRow{
		task:         task,
		pullRequests: []core.PullRequest{{State: core.PRStateOpen, Number: 42}},
	}, taskRowLayoutFor(100))

	require.Less(t, lipgloss.Width(line), 100)
	view := rowContent(line)
	require.Contains(t, view, "…  "+iconStatusActive+"#42")
	require.Contains(t, view, "claude")
	require.Contains(t, view, "15m")
}

func TestRenderRow_ShowsCompactionsOnlyForAnAgentThatCompacted(t *testing.T) {
	// Its context column, blank while the agent's context is unknown, comes
	// between the provider and the marker.
	compacted := rowContent(model{}.renderRow(0, compactedRow(), taskRowLayoutFor(100)))
	require.Contains(t, compacted, "codex  "+strings.Repeat(" ", colWidthContext)+iconCompacted+"2")

	neverCompacted := compactedRow()
	neverCompacted.usage = &core.TaskUsage{AgentCompactions: map[string]core.Compactions{"other-agent": {Total: 4}}}
	require.NotContains(t, rowContent(model{}.renderRow(0, neverCompacted, taskRowLayoutFor(100))), iconCompacted)

	beforeUsageLoads := compactedRow()
	beforeUsageLoads.usage = nil
	require.NotContains(t, rowContent(model{}.renderRow(0, beforeUsageLoads, taskRowLayoutFor(100))), iconCompacted)

	noLiveAgent := compactedRow()
	noLiveAgent.status = nil
	require.NotContains(t, rowContent(model{}.renderRow(0, noLiveAgent, taskRowLayoutFor(100))), iconCompacted)
}

func TestRenderRow_NarrowTerminalsDropContextThenCompactionsThenProvider(t *testing.T) {
	row := contextRow()
	row.pullRequests = []core.PullRequest{{State: core.PRStateOpen, Number: 42}}

	wide := rowContent(model{}.renderRow(0, row, taskRowLayoutFor(100)))
	require.Contains(t, wide, "codex")
	require.Contains(t, wide, "41%")
	require.Contains(t, wide, iconCompacted+"2")

	noContext := rowContent(model{}.renderRow(0, row, taskRowLayoutFor(68)))
	require.Contains(t, noContext, "codex")
	require.NotContains(t, noContext, "%")
	require.Contains(t, noContext, iconCompacted+"2")

	medium := rowContent(model{}.renderRow(0, row, taskRowLayoutFor(62)))
	require.Contains(t, medium, "codex")
	require.NotContains(t, medium, "%")
	require.NotContains(t, medium, iconCompacted)

	narrow := rowContent(model{}.renderRow(0, row, taskRowLayoutFor(54)))
	require.NotContains(t, narrow, "codex")
	require.NotContains(t, narrow, "%")
	require.NotContains(t, narrow, iconCompacted)

	for width := 40; width <= 140; width++ {
		layout := taskRowLayoutFor(width)
		// Each column goes only after the one before it in the drop order.
		require.True(t, !layout.context || layout.compactions, "width %d", width)
		require.True(t, !layout.compactions || layout.provider, "width %d", width)

		line := model{}.renderRow(0, row, taskRowLayoutFor(width))
		require.NotContains(t, line, "\n", "width %d", width)
		require.Less(t, lipgloss.Width(line), width, "width %d: %q", width, stripANSI(line))
		view := rowContent(line)
		require.Contains(t, view, "first task", "width %d", width)
		require.Contains(t, view, "#42", "width %d", width)
		require.Equal(t, layout.provider, strings.Contains(view, "codex"), "width %d: %q", width, view)
		require.Equal(t, layout.context, strings.Contains(view, "41%"), "width %d: %q", width, view)
		require.Equal(t, layout.compactions, strings.Contains(view, iconCompacted), "width %d: %q", width, view)
		require.True(t, strings.HasSuffix(view, "15m"), "width %d: %q", width, view)
	}
}

// contextRow is compactedRow with its agent's context window 41% full.
func contextRow() taskRow {
	row := compactedRow()
	row.usage.AgentContext = map[string]core.ContextUsage{"agent-1": {Tokens: 106_000, Window: 258_400}}
	return row
}

func TestContextPercent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		context *core.ContextUsage
		want    int
		ok      bool
	}{
		{"rounds down", &core.ContextUsage{Tokens: 106_000, Window: 258_400}, 41, true},
		{"rounds down near the next percent", &core.ContextUsage{Tokens: 999, Window: 1000}, 99, true},
		{"empty", &core.ContextUsage{Tokens: 0, Window: 200_000}, 0, true},
		{"full", &core.ContextUsage{Tokens: 200_000, Window: 200_000}, 100, true},
		{"caps a count past the window", &core.ContextUsage{Tokens: 300_000, Window: 258_400}, 100, true},
		{"unknown window", &core.ContextUsage{Tokens: 128_000}, 0, false},
		{"no context", nil, 0, false},
	} {
		percent, ok := contextPercent(tc.context)
		require.Equal(t, tc.ok, ok, tc.name)
		require.Equal(t, tc.want, percent, tc.name)
	}
}

func TestRenderContextCell_RightAlignsThePercentInItsColumn(t *testing.T) {
	for _, tc := range []struct {
		context *core.ContextUsage
		want    string
	}{
		{&core.ContextUsage{Tokens: 9, Window: 100}, "   9% "},
		{&core.ContextUsage{Tokens: 41, Window: 100}, "  41% "},
		{&core.ContextUsage{Tokens: 412, Window: 100}, " 100% "},
		{&core.ContextUsage{Tokens: 41}, "      "},
		{nil, "      "},
	} {
		cell := stripANSI(renderContextCell(tc.context, mutedStyle))
		require.Equal(t, tc.want, cell, "%+v", tc.context)
		require.Equal(t, colWidthContext, lipgloss.Width(cell))
	}
}

func TestRenderRow_ShowsItsOnlyAgentsContextBesideItsCompactions(t *testing.T) {
	// The percentage sits between the provider and the compaction marker, a
	// space clear of each.
	line := rowContent(model{}.renderRow(0, contextRow(), taskRowLayoutFor(100)))
	require.Contains(t, line, "codex    41% "+iconCompacted+"2")

	full := contextRow()
	full.usage.AgentContext["agent-1"] = core.ContextUsage{Tokens: 300_000, Window: 258_400}
	layout := taskRowLayoutFor(100)
	require.Contains(t, rowContent(model{}.renderRow(0, full, layout)), "codex   100% "+iconCompacted+"2")

	// Without a window or a context, the column is blank.
	unknownWindow := contextRow()
	unknownWindow.usage.AgentContext["agent-1"] = core.ContextUsage{Tokens: 106_000}
	noContext := contextRow()
	noContext.usage.AgentContext = map[string]core.ContextUsage{"other-agent": {Tokens: 1, Window: 2}}
	for _, row := range []taskRow{unknownWindow, noContext, compactedRow()} {
		line := rowContent(model{}.renderRow(0, row, taskRowLayoutFor(100)))
		require.NotContains(t, line, "%")
		require.Contains(t, line, "codex  "+strings.Repeat(" ", colWidthContext)+iconCompacted+"2")
	}

	// It lines up with the context column of a row that has no compactions.
	uncompacted := contextRow()
	uncompacted.usage.AgentCompactions = nil
	require.Equal(
		t,
		statusColumn(t, rowContent(model{}.renderRow(0, contextRow(), taskRowLayoutFor(100))), "41%"),
		statusColumn(t, rowContent(model{}.renderRow(0, uncompacted, taskRowLayoutFor(100))), "41%"),
	)

	// Like the compaction marker, it is muted until its task is selected.
	require.Contains(t, model{selected: 0}.renderRow(0, contextRow(), layout), primaryStyle.Render("41%"))
	require.Contains(t, model{selected: 1}.renderRow(0, contextRow(), layout), mutedStyle.Render("41%"))
}

// The cursor's line shows its pull requests and provider at full color and
// in bold, as it brightens its name; other lines darken them.
func TestRenderRow_PullRequestsAndProviderStandOutOnTheCursorsLine(t *testing.T) {
	row := taskRow{task: rowTask(), pullRequests: []core.PullRequest{{State: core.PRStateOpen, Number: 42}}}
	layout := taskRowLayoutFor(100)
	marker := iconStatusActive + "#42"
	provider := padRightVisible("codex", colWidthAgent)

	selected := model{selected: 0}.renderRow(0, row, layout)
	require.Contains(t, selected, healthyStyle.Bold(true).Render(marker))
	require.Contains(t, selected, codexStyle.Bold(true).Render(provider))

	other := model{selected: 1}.renderRow(0, row, layout)
	darker := func(style lipgloss.Style) lipgloss.Style {
		return style.Foreground(lipgloss.Darken(style.GetForeground(), offCursorDarken))
	}
	require.Contains(t, other, darker(healthyStyle).Render(marker))
	require.Contains(t, other, darker(codexStyle).Render(provider))

	subRowProvider := padRightVisible("codex", subRowProviderWidth)
	require.Contains(
		t,
		model{}.renderAgentSubRow(codexAgent(), agentRowUsage{}, true, true, layout),
		codexStyle.Bold(true).Render(subRowProvider),
	)
	require.Contains(
		t,
		model{}.renderAgentSubRow(codexAgent(), agentRowUsage{}, true, false, layout),
		darker(codexStyle).Render(subRowProvider),
	)
}

// A task stands out while one of its agents needs input that has not been on
// screen, also when that agent does not lead the task, and dims once seen,
// keeping its symbol.
func TestRenderRow_UnseenNameStandsOut(t *testing.T) {
	m := model{selected: 1}
	unseenSide := claudeAgent()
	unseenSide.ID = "agent-claude-2"
	unseenSide.Unseen = true
	unseen := m.renderRow(0, taskRow{
		task: rowTask(),
		status: &core.TaskStatusUpdate{
			Phase:              core.TaskStatusPhaseWaitingForInput,
			Unseen:             true,
			LeadAgentSessionID: "agent-claude",
			AgentSessions:      []core.LiveAgentSession{claudeAgent(), unseenSide},
		},
	}, taskRowLayoutFor(100))

	seen := m.renderRow(0, taskRow{
		task:   rowTask(),
		status: &core.TaskStatusUpdate{Phase: core.TaskStatusPhaseWaitingForInput},
	}, taskRowLayoutFor(100))

	require.Contains(t, unseen, primaryStyle.Render("first task"))
	require.Contains(t, seen, dimStyle.Render("first task"))
	require.True(t, strings.HasPrefix(rowContent(unseen), iconStatusNeedsInput+" first task"))
	require.True(t, strings.HasPrefix(rowContent(seen), iconStatusNeedsInput+" first task"))
}

func TestTaskListBlocks_PacksTasksWithoutSubRows(t *testing.T) {
	m := model{rows: rowsFromTasks([]*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
		{ID: "task-2", RepoName: "repo-a", DisplayName: "second task", Provider: core.ProviderCodex},
		{ID: "task-3", RepoName: "repo-b", DisplayName: "third task", Provider: core.ProviderCodex},
	})}

	var lines []string
	for _, block := range m.taskListBlocks(80) {
		for _, line := range block.lines {
			lines = append(lines, stripANSI(line))
		}
	}

	require.Len(t, lines, 6)
	require.Equal(t, "repo-a", lines[0])
	require.Contains(t, lines[1], "first task")
	require.Contains(t, lines[2], "second task")
	require.Empty(t, strings.TrimSpace(lines[3]))
	require.Equal(t, "repo-b", lines[4])
	require.Contains(t, lines[5], "third task")
}

func TestRowsFromTasks_NestsChildTasksUnderTheirParent(t *testing.T) {
	rows := rowsFromTasks([]*core.Task{
		{ID: "parent", RepoName: "repo-a"},
		{ID: "other", RepoName: "repo-a"},
		{ID: "child-1", RepoName: "repo-a", ParentTaskID: "parent"},
		{ID: "grandchild", RepoName: "repo-a", ParentTaskID: "child-1"},
		{ID: "other-child", RepoName: "repo-a", ParentTaskID: "other"},
		{ID: "child-2", RepoName: "repo-a", ParentTaskID: "parent"},
		{ID: "cross-repo-child", RepoName: "repo-b", ParentTaskID: "parent"},
		{ID: "orphan", RepoName: "repo-a", ParentTaskID: "deleted"},
	})

	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.task.ID)
	}
	require.Equal(t, []string{
		"parent", "child-1", "grandchild", "child-2", "other", "other-child", "orphan", "cross-repo-child",
	}, ids)
}

func TestModel_SpinnerTurnsOnlyWhileSomethingWorks(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo", DisplayName: "first task", Provider: core.ProviderCodex},
	}
	m := newLoadedModel(frontend)
	statusMsg := func(phase core.TaskStatusPhase) taskStatusUpdatedMsg {
		return taskStatusUpdatedMsg{
			// Without an updates channel, waiting for the next update returns
			// at once.
			taskID: "task-1",
			update: core.TaskStatusUpdate{TaskID: "task-1", Phase: phase},
		}
	}

	// A stopped task leaves the spinner off.
	next, cmd := m.Update(statusMsg(core.TaskStatusPhaseStopped))
	m = asModel(t, next)
	require.False(t, m.spinnerRunning)
	require.Empty(t, msgsOfType[spinnerTickMsg](runBatchCmd(t, cmd)))

	// A working task starts it, and a second update does not start another.
	next, cmd = m.Update(statusMsg(core.TaskStatusPhaseWorking))
	m = asModel(t, next)
	require.True(t, m.spinnerRunning)
	require.Len(t, msgsOfType[spinnerTickMsg](runBatchCmd(t, cmd)), 1)

	next, cmd = m.Update(statusMsg(core.TaskStatusPhaseWorking))
	m = asModel(t, next)
	require.Empty(t, msgsOfType[spinnerTickMsg](runBatchCmd(t, cmd)))

	// Each tick turns it while the task works.
	next, cmd = m.Update(spinnerTickMsg{})
	m = asModel(t, next)
	require.Equal(t, 1, m.spinnerFrame)
	require.IsType(t, spinnerTickMsg{}, runCmd(t, cmd))

	// Once the task stops, the next tick stops the spinner.
	next, _ = m.Update(statusMsg(core.TaskStatusPhaseStopped))
	m = asModel(t, next)
	next, cmd = m.Update(spinnerTickMsg{})
	m = asModel(t, next)
	require.Nil(t, cmd)
	require.False(t, m.spinnerRunning)
}

func TestModel_TaskRowUpdatesWhenSubscriptionUpdateArrives(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
	}
	updates := make(chan core.TaskStatusUpdate, 1)
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": updates,
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)

	msgs := runBatchCmd(t, cmd)
	subscribeMsg := requireMsgType[taskStatusSubscriptionReadyMsg](t, msgs)

	next, waitCmd := got.Update(subscribeMsg)
	got, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, waitCmd)

	updates <- core.TaskStatusUpdate{
		TaskID: "task-1",
		Phase:  core.TaskStatusPhaseWaitingForInput,
	}

	updateMsg := runCmd(t, waitCmd)
	next, nextCmd := got.Update(updateMsg)
	got, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, nextCmd)
	require.NotNil(t, got.rows[0].status)
	require.Equal(t, core.TaskStatusPhaseWaitingForInput, got.rows[0].status.Phase)
	require.Contains(t, stripANSI(got.View().Content), iconStatusNeedsInput+" first task")
}

func TestModel_TaskStatusUpdateReloadsTaskActivity(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
	}
	updates := make(chan core.TaskStatusUpdate, 1)
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": updates,
	}
	frontend.getTaskActivity = map[string][]core.TaskActivityEvent{
		"task-1": {
			{
				TaskID:     "task-1",
				TurnID:     "turn-1",
				EventName:  "Stop",
				Role:       core.TaskActivityRoleAssistant,
				Text:       "fresh activity",
				ObservedAt: time.Date(2026, time.April, 23, 10, 1, 0, 0, time.UTC),
			},
		},
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)

	msgs := runBatchCmd(t, cmd)
	subscribeMsg := requireMsgType[taskStatusSubscriptionReadyMsg](t, msgs)

	next, waitCmd := got.Update(subscribeMsg)
	got, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, waitCmd)

	updates <- core.TaskStatusUpdate{
		TaskID: "task-1",
		Phase:  core.TaskStatusPhaseWorking,
	}

	updateMsg := runCmd(t, waitCmd)
	next, followCmd := got.Update(updateMsg)
	got, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, followCmd)

	// Activity, tokens, the next update, and the spinner the working task
	// starts.
	batchMsg, ok := runCmd(t, followCmd).(tea.BatchMsg)
	require.True(t, ok)
	require.Len(t, batchMsg, 4)

	activityMsg, ok := batchMsg[0]().(taskActivityLoadedMsg)
	require.True(t, ok)
	require.Equal(t, []string{"task-1:60", "task-1:60"}, frontend.getTaskActivityCalls)
	next, _ = got.Update(activityMsg)
	got, ok = next.(model)
	require.True(t, ok)
	require.Len(t, got.rows[0].activity, 1)

	usageMsg, ok := batchMsg[1]().(taskUsageLoadedMsg)
	require.True(t, ok)
	require.Equal(t, []string{"task-1", "task-1"}, frontend.getTaskUsageCalls)
	next, _ = got.Update(usageMsg)
	got, ok = next.(model)
	require.True(t, ok)
	require.Equal(t, "fresh activity", got.rows[0].activity[0].Text)
}

func TestModel_UsageLoadedRendersTokensInSelectedTaskDetail(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.rows = []taskRow{{
		task: &core.Task{
			ID:          "task-1",
			DisplayName: "token task",
			Provider:    core.ProviderCodex,
			Prompt:      "initial task prompt",
		},
	}}

	next, _ := m.Update(taskUsageLoadedMsg{
		taskID: "task-1",
		usage: &core.TaskUsage{Tokens: &core.TaskTokenUsage{
			SessionCount:             2,
			InputTokens:              130,
			OutputTokens:             60,
			CachedInputTokens:        30,
			CacheCreationInputTokens: 15,
			ReasoningOutputTokens:    10,
			TotalTokens:              190,
		}},
	})

	got, ok := next.(model)
	require.True(t, ok)
	got.width = 120
	lines := detailLines(got)
	require.Equal(
		t,
		"tokens  total 190 · input 130 · output 60 · cached 30 · cache created 15 · reasoning 10 · 2 sessions",
		lines[len(lines)-1],
	)
	require.Empty(t, lines[len(lines)-2])
	require.Less(t, slices.Index(lines, "PROMPT"), len(lines)-2)
}

func TestModel_UsageLoadedErrorRendersError(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)

	next, _ := m.Update(taskUsageLoadedMsg{
		taskID: "task-1",
		err:    errors.New("token usage unavailable"),
	})

	got, ok := next.(model)
	require.True(t, ok)
	require.ErrorContains(t, got.err, "token usage unavailable")
	require.Contains(t, stripANSI(got.View().Content), "token usage unavailable")
}

func TestModel_ErrorSurvivesBackgroundLoadsAndClearsOnNextKeyPress(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.err = errors.New("agent session start failed")

	next, _ := m.Update(taskUsageLoadedMsg{
		taskID: "task-1",
		usage:  &core.TaskUsage{Tokens: &core.TaskTokenUsage{TotalTokens: 190}},
	})
	got, ok := next.(model)
	require.True(t, ok)
	require.ErrorContains(t, got.err, "agent session start failed")

	next, _ = got.Update(tasksLoadedMsg{tasks: frontend.listTasks})
	got, ok = next.(model)
	require.True(t, ok)
	require.ErrorContains(t, got.err, "agent session start failed")

	next, _ = got.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	got, ok = next.(model)
	require.True(t, ok)
	require.NoError(t, got.err)
}

func TestModel_FirstLoadSelectsTheTaskRigWasOpenedFrom(t *testing.T) {
	frontend := newFrontendHarness()
	tasks := []*core.Task{
		{ID: "task-1", WorktreePath: "/work/app_one", Provider: core.ProviderCodex},
		{ID: "task-2", WorktreePath: "/work/app_two", Provider: core.ProviderCodex},
	}
	m := newModel(frontend.mock, "/work/app_two/internal", "")

	next, _ := m.Update(tasksLoadedMsg{tasks: tasks})
	got := asModel(t, next)
	require.Equal(t, "task-2", got.selectedRow().task.ID)

	// Once the user moves, a reload keeps their row.
	next, _ = got.Update(tea.KeyPressMsg{Code: 'k', Text: "k"})
	next, _ = asModel(t, next).Update(tasksLoadedMsg{tasks: tasks, background: true})
	require.Equal(t, "task-1", asModel(t, next).selectedRow().task.ID)
}

func TestModel_PeriodicReloadPicksUpTasksChangedElsewhere(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", Provider: core.ProviderCodex},
	}
	m := newLoadedModel(frontend)
	activity := []core.TaskActivityEvent{{Text: "edited main.go"}}
	m.rows[0].activity = activity

	// Another rig removes task-2 and creates task-3.
	frontend.listTasks = []*core.Task{
		frontend.listTasks[0],
		{ID: "task-3", DisplayName: "third task", Provider: core.ProviderCodex},
	}
	_, cmd := m.Update(taskListRefreshTickMsg{})
	msgs := runBatchCmd(t, cmd)
	requireMsgType[taskListRefreshTickMsg](t, msgs)
	loaded := requireMsgType[tasksLoadedMsg](t, msgs)
	require.True(t, loaded.background)

	next, cmd := m.Update(loaded)
	got := asModel(t, next)
	require.Equal(t, []string{"task-1", "task-3"}, []string{got.rows[0].task.ID, got.rows[1].task.ID})
	require.Len(t, got.rows, 2)
	require.Equal(t, activity, got.rows[0].activity)

	// Only the new task's details are fetched; the known task's own
	// refreshes keep it current.
	runBatchCmd(t, cmd)
	require.Equal(t, []string{"task-3"}, frontend.getTaskUsageCalls)
	require.Equal(t, []string{"task-3"}, frontend.storedTaskPullRequestsCalls)

	// A failed periodic reload changes nothing and shows no error.
	next, _ = got.Update(tasksLoadedMsg{err: errors.New("daemon restarting"), background: true})
	failed := asModel(t, next)
	require.NoError(t, failed.err)
	require.Len(t, failed.rows, 2)
}

func TestModel_StatusEnrichmentFailuresDoNotCollapseListView(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", RepoName: "repo-a", DisplayName: "first task", Provider: core.ProviderCodex},
		{ID: "task-2", RepoName: "repo-b", DisplayName: "second task", Provider: core.ProviderCodex},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate, 1),
	}
	frontend.subscribeTaskStatusErr = map[string]error{
		"task-2": errors.New("subscription unavailable"),
	}

	m := newTestModel(frontend.mock)
	m, loadMsg := initModel(t, m)
	next, cmd := m.Update(loadMsg)
	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)

	for _, msg := range runBatchCmd(t, cmd) {
		next, _ = got.Update(msg)
		got, ok = next.(model)
		require.True(t, ok)
	}

	require.NoError(t, got.err)
	require.Len(t, got.rows, 2)
	require.Nil(t, got.rows[0].status)
	require.Nil(t, got.rows[1].status)

	view := stripANSI(got.View().Content)
	require.Contains(t, view, "first task")
	require.Contains(t, view, "second task")
	require.NotContains(t, view, "subscription unavailable")
}

func TestModel_InitUsesLifecycleContextForInitialLoad(t *testing.T) {
	frontend := newFrontendHarness()
	m := newTestModel(frontend.mock)

	cmd := m.Init()
	require.NotNil(t, cmd)

	m.cancelStatus()
	runBatchCmd(t, cmd)

	require.NotNil(t, frontend.listTasksContext)
	require.ErrorIs(t, frontend.listTasksContext.Err(), context.Canceled)
}

func TestModel_KeyAEntersPromptMode(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)

	next, cmd := m.Update(tea.KeyPressMsg{Text: "a"})

	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modePromptInput, got.mode)
	require.Empty(t, got.draft.prompt)
	require.True(t, got.draft.input.Focused())
}

func TestModel_KeyNEntersPromptMode(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)

	next, cmd := m.Update(tea.KeyPressMsg{Text: "n"})

	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modePromptInput, got.mode)
	require.Empty(t, got.draft.prompt)
	require.True(t, got.draft.input.Focused())
}

func TestModel_PromptInputTreatsQAsText(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	_ = m.draft.input.Focus()

	next, _ := m.Update(tea.KeyPressMsg{Text: "q"})

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modePromptInput, got.mode)
	require.Equal(t, "q", got.draft.prompt)
}

func TestModel_EnterOpensSelectedTaskAndKeepsRigRunningOnSuccess(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", TmuxSession: "repo_task_2", Provider: core.ProviderCodex},
	}

	m := newLoadedModel(frontend)
	m.selected = 1

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)

	msg := requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))
	next, follow := pending.Update(msg)
	require.Nil(t, follow)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, got.mode)
	require.NoError(t, got.err)
	require.NotNil(t, frontend.attachedTask)
	require.Equal(t, "task-2", frontend.attachedTask.ID)
	require.Equal(t, 1, frontend.attachTaskSessionCalls)
}

// leadAgentPane is the pane withLeadAgent's lead agent session runs in.
var leadAgentPane = core.TmuxPaneRef{
	Server: core.TmuxServer{SocketPath: "/tmp/tmux-501/default", PID: 42},
	ID:     "%7",
}

// withLeadAgent feeds the model a status update for task-1 whose lead agent
// session runs in leadAgentPane, next to another agent in %3.
func withLeadAgent(t *testing.T, m model) model {
	t.Helper()
	next, _ := m.Update(taskStatusUpdatedMsg{
		taskID:  "task-1",
		updates: make(chan core.TaskStatusUpdate),
		update: core.TaskStatusUpdate{
			TaskID:             "task-1",
			Provider:           core.ProviderCodex,
			Phase:              core.TaskStatusPhaseWaitingForInput,
			LeadAgentSessionID: "agent-lead",
			AgentSessions: []core.LiveAgentSession{
				{
					ID:       "agent-other",
					Provider: core.ProviderClaude,
					Pane:     core.TmuxPaneRef{Server: leadAgentPane.Server, ID: "%3"},
				},
				{ID: "agent-lead", Provider: core.ProviderCodex, Pane: leadAgentPane},
			},
		},
	})
	return asModel(t, next)
}

func TestModel_EnterJumpsToTheLeadAgentsPane(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex},
	}
	m := withLeadAgent(t, newLoadedModel(frontend))

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg := requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))
	next, _ = asModel(t, next).Update(msg)

	require.NoError(t, asModel(t, next).err)
	require.Equal(t, "task-1", frontend.attachedTask.ID)
	require.Equal(t, []*core.TmuxPaneRef{&leadAgentPane}, frontend.attachedPanes)
}

// Enter and m both report their jump with a taskOpenedMsg.
func TestModel_AJumpQuitsOnlyInATmuxPopup(t *testing.T) {
	m := newLoadedModel(newFrontendHarness())

	_, cmd := m.Update(taskOpenedMsg{})
	require.Nil(t, cmd, "in a normal pane rig keeps running")

	m.inPopup = true
	_, cmd = m.Update(taskOpenedMsg{err: errors.New("no session")})
	require.Nil(t, cmd, "a failed jump keeps the popup open to show the error")
	require.NoError(t, m.statusContext.Err())

	_, cmd = m.Update(taskOpenedMsg{})
	require.Equal(t, tea.Quit(), runCmd(t, cmd))
	require.Error(t, m.statusContext.Err())
}

func TestModel_EnterAttachesToTheSessionWithoutALiveAgent(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex},
	}
	m := newLoadedModel(frontend)
	next, _ := m.Update(taskStatusUpdatedMsg{
		taskID:  "task-1",
		updates: make(chan core.TaskStatusUpdate),
		update: core.TaskStatusUpdate{
			TaskID:   "task-1",
			Provider: core.ProviderCodex,
			Phase:    core.TaskStatusPhaseStopped,
		},
	})

	_, cmd := asModel(t, next).Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)
	requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))

	require.Equal(t, []*core.TmuxPaneRef{nil}, frontend.attachedPanes)
}

func TestModel_EnterReconnectsAndAttachesToTheSessionWhenTheLeadAgentsSessionIsGone(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex},
	}
	frontend.attachTaskSessionFn = func(_ context.Context, _ *core.Task, pane *core.TmuxPaneRef) error {
		if pane != nil {
			return core.ErrTaskSessionNotFound
		}
		return nil
	}
	m := withLeadAgent(t, newLoadedModel(frontend))

	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg := requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))

	require.NoError(t, msg.err)
	require.Equal(t, 1, frontend.reconnectTaskSessionCalls)
	// Reconnect starts its agents in new panes, so it lands on the Session.
	require.Equal(t, []*core.TmuxPaneRef{&leadAgentPane, nil}, frontend.attachedPanes)
}

func TestModel_OpenTaskFailureShowsErrorAndStaysInList(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex},
	}
	frontend.attachTaskSessionErr = errors.New("open failed")

	m := newLoadedModel(frontend)

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)

	msg := requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))
	next, follow := pending.Update(msg)
	require.Nil(t, follow)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, got.mode)
	require.ErrorContains(t, got.err, "open failed")
	require.Equal(t, 1, frontend.attachTaskSessionCalls)
}

func TestModel_EnterReconnectsWhenSessionIsMissing(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex},
	}
	attempts := 0
	frontend.attachTaskSessionFn = func(context.Context, *core.Task, *core.TmuxPaneRef) error {
		attempts++
		if attempts == 1 {
			return core.ErrTaskSessionNotFound
		}
		return nil
	}
	frontend.reconnectTaskSessionFn = func(_ context.Context, taskID string) error {
		require.Equal(t, "task-1", taskID)
		return nil
	}

	m := newLoadedModel(frontend)

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)
	require.True(t, pending.opening)
	require.Contains(t, stripANSI(pending.View().Content), "Reconnecting session")

	msg := requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))
	next, follow := pending.Update(msg)
	require.Nil(t, follow)

	got, ok := next.(model)
	require.True(t, ok)
	require.NoError(t, got.err)
	require.False(t, got.opening)
	require.Equal(t, 2, frontend.attachTaskSessionCalls)
	require.Equal(t, 1, frontend.reconnectTaskSessionCalls)
}

// Reconnect recreated the Session but could not restore one of its agents.
func TestModel_EnterAttachesAfterAReconnectThatLeftAnAgentBehind(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex},
	}
	attempts := 0
	frontend.attachTaskSessionFn = func(context.Context, *core.Task, *core.TmuxPaneRef) error {
		attempts++
		if attempts == 1 {
			return core.ErrTaskSessionNotFound
		}
		return nil
	}
	frontend.reconnectTaskSessionErr = errors.New(
		`reconnect: codex conversation codex-1 not restored: provider "codex" is not configured`,
	)
	m := newLoadedModel(frontend)

	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg := requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))
	next, _ := m.Update(msg)

	// The user lands in the Session, and the TUI says which agent is missing.
	require.Equal(t, 2, frontend.attachTaskSessionCalls)
	require.ErrorContains(t, asModel(t, next).err, "codex conversation codex-1 not restored")
}

func TestModel_EnterShowsTheReconnectErrorWhenTheSessionDidNotComeBack(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex},
	}
	frontend.attachTaskSessionErr = core.ErrTaskSessionNotFound
	frontend.reconnectTaskSessionErr = errors.New("reconnect task session: tmux failed")
	m := newLoadedModel(frontend)

	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg := requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))

	require.EqualError(t, msg.err, "reconnect task session: tmux failed")
}

func TestModel_EnterDoesNotStartAnotherOpenWhileReconnectIsPending(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{{
		ID: "task-1", DisplayName: "first task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex,
	}}
	m := newLoadedModel(frontend)

	next, firstCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, firstCmd)
	pending, ok := next.(model)
	require.True(t, ok)
	require.True(t, pending.opening)

	next, duplicateCmd := pending.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Nil(t, duplicateCmd)
	stillPending, ok := next.(model)
	require.True(t, ok)
	require.True(t, stillPending.opening)
}

func TestModel_EnterOpensExistingTaskWhileCreationIsPending(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{{
		ID: "task-1", DisplayName: "existing task", TmuxSession: "repo_task_1", Provider: core.ProviderCodex,
	}}
	m := newLoadedModel(frontend)
	m.addCreationRow("/tmp/other-repo", core.Task{})
	require.True(t, m.selectRow("task-1"))

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	opening, ok := next.(model)
	require.True(t, ok)
	require.True(t, opening.opening)

	msg := requireMsgType[taskOpenedMsg](t, runBatchCmd(t, cmd))
	next, follow := opening.Update(msg)
	require.Nil(t, follow)

	got, ok := next.(model)
	require.True(t, ok)
	require.NoError(t, got.err)
	require.NotNil(t, got.rows[got.creationRow(1)].creating)
	require.False(t, got.opening)
	require.Equal(t, 1, frontend.attachTaskSessionCalls)
}

func TestModel_CreateTaskFromPromptAppendsTaskAndStartsStatusTracking(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", RepoName: "repo-a", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", RepoName: "repo-b", Provider: core.ProviderCodex},
	}
	createdTask := &core.Task{
		ID:          "task-3",
		DisplayName: "new task",
		RepoName:    "repo-c",
		Provider:    core.ProviderCodex,
	}
	frontend.createTaskEvents = []core.TaskCreateEvent{
		{Progress: &core.TaskCreateProgressEvent{Step: core.TaskCreateProgressSuggestingName}},
		{Task: createdTask},
	}
	frontend.latestTaskStatus = map[string]*core.TaskStatusUpdate{
		"task-3": {
			TaskID: "task-3",
			Phase:  core.TaskStatusPhaseWorking,
		},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-1": make(chan core.TaskStatusUpdate, 1),
		"task-2": make(chan core.TaskStatusUpdate, 1),
		"task-3": make(chan core.TaskStatusUpdate, 1),
	}
	frontend.subscribeTaskStatus["task-3"] <- core.TaskStatusUpdate{
		TaskID: "task-3",
		Phase:  core.TaskStatusPhaseWorking,
	}

	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "fix the retry loop"

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	submitted, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, submitted.mode)
	require.Empty(t, submitted.draft.prompt)
	// The new task's row shows at once, with the cursor on it.
	require.Len(t, submitted.rows, 3)
	require.NotNil(t, submitted.selectedRow().creating)

	initialMsgs := runBatchCmd(t, cmd)
	createEvent := requireMsgType[taskCreateEventMsg](t, initialMsgs)
	requireMsgType[spinnerTickMsg](t, initialMsgs)
	require.NotNil(t, createEvent.event.Progress)
	require.Equal(t, core.TaskCreateProgressSuggestingName, createEvent.event.Progress.Step)

	next, follow := submitted.Update(createEvent)
	require.NotNil(t, follow)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, got.mode)
	require.Equal(t, core.TaskCreateProgressSuggestingName, got.selectedRow().creating.step)
	require.Contains(t, stripANSI(got.View().Content), "suggesting name")
	require.NotContains(t, stripANSI(got.View().Content), "Creating in ")

	taskCreated := runCmd(t, follow)
	next, follow = got.Update(taskCreated)
	require.NotNil(t, follow)

	got, ok = next.(model)
	require.True(t, ok)
	require.Len(t, got.rows, 3)
	require.Equal(t, modeBrowse, got.mode)
	require.Empty(t, got.draft.prompt)
	require.Equal(t, "task-3", got.rows[len(got.rows)-1].task.ID)
	require.Nil(t, got.rows[len(got.rows)-1].creating)
	require.Equal(t, "fix the retry loop", frontend.createInput.Prompt)
	require.Equal(t, core.ProviderCodex, frontend.createInput.Provider)
	require.Empty(t, frontend.createInput.Source.PullRequest)
	// Tasks created in the TUI are never linked to a parent task.
	require.False(t, frontend.createInput.LinkToCallingTask)
	require.Equal(t, 1, frontend.createTaskStreamCalls)

	frontend.listTasks = append(frontend.listTasks, createdTask)
	msgs := runBatchCmd(t, follow)
	// The tasks reload, the Launch defaults the daemon saved are fetched again,
	// and the new task's status is tracked.
	require.Len(t, msgs, 3)
	requireMsgType[launchDefaultsLoadedMsg](t, msgs)
	tasksLoaded := requireMsgType[tasksLoadedMsg](t, msgs)
	next, _ = got.Update(tasksLoaded)
	got, ok = next.(model)
	require.True(t, ok)
	require.Len(t, got.rows, 3)
	require.Empty(t, frontend.latestTaskStatusCalls)
	require.Equal(t, []string{"task-3"}, frontend.subscribeTaskStatusCalls)
	require.Equal(t, 1, frontend.listTasksCalls)

	ready := requireMsgType[taskStatusSubscriptionReadyMsg](t, msgs)
	next, wait := got.Update(ready)
	got, ok = next.(model)
	require.True(t, ok)
	statusMsg := runCmd(t, wait)
	next, _ = got.Update(statusMsg)
	got, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, got.rows[2].status)
	require.Equal(t, core.TaskStatusPhaseWorking, got.rows[2].status.Phase)
}

func TestModel_CreateTaskFromPromptUsesMovedToRepoInsteadOfLaunchCwd(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			DisplayName: "repo a task",
			RepoRoot:    "/tmp/repo-a",
			RepoName:    "repo-a",
			Provider:    core.ProviderCodex,
		},
	}
	frontend.createTaskEvents = []core.TaskCreateEvent{
		{Task: &core.Task{ID: "task-2", DisplayName: "new task", Provider: core.ProviderCodex}},
	}

	m := newLoadedModel(frontend)
	m.launchCwd = "/tmp/repo-b/subdir"
	m.selected = 0
	m.cursorMoved = true
	m.mode = modePromptInput
	m.draft.prompt = "fix the retry loop"

	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	runBatchCmd(t, cmd)
	require.Equal(t, "/tmp/repo-a", frontend.createInput.Cwd)
}

func TestModel_CreateTaskReloadsAuthoritativeTaskSnapshotWhenCreateResponseIsPartial(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", RepoName: "repo-a", Provider: core.ProviderCodex},
	}
	createdTask := &core.Task{
		ID:       "task-2",
		Prompt:   "testing if new rig things work",
		Provider: core.ProviderCodex,
	}
	frontend.createTaskEvents = []core.TaskCreateEvent{
		{Progress: &core.TaskCreateProgressEvent{Step: core.TaskCreateProgressSuggestingName}},
		{Task: createdTask},
	}
	frontend.latestTaskStatus = map[string]*core.TaskStatusUpdate{
		"task-2": {
			TaskID: "task-2",
			Phase:  core.TaskStatusPhaseStarting,
		},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-2": make(chan core.TaskStatusUpdate, 1),
	}

	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "testing if new rig things work"

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	submitted, ok := next.(model)
	require.True(t, ok)

	initialMsgs := runBatchCmd(t, cmd)
	progressMsg := requireMsgType[taskCreateEventMsg](t, initialMsgs)
	_, follow := submitted.Update(progressMsg)
	require.NotNil(t, follow)

	taskCreated := runCmd(t, follow)
	next, follow = submitted.Update(taskCreated)
	require.NotNil(t, follow)

	pendingReload, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, "task-2", pendingReload.rows[len(pendingReload.rows)-1].task.ID)

	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", RepoName: "repo-a", Provider: core.ProviderCodex},
		{
			ID:           "task-2",
			DisplayName:  "verify new rig behavior",
			Prompt:       "testing if new rig things work",
			RepoName:     "rig",
			BranchName:   "feat/verify-new-rig-behavior",
			WorktreePath: "/tmp/rig-verify-new-rig-behavior",
			Provider:     core.ProviderCodex,
		},
	}

	followMsgs := runBatchCmd(t, follow)
	tasksLoaded := requireMsgType[tasksLoadedMsg](t, followMsgs)
	next, _ = pendingReload.Update(tasksLoaded)
	reloaded, ok := next.(model)
	require.True(t, ok)

	selected := reloaded.selectedRow()
	require.NotNil(t, selected)
	require.NotNil(t, selected.task)
	require.Equal(t, "task-2", selected.task.ID)
	require.Equal(t, "verify new rig behavior", selected.task.DisplayName)
	require.Equal(t, "rig", selected.task.RepoName)
	require.Equal(t, "feat/verify-new-rig-behavior", selected.task.BranchName)
	require.Equal(t, "/tmp/rig-verify-new-rig-behavior", selected.task.WorktreePath)

	view := stripANSI(reloaded.View().Content)
	require.Contains(t, view, "verify new rig behavior")
	require.Contains(t, view, "testing if new rig things work")
}

func TestModel_EnterWithBlankPromptDoesNothing(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "   "

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})

	require.Nil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modePromptInput, got.mode)
	require.Equal(t, "   ", got.draft.prompt)
	require.Len(t, got.rows, len(m.rows))
	require.Zero(t, frontend.createTaskStreamCalls)
}

func TestModel_PasteIntoPromptInputAppendsPastedText(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "existing "
	_ = m.draft.input.Focus()

	next, cmd := m.Update(tea.PasteMsg{Content: "copied text\nnext line"})

	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modePromptInput, got.mode)
	require.Equal(t, "existing copied text\nnext line", got.draft.prompt)
	require.NoError(t, got.draft.err)
}

func TestModel_CreateTaskFailureDiscardsDraftAndPreservesListView(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", RepoName: "repo-a", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", RepoName: "repo-b", Provider: core.ProviderCodex},
	}
	frontend.createTaskEvents = []core.TaskCreateEvent{
		{Progress: &core.TaskCreateProgressEvent{Step: core.TaskCreateProgressCreatingWorktree}},
		{Err: errors.New("create failed")},
	}

	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "fix the retry loop"

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, pending.mode)
	require.Len(t, pending.rows, 3)

	initialMsgs := runBatchCmd(t, cmd)
	progressMsg := requireMsgType[taskCreateEventMsg](t, initialMsgs)
	requireMsgType[spinnerTickMsg](t, initialMsgs)
	require.NotNil(t, progressMsg.event.Progress)

	next, follow := pending.Update(progressMsg)
	require.NotNil(t, follow)

	withProgress, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, core.TaskCreateProgressCreatingWorktree, withProgress.selectedRow().creating.step)
	require.Contains(t, stripANSI(withProgress.View().Content), "creating worktree")

	createFailed := runCmd(t, follow)
	next, follow = withProgress.Update(createFailed)
	// Its end reloads the tasks and fetches the Launch defaults the daemon
	// holds.
	followMsgs := runBatchCmd(t, follow)
	requireMsgType[launchDefaultsLoadedMsg](t, followMsgs)
	requireMsgType[tasksLoadedMsg](t, followMsgs)

	// Failing before it had a task, the creation leaves no row.
	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, got.mode)
	require.Empty(t, got.draft.prompt)
	require.ErrorContains(t, got.err, "create failed")
	require.Len(t, got.rows, 2)
	require.Empty(t, frontend.latestTaskStatusCalls)
	require.Empty(t, frontend.subscribeTaskStatusCalls)

	view := stripANSI(got.View().Content)
	require.Contains(t, view, "RIG")
	require.Contains(t, view, "first task")
	require.NotContains(t, view, "creating worktree")
	require.Contains(t, view, "create failed")
	require.NotContains(t, view, "Loading tasks...")
	require.NotContains(t, view, "Creating in ")
}

func TestModel_CreateTaskFailureWithTaskSnapshotEnablesRetry(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", RepoName: "repo-a", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", RepoName: "repo-b", Provider: core.ProviderCodex},
	}
	failedTask := &core.Task{
		ID:             "task-3",
		DisplayName:    "live sync for embeddings",
		RepoName:       "repo-a",
		Provider:       core.ProviderCodex,
		CreationStatus: core.TaskCreationStatusFailed,
		CreationStep:   core.TaskCreateProgressPreparingWorkspace,
		CreationError:  "setup workspace: database not setup",
	}
	frontend.createTaskEvents = []core.TaskCreateEvent{
		{Progress: &core.TaskCreateProgressEvent{Step: core.TaskCreateProgressPreparingWorkspace}},
		{Err: errors.New("setup workspace: database not setup"), Task: failedTask},
	}

	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "live sync for embeddings"

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)

	initialMsgs := runBatchCmd(t, cmd)
	progressMsg := requireMsgType[taskCreateEventMsg](t, initialMsgs)
	next, follow := pending.Update(progressMsg)
	require.NotNil(t, follow)

	withProgress, ok := next.(model)
	require.True(t, ok)
	createFailed := runCmd(t, follow)
	next, follow = withProgress.Update(createFailed)
	requireMsgType[launchDefaultsLoadedMsg](t, runBatchCmd(t, follow))

	// The row keeps the failed task, under its repository, with the cursor.
	got, ok := next.(model)
	require.True(t, ok)
	require.ErrorContains(t, got.err, "database not setup")
	require.Len(t, got.rows, 3)
	require.NotNil(t, got.selectedRow())
	require.Equal(t, "task-3", got.selectedRow().task.ID)
	require.Nil(t, got.selectedRow().creating)
	require.Equal(t, core.TaskCreationStatusFailed, got.selectedRow().task.CreationStatus)
	symbol, _ := got.taskRowSymbol(*got.selectedRow())
	require.Equal(t, iconFailed, symbol)

	view := stripANSI(got.View().Content)
	require.Contains(t, view, "live sync for embeddings")
	require.Contains(t, view, "setup workspace: database not setup")
	require.Contains(t, view, "R retry")

	next, retryCmd := got.Update(tea.KeyPressMsg{Text: "R"})
	require.NotNil(t, retryCmd)

	retrying, ok := next.(model)
	require.True(t, ok)
	require.NotNil(t, retrying.selectedRow().creating)
	require.NotContains(t, stripANSI(retrying.View().Content), "R retry")
	dataMsgs(t, retryCmd)
	require.Equal(t, "task-3", frontend.retryTaskID)
	require.Equal(t, 1, frontend.retryTaskStreamCalls)
}

func TestModel_RetryFailedTaskCreationStreamsProgress(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:             "task-1",
			DisplayName:    "first task",
			RepoName:       "repo-a",
			Provider:       core.ProviderCodex,
			CreationStatus: core.TaskCreationStatusFailed,
			CreationStep:   core.TaskCreateProgressPreparingWorkspace,
			CreationError:  "setup workspace: docker daemon unavailable",
		},
	}
	frontend.retryTaskEvents = []core.TaskCreateEvent{
		{Progress: &core.TaskCreateProgressEvent{Step: core.TaskCreateProgressPreparingWorkspace}},
		{Task: &core.Task{
			ID:             "task-1",
			DisplayName:    "first task",
			RepoName:       "repo-a",
			Provider:       core.ProviderCodex,
			CreationStatus: core.TaskCreationStatusReady,
		}},
	}

	m := newLoadedModel(frontend)

	next, cmd := m.Update(tea.KeyPressMsg{Text: "R"})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)
	require.NotNil(t, pending.rows[0].creating)
	require.Equal(t, core.TaskCreateProgressPreparingWorkspace, pending.rows[0].creating.step)

	initialMsgs := runBatchCmd(t, cmd)
	require.Equal(t, "task-1", frontend.retryTaskID)
	require.Equal(t, 1, frontend.retryTaskStreamCalls)
	progressMsg := requireMsgType[taskCreateEventMsg](t, initialMsgs)
	requireMsgType[spinnerTickMsg](t, initialMsgs)
	require.NotNil(t, progressMsg.event.Progress)
	require.Equal(t, core.TaskCreateProgressPreparingWorkspace, progressMsg.event.Progress.Step)

	next, follow := pending.Update(progressMsg)
	require.NotNil(t, follow)
	withProgress, ok := next.(model)
	require.True(t, ok)
	require.Contains(t, stripANSI(withProgress.View().Content), "first task  preparing workspace")

	taskRetried := runCmd(t, follow)
	next, _ = withProgress.Update(taskRetried)
	got, ok := next.(model)
	require.True(t, ok)
	require.Nil(t, got.rows[0].creating)
	require.Equal(t, core.TaskCreationStatusReady, got.rows[0].task.CreationStatus)
}

func TestModel_CreateTaskFromPromptReturnsToBrowseImmediatelyAndKeepsOverviewUsable(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", RepoName: "repo-a", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", RepoName: "repo-b", Provider: core.ProviderCodex},
	}
	frontend.createTaskEvents = []core.TaskCreateEvent{
		{Progress: &core.TaskCreateProgressEvent{Step: core.TaskCreateProgressSuggestingName}},
	}

	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "fix the retry loop"

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	submitted, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, submitted.mode)
	require.Len(t, submitted.rows, 3)
	require.Equal(t, 2, submitted.selected)

	next, navCmd := submitted.Update(tea.KeyPressMsg{Text: "k"})
	require.Nil(t, navCmd)

	navigated, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, 1, navigated.selected)
	require.NotNil(t, navigated.rows[2].creating)

	// Another task can be written while the first one creates.
	next, _ = navigated.Update(tea.KeyPressMsg{Text: "n"})
	composing, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modePromptInput, composing.mode)
	require.NotNil(t, composing.rows[2].creating)
}

func TestPromptInputView_RendersPromptTextBox(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "fix the retry loop"

	view := stripANSI(m.View().Content)
	require.Contains(t, view, "╭")
	require.Contains(t, view, "fix the retry loop")
	require.Contains(t, view, "╰")
	require.Contains(t, view, "┃")
}

func TestModel_PendingCreateStillAllowsQuitKeys(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.addCreationRow("/tmp/repo", core.Task{})

	for _, msg := range []tea.KeyPressMsg{
		{Text: "q"},
		{Code: 'c', Mod: tea.ModCtrl},
	} {
		next, cmd := m.Update(msg)
		require.NotNil(t, cmd)

		_, ok := next.(model)
		require.True(t, ok)

		quitMsg := runCmd(t, cmd)
		_, ok = quitMsg.(tea.QuitMsg)
		require.True(t, ok)
	}
}

func TestModel_ShimmerTickAdvancesAndReschedulesWhileOpening(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.opening = true

	next, cmd := m.Update(shimmerTickMsg{})
	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, 1, got.shimmerTick)

	msg := runCmd(t, cmd)
	_, ok = msg.(shimmerTickMsg)
	require.True(t, ok)
}

// A row whose task is being created takes no action until the creation
// replies, while the other rows go on taking theirs.
func TestModel_CreatingRowIgnoresEnterCleanupAndRetry(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{{
		ID: "task-1", DisplayName: "Task one", RepoRoot: "/tmp/repo", RepoName: "repo",
		CreationStatus: core.TaskCreationStatusFailed, CreationStep: core.TaskCreateProgressPreparingWorkspace,
	}}
	m := newLoadedModel(frontend)
	m.addCreationRow("/tmp/repo", core.Task{})
	m.retryTaskCreation(frontend.listTasks[0], "")

	for name, model := range map[string]model{
		"new task row":       m,
		"retried task's row": func() model { m := m; m.selectRow("creating:2"); return m }(),
	} {
		for _, key := range []tea.KeyPressMsg{{Code: tea.KeyEnter}, {Text: "x"}, {Text: "R"}} {
			next, cmd := model.Update(key)
			got := asModel(t, next)
			require.Nil(t, cmd, "%s: %s", name, key.String())
			require.Equal(t, modeBrowse, got.mode, "%s: %s", name, key.String())
			require.False(t, got.opening, "%s: %s", name, key.String())
		}
	}
	require.Zero(t, frontend.attachTaskSessionCalls)
	require.Zero(t, frontend.retryTaskStreamCalls)
}

func TestModel_CleanupStillOpensOnAnotherRowWhileATaskCreates(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{{ID: "task-1", DisplayName: "Task one", RepoRoot: "/tmp/repo"}}
	m := newLoadedModel(frontend)
	m.addCreationRow("/tmp/repo", core.Task{})
	require.True(t, m.selectRow("task-1"))

	next, _ := m.Update(tea.KeyPressMsg{Text: "x"})

	got := asModel(t, next)
	require.Equal(t, modeCleanupConfirm, got.mode)
	require.Equal(t, "task-1", got.cleanup.task.ID)
}

func TestModel_EscCancelsPromptMode(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "fix the retry loop"

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})

	require.Nil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, got.mode)
	require.Empty(t, got.draft.prompt)
	require.Zero(t, frontend.createTaskStreamCalls)
}

func TestModel_CtrlPFromPromptModeLoadsRepoPullRequests(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			DisplayName: "first task",
			RepoRoot:    "/tmp/repo",
			RepoName:    "repo",
			Provider:    core.ProviderCodex,
		},
	}
	frontend.listRepoPullRequests = []core.RepoPullRequest{
		{Number: 42, Title: "Auth rewrite", BranchName: "feat/auth", State: core.PRStateDraft},
	}

	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "typed already"

	next, cmd := m.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modePRPicker, pending.mode)
	require.Equal(t, "typed already", pending.draft.prompt)

	msg := runCmd(t, cmd)
	loaded, ok := msg.(repoPullRequestsLoadedMsg)
	require.True(t, ok)
	require.Equal(t, "/tmp/repo", loaded.repoRoot)
	require.Equal(t, "repo", loaded.repoName)

	next, _ = pending.Update(loaded)
	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, "/tmp/repo", frontend.listRepoPullRequestsCwd)
	require.Equal(t, modePRPicker, got.mode)
	require.Len(t, got.draft.prs, 1)
}

func TestModel_CtrlPFromPromptModeUsesMovedToRepoInsteadOfLaunchCwd(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{
			ID:          "task-1",
			DisplayName: "repo a task",
			RepoRoot:    "/tmp/repo-a",
			RepoName:    "repo-a",
			Provider:    core.ProviderCodex,
		},
	}

	m := newLoadedModel(frontend)
	m.launchCwd = "/tmp/repo-b/subdir"
	m.selected = 0
	m.cursorMoved = true
	m.mode = modePromptInput

	next, cmd := m.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)

	msg := runCmd(t, cmd)
	loaded, ok := msg.(repoPullRequestsLoadedMsg)
	require.True(t, ok)
	require.Equal(t, "/tmp/repo-a", loaded.repoRoot)
	require.Equal(t, "repo-a", loaded.repoName)

	_, _ = pending.Update(loaded)
	require.Equal(t, "/tmp/repo-a", frontend.listRepoPullRequestsCwd)
}

func TestPRPickerView_ShowsDuplicateRowsAsDisabled(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.mode = modePRPicker
	m.draft.repoName = "repo"
	m.draft.prs = []core.RepoPullRequest{
		{Number: 42, Title: "Auth rewrite", BranchName: "feat/auth", State: core.PRStateDraft, HasExistingTask: true},
	}

	view := stripANSI(m.View().Content)
	require.Contains(t, view, "PRs: repo")
	require.Contains(t, view, "Auth rewrite")
	require.Contains(t, view, "branch checked out")
	require.NotContains(t, view, "already has workspace")
}

func TestPRPickerView_ScrollsToKeepTheCursorInView(t *testing.T) {
	m := newLoadedModel(newFrontendHarness())
	m.width, m.height = 80, 20
	m.mode = modePRPicker
	for i := range 20 {
		m.draft.prs = append(m.draft.prs, core.RepoPullRequest{
			Number: i, Title: "pr-title-" + strconv.Itoa(100+i), BranchName: "b",
		})
	}
	m.draft.prSelected = 15

	view := stripANSI(m.View().Content)
	require.LessOrEqual(t, strings.Count(view, "\n")+1, 20)
	require.Contains(t, view, "pr-title-115")
	require.NotContains(t, view, "pr-title-100")
	require.Contains(t, view, taskListScrollbarThumb)
	require.Contains(t, view, "enter create")
}

func TestModel_PRPickerEnterCreatesTaskFromSelectedPR(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.createTaskEvents = []core.TaskCreateEvent{
		{
			Task: &core.Task{
				ID:          "task-2",
				DisplayName: "PR #42 Auth rewrite",
				RepoName:    "repo",
				Provider:    core.ProviderCodex,
			},
		},
	}
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "existing task", RepoName: "repo", Provider: core.ProviderCodex},
	}
	frontend.subscribeTaskStatus = map[string]chan core.TaskStatusUpdate{
		"task-2": make(chan core.TaskStatusUpdate),
	}
	frontend.latestTaskStatus = map[string]*core.TaskStatusUpdate{}

	m := newLoadedModel(frontend)
	m.mode = modePRPicker
	m.draft.prompt = "typed already"
	m.draft.repoRoot = "/tmp/repo"
	m.draft.repoName = "repo"
	m.draft.prs = []core.RepoPullRequest{
		{Number: 42, Title: "Auth rewrite", BranchName: "feat/auth", State: core.PRStateDraft},
	}

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, pending.mode)
	require.NotNil(t, pending.selectedRow().creating)
	view := stripANSI(pending.View().Content)
	require.Contains(t, view, "n new   m main   r refresh   c copy prompt   space details   x clean   q quit")
	require.Contains(t, view, "creating task")
	require.NotContains(t, view, "suggesting name")
	require.Less(t, strings.Index(view, "existing task"), strings.Index(view, "creating task"))

	msgs := runBatchCmd(t, cmd)
	createMsg := requireMsgType[taskCreateEventMsg](t, msgs)
	requireMsgType[spinnerTickMsg](t, msgs)
	require.NotNil(t, createMsg.event.Task)
	require.Equal(t, "/tmp/repo", frontend.createInput.Cwd)
	require.Equal(t, core.ProviderCodex, frontend.createInput.Provider)
	require.NotNil(t, frontend.createInput.Source.PullRequest)
	require.Equal(t, 42, frontend.createInput.Source.PullRequest.Number)
	require.Equal(t, "feat/auth", frontend.createInput.Source.PullRequest.BranchName)
	require.False(t, frontend.createInput.LinkToCallingTask)
}

func TestModel_PRPickerCreateFailureReturnsToBrowseWithProgressAndError(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "existing task", RepoName: "repo", Provider: core.ProviderCodex},
	}
	frontend.createTaskEvents = []core.TaskCreateEvent{
		{Progress: &core.TaskCreateProgressEvent{Step: core.TaskCreateProgressCreatingWorktree}},
		{Err: errors.New("create failed")},
	}

	m := newLoadedModel(frontend)
	m.mode = modePRPicker
	m.draft.repoRoot = "/tmp/repo"
	m.draft.repoName = "repo"
	m.draft.prs = []core.RepoPullRequest{
		{Number: 42, Title: "Auth rewrite", BranchName: "feat/auth", State: core.PRStateDraft},
	}

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, pending.mode)
	view := stripANSI(pending.View().Content)
	require.Contains(t, view, "creating task")
	require.NotContains(t, view, "suggesting name")

	initialMsgs := runBatchCmd(t, cmd)
	progressMsg := requireMsgType[taskCreateEventMsg](t, initialMsgs)
	requireMsgType[spinnerTickMsg](t, initialMsgs)
	require.NotNil(t, progressMsg.event.Progress)

	next, follow := pending.Update(progressMsg)
	require.NotNil(t, follow)

	withProgress, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, withProgress.mode)
	view = stripANSI(withProgress.View().Content)
	require.Contains(t, view, "creating worktree")

	createFailed := runCmd(t, follow)
	next, follow = withProgress.Update(createFailed)
	requireMsgType[launchDefaultsLoadedMsg](t, runBatchCmd(t, follow))

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, got.mode)
	require.ErrorContains(t, got.err, "create failed")
	require.Len(t, got.rows, 1)

	view = stripANSI(got.View().Content)
	require.Contains(t, view, "n new   m main   r refresh   c copy prompt   space details   x clean   q quit")
	require.NotContains(t, view, "creating worktree")
	require.Contains(t, view, "create failed")
}

func TestModel_EscFromPRPickerReturnsToPromptMode(t *testing.T) {
	frontend := newFrontendHarness()
	m := newLoadedModel(frontend)
	m.mode = modePRPicker
	m.draft.prompt = "typed already"

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})

	require.NotNil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modePromptInput, got.mode)
	require.Equal(t, "typed already", got.draft.prompt)
	require.True(t, got.draft.input.Focused())
}

func TestModel_KeyXEntersCleanupConfirmMode(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{{ID: "task-1", DisplayName: "first task"}}

	m := newLoadedModel(frontend)
	next, cmd := m.Update(tea.KeyPressMsg{Text: "x"})

	require.Nil(t, cmd)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeCleanupConfirm, got.mode)
}

func TestModel_ConfirmCleanupDeletesTaskAndRemovesRow(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", Provider: core.ProviderCodex},
	}

	m := newLoadedModel(frontend)
	m.selected = 1
	m = pressKey(t, m, tea.KeyPressMsg{Text: "x"})
	require.Equal(t, modeCleanupConfirm, m.mode)

	next, cmd := m.Update(tea.KeyPressMsg{Text: "y"})
	require.NotNil(t, cmd)

	// The delete runs in the background: the list is back at once, with the
	// row marked as going.
	pending, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, pending.mode)
	require.True(t, pending.deleting["task-2"])
	row := rowContent(pending.renderRow(1, pending.rows[1], taskRowLayoutFor(100)))
	require.Contains(t, row, iconRemoving+" second task")

	taskDeleted, ok := runCmd(t, cmd).(taskDeletedMsg)
	require.True(t, ok)

	next, follow := pending.Update(taskDeleted)
	require.Nil(t, follow)

	got, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, modeBrowse, got.mode)
	require.Empty(t, got.deleting)
	require.Len(t, got.rows, 1)
	require.Equal(t, "task-1", got.rows[0].task.ID)
	require.Equal(t, 0, got.selected)
	require.Equal(t, []string{"task-2"}, frontend.deleteTaskIDs)
}

func TestModel_ListStaysUsableWhileATaskIsDeleted(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", Provider: core.ProviderCodex},
		{ID: "task-3", DisplayName: "third task", Provider: core.ProviderCodex},
	}

	m := newLoadedModel(frontend)
	m = pressKey(t, m, tea.KeyPressMsg{Text: "x"})
	next, cmd := m.Update(tea.KeyPressMsg{Text: "y"})
	taskDeleted, ok := runCmd(t, cmd).(taskDeletedMsg)
	require.True(t, ok)
	m = asModel(t, next)
	require.Contains(t, stripANSI(m.View().Content), iconRemoving+" first task")

	// The task being deleted takes no action.
	m = pressKey(t, m, tea.KeyPressMsg{Text: "x"})
	require.Equal(t, modeBrowse, m.mode)
	next, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Nil(t, cmd)
	require.False(t, asModel(t, next).opening)

	// The cursor moves on and a new task's prompt opens while it goes; its
	// reply leaves both as they are.
	m = pressKey(t, m, tea.KeyPressMsg{Code: 'j', Text: "j"})
	m = pressKey(t, m, tea.KeyPressMsg{Text: "n"})
	require.Equal(t, modePromptInput, m.mode)

	next, _ = m.Update(taskDeleted)
	got := asModel(t, next)
	require.Equal(t, modePromptInput, got.mode)
	require.Len(t, got.rows, 2)
	require.Equal(t, "task-2", got.rows[got.selected].task.ID)
}

func TestModel_CleanupFailurePreservesRowsAndShowsError(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", Provider: core.ProviderCodex},
	}
	frontend.deleteTaskErr = errors.New("cleanup failed")

	m := newLoadedModel(frontend)
	m = pressKey(t, m, tea.KeyPressMsg{Text: "x"})

	next, cmd := m.Update(tea.KeyPressMsg{Text: "y"})
	require.NotNil(t, cmd)

	pending, ok := next.(model)
	require.True(t, ok)
	require.True(t, pending.deleting["task-1"])

	taskDeleted, ok := runCmd(t, cmd).(taskDeletedMsg)
	require.True(t, ok)

	next, _ = pending.Update(taskDeleted)

	got, ok := next.(model)
	require.True(t, ok)
	require.Empty(t, got.deleting)
	require.Equal(t, modeBrowse, got.mode)
	require.Len(t, got.rows, 1)
	require.ErrorContains(t, got.err, "cleanup failed")
}

// newTestModel builds a model with no launch cwd and the default build version.
func newTestModel(frontend core.TaskFrontend) model {
	return newModel(frontend, "", "")
}

func newLoadedModel(frontend *frontendHarness) model {
	setup := frontend.providerSetup
	if setup == nil {
		setup = &core.ProviderSetup{
			Configured: []core.Provider{core.ProviderCodex},
			Default:    core.ProviderCodex,
		}
	}
	m := newModel(frontend.mock, "/tmp/repo", "")
	m.loading = false
	m.detailsHidden = false
	m.rows = rowsFromTasks(frontend.listTasks)
	m.providerSetup = setup
	return m
}

// initModel runs Init, applies the provider setup message, and returns the
// updated model plus the tasks-loaded message for the test to apply.
func initModel(t *testing.T, m model) (model, tea.Msg) {
	t.Helper()
	msgs := runBatchCmd(t, m.Init())
	setupMsg := requireMsgType[providerSetupLoadedMsg](t, msgs)
	next, _ := m.Update(setupMsg)
	got, ok := next.(model)
	require.True(t, ok)
	return got, requireMsgType[tasksLoadedMsg](t, msgs)
}

func runCmd(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	require.NotNil(t, cmd)
	return cmd()
}

func runBatchCmd(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	msg := runCmd(t, cmd)
	batch, ok := msg.(tea.BatchMsg)
	require.True(t, ok)

	msgs := make([]tea.Msg, 0, len(batch))
	for _, batchCmd := range batch {
		msgs = append(msgs, runCmd(t, batchCmd))
	}
	return msgs
}

// msgsOfType returns the messages of type T among msgs.
func msgsOfType[T tea.Msg](msgs []tea.Msg) []T {
	var typed []T
	for _, msg := range msgs {
		if match, ok := msg.(T); ok {
			typed = append(typed, match)
		}
	}
	return typed
}

func requireMsgType[T tea.Msg](t *testing.T, msgs []tea.Msg) T {
	t.Helper()

	for _, msg := range msgs {
		typed, ok := msg.(T)
		if ok {
			return typed
		}
	}

	var zero T
	t.Fatalf("message of type %T not found", zero)
	return zero
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string {
	return ansiPattern.ReplaceAllString(s, "")
}

type frontendHarness struct {
	mock *core.MockTaskFrontend

	listTasks                   []*core.Task
	listTasksContext            context.Context
	listTasksErr                error
	listTasksCalls              int
	listRepoPullRequests        []core.RepoPullRequest
	listRepoPullRequestsErr     error
	listRepoPullRequestsCwd     string
	taskPullRequests            map[string]core.TaskPullRequests
	taskPullRequestsErr         map[string]error
	taskPullRequestsCalls       []string
	storedTaskPullRequests      map[string]core.TaskPullRequests
	storedTaskPullRequestsCalls []string
	attachedTask                *core.Task
	attachedPanes               []*core.TmuxPaneRef
	attachTaskSessionErr        error
	attachTaskSessionCalls      int
	attachTaskSessionFn         func(context.Context, *core.Task, *core.TmuxPaneRef) error
	reconnectTaskSessionErr     error
	reconnectTaskSessionFn      func(context.Context, string) error
	reconnectTaskSessionCalls   int
	createInput                 core.CreateTaskInput
	createTaskEvents            []core.TaskCreateEvent
	createTaskStreamErr         error
	createTaskStreamCalls       int
	retryTaskID                 string
	retryExistingBranch         core.ExistingBranchAction
	retryTaskEvents             []core.TaskCreateEvent
	retryTaskStreamErr          error
	retryTaskStreamCalls        int
	deleteTaskErr               error
	deleteTaskIDs               []string
	removeAgentErr              error
	// removedAgents are the agent sessions RemoveAgentSession received, each
	// as "task/agent".
	removedAgents               []string
	latestTaskStatus            map[string]*core.TaskStatusUpdate
	latestTaskStatusErr         map[string]error
	latestTaskStatusCalls       []string
	getTaskUsage                map[string]*core.TaskUsage
	getTaskUsageErr             map[string]error
	getTaskUsageCalls           []string
	getTaskActivity             map[string][]core.TaskActivityEvent
	getTaskActivityErr          map[string]error
	getTaskActivityCalls        []string
	subscribeTaskStatus         map[string]chan core.TaskStatusUpdate
	subscribeTaskStatusErr      map[string]error
	subscribeTaskStatusCalls    []string
	subscribeTaskStatusContexts map[string]context.Context
	providerSetup               *core.ProviderSetup
	providerSetupErr            error
	getProviderSetupCalls       int
	savedProviderSetup          *core.ProviderSetup
	saveProviderSetupErr        error
	saveProviderSetupContext    context.Context
	detections                  []core.ProviderDetection
	detectProvidersErr          error
	detectProvidersCalls        int
	providerModels              map[core.Provider][]core.ProviderModel
	providerModelsErr           map[core.Provider]error
	providerModelsCalls         []core.Provider
	providerModelsContexts      []context.Context
	launchDefaults              map[core.Provider]core.LaunchChoice
	launchDefaultsErr           error
	launchDefaultsCalls         int
	launchDefaultsContext       context.Context
	savedLaunchDefaults         map[core.Provider]core.LaunchChoice
	saveLaunchDefaultErr        map[core.Provider]error
	saveLaunchDefaultContexts   []context.Context
	// saveCalls names each provider setup and Launch default save in the
	// order they ran, failed ones too.
	saveCalls          []string
	repoDirs           []string
	getRepoDirsErr     error
	getRepoDirsCalls   int
	savedRepoDirs      [][]string
	saveRepoDirsErr    error
	repoDirSuggestion  string
	suggestRepoDirErr  error
	suggestRepoDirCwds []string
}

func newFrontendHarness() *frontendHarness {
	frontend := &frontendHarness{
		mock:                        &core.MockTaskFrontend{},
		subscribeTaskStatusContexts: make(map[string]context.Context),
		providerSetup: &core.ProviderSetup{
			Configured: []core.Provider{core.ProviderCodex},
			Default:    core.ProviderCodex,
		},
	}
	frontend.mock.EXPECT().GetProviderSetup(mock.Anything).RunAndReturn(
		func(context.Context) (*core.ProviderSetup, error) {
			frontend.getProviderSetupCalls++
			if frontend.providerSetupErr != nil {
				return nil, frontend.providerSetupErr
			}
			return frontend.providerSetup, nil
		},
	).Maybe()
	frontend.mock.EXPECT().SaveProviderSetup(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, setup core.ProviderSetup) error {
			frontend.saveCalls = append(frontend.saveCalls, "setup")
			frontend.saveProviderSetupContext = ctx
			if frontend.saveProviderSetupErr != nil {
				return frontend.saveProviderSetupErr
			}
			saved := setup
			frontend.savedProviderSetup = &saved
			return nil
		},
	).Maybe()
	frontend.mock.EXPECT().DetectProviders(mock.Anything).RunAndReturn(
		func(context.Context) ([]core.ProviderDetection, error) {
			frontend.detectProvidersCalls++
			if frontend.detectProvidersErr != nil {
				return nil, frontend.detectProvidersErr
			}
			return append([]core.ProviderDetection(nil), frontend.detections...), nil
		},
	).Maybe()
	frontend.mock.EXPECT().ListProviderModels(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, provider core.Provider) ([]core.ProviderModel, error) {
			frontend.providerModelsCalls = append(frontend.providerModelsCalls, provider)
			frontend.providerModelsContexts = append(frontend.providerModelsContexts, ctx)
			if err := frontend.providerModelsErr[provider]; err != nil {
				return nil, err
			}
			return frontend.providerModels[provider], nil
		},
	).Maybe()
	frontend.mock.EXPECT().GetLaunchDefaults(mock.Anything).RunAndReturn(
		func(ctx context.Context) (map[core.Provider]core.LaunchChoice, error) {
			frontend.launchDefaultsCalls++
			frontend.launchDefaultsContext = ctx
			if frontend.launchDefaultsErr != nil {
				return nil, frontend.launchDefaultsErr
			}
			return frontend.launchDefaults, nil
		},
	).Maybe()
	frontend.mock.EXPECT().SaveLaunchDefault(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, provider core.Provider, choice core.LaunchChoice) error {
			frontend.saveCalls = append(frontend.saveCalls, string(provider))
			frontend.saveLaunchDefaultContexts = append(frontend.saveLaunchDefaultContexts, ctx)
			if err := frontend.saveLaunchDefaultErr[provider]; err != nil {
				return err
			}
			if frontend.savedLaunchDefaults == nil {
				frontend.savedLaunchDefaults = make(map[core.Provider]core.LaunchChoice)
			}
			frontend.savedLaunchDefaults[provider] = choice
			return nil
		},
	).Maybe()
	frontend.mock.EXPECT().GetRepoDirs(mock.Anything).RunAndReturn(
		func(context.Context) ([]string, error) {
			frontend.getRepoDirsCalls++
			if frontend.getRepoDirsErr != nil {
				return nil, frontend.getRepoDirsErr
			}
			return append([]string(nil), frontend.repoDirs...), nil
		},
	).Maybe()
	frontend.mock.EXPECT().SaveRepoDirs(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, dirs []string) error {
			frontend.savedRepoDirs = append(frontend.savedRepoDirs, append([]string(nil), dirs...))
			return frontend.saveRepoDirsErr
		},
	).Maybe()
	frontend.mock.EXPECT().SuggestRepoDir(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, cwd string) (string, error) {
			frontend.suggestRepoDirCwds = append(frontend.suggestRepoDirCwds, cwd)
			if frontend.suggestRepoDirErr != nil {
				return "", frontend.suggestRepoDirErr
			}
			return frontend.repoDirSuggestion, nil
		},
	).Maybe()
	frontend.mock.EXPECT().AttachTaskSession(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, task *core.Task, pane *core.TmuxPaneRef) error {
			frontend.attachTaskSessionCalls++
			frontend.attachedTask = task
			frontend.attachedPanes = append(frontend.attachedPanes, pane)
			if frontend.attachTaskSessionFn != nil {
				return frontend.attachTaskSessionFn(ctx, task, pane)
			}
			return frontend.attachTaskSessionErr
		},
	).Maybe()
	frontend.mock.EXPECT().ReconnectTaskSession(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, taskID string) error {
			frontend.reconnectTaskSessionCalls++
			if frontend.reconnectTaskSessionFn != nil {
				return frontend.reconnectTaskSessionFn(ctx, taskID)
			}
			return frontend.reconnectTaskSessionErr
		},
	).Maybe()
	frontend.mock.EXPECT().CreateTaskStream(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, input core.CreateTaskInput) (<-chan core.TaskCreateEvent, error) {
			frontend.createTaskStreamCalls++
			frontend.createInput = input
			if frontend.createTaskStreamErr != nil {
				return nil, frontend.createTaskStreamErr
			}
			events := make(chan core.TaskCreateEvent, len(frontend.createTaskEvents))
			for _, event := range frontend.createTaskEvents {
				events <- event
			}
			close(events)
			return events, nil
		},
	).Maybe()
	frontend.mock.EXPECT().RetryTaskCreationStream(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, taskID string, existingBranch core.ExistingBranchAction) (<-chan core.TaskCreateEvent, error) {
			frontend.retryTaskStreamCalls++
			frontend.retryTaskID = taskID
			frontend.retryExistingBranch = existingBranch
			if frontend.retryTaskStreamErr != nil {
				return nil, frontend.retryTaskStreamErr
			}
			events := make(chan core.TaskCreateEvent, len(frontend.retryTaskEvents))
			for _, event := range frontend.retryTaskEvents {
				events <- event
			}
			close(events)
			return events, nil
		},
	).
		Maybe()
	frontend.mock.EXPECT().DeleteTask(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, taskID string) error {
			frontend.deleteTaskIDs = append(frontend.deleteTaskIDs, taskID)
			return frontend.deleteTaskErr
		},
	).Maybe()
	frontend.mock.EXPECT().RemoveAgentSession(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, taskID string, agentSessionID string) error {
			frontend.removedAgents = append(frontend.removedAgents, taskID+"/"+agentSessionID)
			return frontend.removeAgentErr
		},
	).Maybe()
	frontend.mock.EXPECT().ListTasks(mock.Anything).RunAndReturn(
		func(ctx context.Context) ([]*core.Task, error) {
			frontend.listTasksCalls++
			frontend.listTasksContext = ctx
			return frontend.listTasks, frontend.listTasksErr
		},
	).Maybe()
	frontend.mock.EXPECT().ListRepoPullRequests(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, cwd string) ([]core.RepoPullRequest, error) {
			frontend.listRepoPullRequestsCwd = cwd
			if frontend.listRepoPullRequestsErr != nil {
				return nil, frontend.listRepoPullRequestsErr
			}
			return append([]core.RepoPullRequest(nil), frontend.listRepoPullRequests...), nil
		},
	).Maybe()
	frontend.mock.EXPECT().TaskPullRequests(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, taskID string) (core.TaskPullRequests, error) {
			frontend.taskPullRequestsCalls = append(frontend.taskPullRequestsCalls, taskID)
			if err := frontend.taskPullRequestsErr[taskID]; err != nil {
				return core.TaskPullRequests{}, err
			}
			pullRequests := frontend.taskPullRequests[taskID]
			pullRequests.PullRequests = slices.Clone(pullRequests.PullRequests)
			return pullRequests, nil
		},
	).Maybe()
	frontend.mock.EXPECT().StoredTaskPullRequests(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, taskID string) (core.TaskPullRequests, error) {
			frontend.storedTaskPullRequestsCalls = append(frontend.storedTaskPullRequestsCalls, taskID)
			return frontend.storedTaskPullRequests[taskID], nil
		},
	).Maybe()
	frontend.mock.EXPECT().LatestTaskStatus(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, taskID string) (*core.TaskStatusUpdate, error) {
			frontend.latestTaskStatusCalls = append(frontend.latestTaskStatusCalls, taskID)
			if frontend.latestTaskStatusErr != nil && frontend.latestTaskStatusErr[taskID] != nil {
				return nil, frontend.latestTaskStatusErr[taskID]
			}
			if frontend.latestTaskStatus == nil {
				return nil, nil
			}
			return frontend.latestTaskStatus[taskID], nil
		},
	).Maybe()
	frontend.mock.EXPECT().GetTaskActivity(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, taskID string, limit int) ([]core.TaskActivityEvent, error) {
			frontend.getTaskActivityCalls = append(frontend.getTaskActivityCalls, taskID+":"+strconv.Itoa(limit))
			if frontend.getTaskActivityErr != nil && frontend.getTaskActivityErr[taskID] != nil {
				return nil, frontend.getTaskActivityErr[taskID]
			}
			if frontend.getTaskActivity == nil {
				return nil, nil
			}
			return append([]core.TaskActivityEvent(nil), frontend.getTaskActivity[taskID]...), nil
		},
	).Maybe()
	frontend.mock.EXPECT().GetTaskUsage(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, taskID string) (*core.TaskUsage, error) {
			frontend.getTaskUsageCalls = append(frontend.getTaskUsageCalls, taskID)
			if frontend.getTaskUsageErr != nil && frontend.getTaskUsageErr[taskID] != nil {
				return nil, frontend.getTaskUsageErr[taskID]
			}
			if frontend.getTaskUsage == nil {
				return nil, nil
			}
			return frontend.getTaskUsage[taskID], nil
		},
	).Maybe()
	frontend.mock.EXPECT().SubscribeTaskStatus(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, taskID string) (<-chan core.TaskStatusUpdate, error) {
			frontend.subscribeTaskStatusCalls = append(frontend.subscribeTaskStatusCalls, taskID)
			frontend.subscribeTaskStatusContexts[taskID] = ctx
			if frontend.subscribeTaskStatusErr != nil && frontend.subscribeTaskStatusErr[taskID] != nil {
				return nil, frontend.subscribeTaskStatusErr[taskID]
			}
			if frontend.subscribeTaskStatus == nil {
				ch := make(chan core.TaskStatusUpdate)
				close(ch)
				return ch, nil
			}
			return frontend.subscribeTaskStatus[taskID], nil
		},
	).Maybe()
	return frontend
}

func TestModel_KeyMOpensTheSelectedTasksRepoSession(t *testing.T) {
	frontend := newFrontendHarness()
	frontend.listTasks = []*core.Task{
		{ID: "task-1", DisplayName: "first task", RepoRoot: "/src/rig", Provider: core.ProviderCodex},
		{ID: "task-2", DisplayName: "second task", RepoRoot: "/src/fws-facade", Provider: core.ProviderCodex},
	}
	frontend.mock.EXPECT().AttachRepoSession(mock.Anything, "/src/fws-facade").Return(nil).Once()

	m := newLoadedModel(frontend)
	m.selected = 1

	_, cmd := m.Update(tea.KeyPressMsg{Code: 'm', Text: "m"})
	msg, ok := runCmd(t, cmd).(taskOpenedMsg)
	require.True(t, ok)
	require.NoError(t, msg.err)
}

// A creation that finds its branch already there asks whether to delete it
// or take a new name, at once and again on R, and the retry carries the
// answer.
func TestModel_ExistingBranchAsksDeleteOrNewName(t *testing.T) {
	frontend := newFrontendHarness()
	failedTask := &core.Task{
		ID:             "task-1",
		DisplayName:    "diagnose livesync errors",
		RepoName:       "repo-a",
		BranchName:     "fix/diagnose-livesync-errors",
		Provider:       core.ProviderCodex,
		CreationStatus: core.TaskCreationStatusFailed,
		CreationStep:   core.TaskCreateProgressCreatingWorktree,
		CreationError:  "create worktree: branch already exists: fix/diagnose-livesync-errors",
	}
	frontend.createTaskEvents = []core.TaskCreateEvent{{Err: errors.New(failedTask.CreationError), Task: failedTask}}

	m := newLoadedModel(frontend)
	m.mode = modePromptInput
	m.draft.prompt = "diagnose livesync errors"
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	next, _ = asModel(t, next).Update(requireMsgType[taskCreateEventMsg](t, runBatchCmd(t, cmd)))

	asked := asModel(t, next)
	require.Equal(t, modeExistingBranch, asked.mode)
	require.NoError(t, asked.err)
	view := stripANSI(asked.View().Content)
	require.Contains(t, view, "Branch fix/diagnose-livesync-errors already exists.")
	require.Contains(t, view, "d delete it")
	require.Contains(t, view, "n new name")

	next, _ = asked.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	browsing := asModel(t, next)
	require.Equal(t, modeBrowse, browsing.mode)
	require.Zero(t, frontend.retryTaskStreamCalls)

	next, _ = browsing.Update(tea.KeyPressMsg{Text: "R"})
	require.Equal(t, modeExistingBranch, asModel(t, next).mode)

	next, retryCmd := asModel(t, next).Update(tea.KeyPressMsg{Text: "n"})
	retrying := asModel(t, next)
	require.Equal(t, modeBrowse, retrying.mode)
	require.NotNil(t, retrying.selectedRow().creating)
	dataMsgs(t, retryCmd)
	require.Equal(t, "task-1", frontend.retryTaskID)
	require.Equal(t, core.ExistingBranchRename, frontend.retryExistingBranch)
}
