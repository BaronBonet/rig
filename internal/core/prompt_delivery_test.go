package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	deliveredPrompt = "add billing retry flow"
	// shortWait stands in for a wait a test lets run out.
	shortWait = time.Millisecond

	noticeAgentNotStarted = "the agent has not reported that it started. It may be waiting in the task's window " +
		"for an answer, such as whether to trust the folder: Rig pastes the prompt once the agent reports that " +
		"it started. If the agent is already waiting for input there, Rig missed its start and the prompt has " +
		"to be pasted by hand"
	noticeAgentNotStartedSubmit = "the agent has not reported that it started. It may be waiting in the task's " +
		"window for an answer, such as whether to trust the folder: Rig pastes the prompt and submits it once " +
		"the agent reports that it started. If the agent is already waiting for input there, Rig missed its " +
		"start and the prompt has to be pasted by hand"
	noticeUnconfirmed = "the prompt was pasted and Enter was pressed, but the agent has not confirmed receiving " +
		"it: check the task's window"
	noticeAgentInUse = "the prompt was not pasted, because the agent was already in use before Rig could paste it"
)

// launchPane is the pane tmux reports launching the task's agent in, otherPane
// another pane of the same task, and sameIDOnAnotherServer the pane another
// tmux server gives the launch pane's ID.
var (
	launchPane            = TmuxPaneRef{Server: agentTestServer, ID: "%1"}
	otherPane             = TmuxPaneRef{Server: agentTestServer, ID: "%9"}
	sameIDOnAnotherServer = TmuxPaneRef{
		Server: TmuxServer{SocketPath: "/private/tmp/tmux-501/other", PID: 9001},
		ID:     launchPane.ID,
	}
)

// promptDeliveryHarness is a harness whose Claude reports that it takes input
// with its SessionStart hook event, as the Claude adapter's launch spec says,
// and whose tmux launches agents in launchPane.
type promptDeliveryHarness struct {
	*testTaskServiceHarness
	t *testing.T
	// deliveries are the prompt deliveries running in the background.
	deliveries sync.WaitGroup
	// afterLaunch runs once an agent is launched, before the launcher waits
	// for its prompt's delivery, as an agent that reports then would.
	afterLaunch func()
}

func newPromptDeliveryHarness(t *testing.T) *promptDeliveryHarness {
	t.Helper()
	h := &promptDeliveryHarness{testTaskServiceHarness: newAgentSessionHarness(t), t: t}
	h.claudeRepo.suggestedName = "billing retry flow"
	h.claudeRepo.readyHookEvent = HookEventSessionStart
	h.sessionClient.startPane = launchPane
	h.sessionClient.locatePaneByPID = map[int]string{101: launchPane.ID, 201: otherPane.ID}
	h.launcher.startBackground = func(work func()) {
		if h.afterLaunch != nil {
			h.afterLaunch()
		}
		h.deliveries.Go(work)
	}
	// A delivery left running would type into a later test's mocks.
	t.Cleanup(h.awaitDeliveries)
	return h
}

// awaitDeliveries waits until every prompt delivery has ended.
func (h *promptDeliveryHarness) awaitDeliveries() {
	h.t.Helper()
	ended := make(chan struct{})
	go func() {
		h.deliveries.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		h.t.Error("a prompt delivery is still running")
	}
}

// task is the harness's Claude task, task-1, with a prompt.
func (h *promptDeliveryHarness) task() *Task {
	task := cloneTask(h.taskRepo.listTasks[0])
	task.Prompt = deliveredPrompt
	return task
}

// reports feeds a hook event of taskID that provider's agent in pane sends,
// whose hook tmux traces to that pane on that pane's server. It may run on
// any goroutine.
func (h *promptDeliveryHarness) reports(taskID string, provider Provider, pane TmuxPaneRef, eventName string) {
	pid := 101
	if pane.ID == otherPane.ID {
		pid = 201
	}
	h.sessionClient.mu.Lock()
	h.sessionClient.locateServer = pane.Server
	h.sessionClient.mu.Unlock()
	assert.NoError(h.t, h.service.HandleHookEvent(context.Background(), HookEventInput{
		OccurredAt: agentTestStart,
		TaskID:     taskID,
		Provider:   provider,
		EventName:  eventName,
		SessionID:  fmt.Sprintf("%s-conversation-in-%s-of-server-%d", provider, pane.ID, pane.Server.PID),
		HookPID:    pid,
		TmuxPane:   pane.ID,
		TmuxServer: pane.Server,
	}))
}

// agentReports feeds a hook event the launched Claude sends from launchPane.
func (h *promptDeliveryHarness) agentReports(eventName string) {
	h.reports("task-1", ProviderClaude, launchPane, eventName)
}

// listeners counts the listeners for hook events that are left.
func (h *promptDeliveryHarness) listeners() int {
	listeners := &h.observation.hookEvents
	listeners.mu.Lock()
	defer listeners.mu.Unlock()
	count := 0
	for _, ofTask := range listeners.byTask {
		count += len(ofTask)
	}
	return count
}

// create creates a Claude task from deliveredPrompt through the service's
// stream and returns its terminal event.
func (h *promptDeliveryHarness) create(submit bool) TaskCreateEvent {
	h.t.Helper()
	events, err := h.service.CreateTaskStream(h.t.Context(), CreateTaskInput{
		Cwd:          "/tmp/repo",
		Prompt:       deliveredPrompt,
		SubmitPrompt: submit,
	})
	require.NoError(h.t, err)
	var terminal TaskCreateEvent
	for event := range events {
		terminal = event
	}
	return terminal
}

func pastedOnce(submit bool) []agentPanePrefill {
	return []agentPanePrefill{{pane: launchPane, input: []string{deliveredPrompt}, submit: submit}}
}

func TestPromptDelivery_QueuedClaudeTaskKeepsItsOriginalSubmission(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.claudeRepo.suggestErr = ErrClaudeCreditExhausted

	queued := h.create(true)
	require.NoError(t, queued.Err)
	require.NotNil(t, queued.Task)
	require.Equal(t, TaskCreationStatusWaiting, queued.Task.CreationStatus)
	require.Empty(t, queued.Task.WorktreePath)
	require.Nil(t, h.repoClient.createdTask)
	require.Empty(t, h.sessionClient.panePrefills())
	require.Empty(t, h.service.FailUnfinishedTaskCreations(t.Context()))

	h.creation.retryQueuedCreations(t.Context(), h.service.reportWarning)
	waiting, err := taskByID(t.Context(), h.service.tasks, queued.Task.ID)
	require.NoError(t, err)
	require.Equal(t, queued.Task, waiting)
	require.Nil(t, h.repoClient.createdTask)

	h.claudeRepo.suggestErr = nil
	h.sessionClient.startOpened = func(TmuxPaneRef) {
		h.reports(queued.Task.ID, ProviderClaude, launchPane, HookEventSessionStart)
	}
	h.sessionClient.prefilled = func(agentPanePrefill) {
		h.reports(queued.Task.ID, ProviderClaude, launchPane, HookEventUserPromptSubmit)
	}
	h.creation.retryQueuedCreations(t.Context(), h.service.reportWarning)
	h.awaitDeliveries()

	ready, err := taskByID(t.Context(), h.service.tasks, queued.Task.ID)
	require.NoError(t, err)
	require.Equal(t, TaskCreationStatusReady, ready.CreationStatus)
	require.Equal(t, deliveredPrompt, ready.Prompt)
	require.Equal(t, "billing-retry-flow", ready.Slug)
	require.Equal(t, queued.Task.ID, h.repoClient.createdTask.ID)
	require.Empty(t, h.warnings)

	h.creation.retryQueuedCreations(t.Context(), h.service.reportWarning)
	require.Equal(t, pastedOnce(true), h.sessionClient.panePrefills())
}

// The session starts without the prompt: the tmux client is told that the
// agent reports when it takes input, so it types nothing. The prompt is
// pasted, once and into the pane the agent was launched in, when the agent's
// SessionStart arrives.
func TestPromptDelivery_PastesThePromptOnceTheAgentReportsThatItTakesInput(t *testing.T) {
	for name, reportsDuring := range map[string]string{
		"reported while the session starts": "start",
		"reported after the session starts": "after",
	} {
		t.Run(name, func(t *testing.T) {
			h := newPromptDeliveryHarness(t)
			report := func() {
				require.Empty(t, h.sessionClient.panePrefills(), "nothing may be typed before SessionStart")
				h.agentReports(HookEventSessionStart)
			}
			if reportsDuring == "start" {
				h.sessionClient.startOpened = func(TmuxPaneRef) { report() }
			} else {
				h.afterLaunch = report
			}

			notice, err := h.launcher.startSession(t.Context(), h.task(), false)

			require.NoError(t, err)
			require.Empty(t, notice)
			require.Equal(t, TaskSessionLaunchSpec{
				Command:        []string{"claude"},
				ReadyHookEvent: HookEventSessionStart,
				PrefillInput:   []string{deliveredPrompt},
			}, h.sessionClient.startedLaunch)
			require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
			h.awaitDeliveries()
			require.Zero(t, h.listeners())
		})
	}
}

// With --submit the prompt is pasted and Enter pressed, and the agent's
// UserPromptSubmit confirms that it received the prompt.
func TestPromptDelivery_SubmitsThePromptAndWaitsForTheAgentToConfirmIt(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.sessionClient.startOpened = func(TmuxPaneRef) { h.agentReports(HookEventSessionStart) }
	h.sessionClient.prefilled = func(agentPanePrefill) { h.agentReports(HookEventUserPromptSubmit) }

	notice, err := h.launcher.startSession(t.Context(), h.task(), true)

	require.NoError(t, err)
	require.Empty(t, notice)
	require.Equal(t, pastedOnce(true), h.sessionClient.panePrefills())
}

// Enter that the agent was not ready for leaves the prompt typed but unsent.
// Rig says so, and never presses Enter a second time.
func TestPromptDelivery_SaysWhenTheAgentDoesNotConfirmASubmittedPrompt(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.launcher.submitConfirmWait = shortWait
	h.sessionClient.startOpened = func(TmuxPaneRef) { h.agentReports(HookEventSessionStart) }
	// Other events from the agent's pane are not the prompt being received.
	h.sessionClient.prefilled = func(agentPanePrefill) { h.agentReports(HookEventNotification) }

	notice, err := h.launcher.startSession(t.Context(), h.task(), true)

	require.NoError(t, err)
	require.Equal(t, noticeUnconfirmed, notice)
	require.Equal(t, pastedOnce(true), h.sessionClient.panePrefills())
}

// Claude runs no hook while it asks whether to trust the folder, so its
// SessionStart comes only once its user has answered. The creation does not
// wait for that: the task becomes ready with a notice and nothing typed, and
// the prompt is pasted, and submitted when that was asked, when SessionStart
// arrives.
func TestPromptDelivery_ATaskWhoseAgentHasNotStartedIsReadyAndGetsItsPromptLater(t *testing.T) {
	for name, test := range map[string]struct {
		submit     bool
		wantNotice string
	}{
		"pasted":               {wantNotice: noticeAgentNotStarted},
		"pasted and submitted": {submit: true, wantNotice: noticeAgentNotStartedSubmit},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPromptDeliveryHarness(t)
			h.launcher.agentReadyWait = shortWait

			created := h.create(test.submit)

			require.NoError(t, created.Err)
			require.Equal(t, TaskCreationStatusReady, created.Task.CreationStatus)
			require.Equal(t, test.wantNotice, created.Notice)
			require.Empty(t, h.sessionClient.panePrefills())
			// The creation is over, so the task takes other operations.
			require.NoError(t, h.service.ReconnectTaskSession(t.Context(), created.Task.ID))

			// The user answers the question, in the pane of another agent
			// meanwhile, and Claude starts.
			h.sessionClient.prefilled = func(agentPanePrefill) {
				h.reports(created.Task.ID, ProviderClaude, launchPane, HookEventUserPromptSubmit)
			}
			h.reports(created.Task.ID, ProviderClaude, otherPane, HookEventUserPromptSubmit)
			require.Empty(t, h.sessionClient.panePrefills())
			h.reports(created.Task.ID, ProviderClaude, launchPane, HookEventSessionStart)
			h.awaitDeliveries()

			require.Equal(t, pastedOnce(test.submit), h.sessionClient.panePrefills())
			require.Zero(t, h.listeners())
		})
	}
}

// The first hook event of the agent's pane that is not the agent starting
// shows that the agent started unheard and has been used since, or that
// another agent runs in the pane now. Rig does not type over that.
func TestPromptDelivery_TypesNothingWhenThePanesFirstEventIsNotTheAgentStarting(t *testing.T) {
	for name, test := range map[string]struct {
		provider  Provider
		eventName string
	}{
		"a prompt the agent received":         {ProviderClaude, HookEventUserPromptSubmit},
		"a tool the agent ran":                {ProviderClaude, HookEventPreToolUse},
		"the agent's conversation ended":      {ProviderClaude, HookEventSessionEnd},
		"another provider's agent started up": {ProviderCodex, HookEventSessionStart},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPromptDeliveryHarness(t)
			h.afterLaunch = func() {
				h.reports("task-1", test.provider, launchPane, test.eventName)
			}

			notice, err := h.launcher.startSession(t.Context(), h.task(), true)

			require.NoError(t, err)
			require.Equal(t, noticeAgentInUse, notice)
			h.awaitDeliveries()
			// The delivery is over: a conversation the agent starts later,
			// as after /clear, does not get the prompt either.
			h.agentReports(HookEventSessionStart)
			require.Empty(t, h.sessionClient.panePrefills())
			require.Zero(t, h.listeners())
		})
	}
}

// Only the pane the agent was launched in counts: another agent of the task,
// in another pane, neither starts the delivery, nor stops it, nor confirms
// the prompt.
func TestPromptDelivery_AHookEventFromAnotherPaneOfTheTaskChangesNothing(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.launcher.submitConfirmWait = shortWait
	h.sessionClient.startOpened = func(TmuxPaneRef) {
		h.reports("task-1", ProviderClaude, otherPane, HookEventSessionStart)
		h.reports("task-1", ProviderClaude, otherPane, HookEventUserPromptSubmit)
		require.Empty(t, h.sessionClient.panePrefills())
		h.agentReports(HookEventSessionStart)
	}
	h.sessionClient.prefilled = func(agentPanePrefill) {
		h.reports("task-1", ProviderClaude, otherPane, HookEventUserPromptSubmit)
	}

	notice, err := h.launcher.startSession(t.Context(), h.task(), true)

	require.NoError(t, err)
	require.Equal(t, noticeUnconfirmed, notice)
	require.Equal(t, pastedOnce(true), h.sessionClient.panePrefills())
}

// Pane IDs restart on every tmux server, so an agent of the task that runs on
// another server can sit in a pane with the launch pane's ID. Its events are
// not the launched agent's: they neither start the delivery nor end it.
func TestPromptDelivery_AHookEventFromTheSamePaneIDOnAnotherTmuxServerChangesNothing(t *testing.T) {
	t.Run("its start is not the launched agent's", func(t *testing.T) {
		h := newPromptDeliveryHarness(t)
		h.afterLaunch = func() {
			h.reports("task-1", ProviderClaude, sameIDOnAnotherServer, HookEventSessionStart)
			// The launched agent's first event then shows that it is in use.
			h.agentReports(HookEventUserPromptSubmit)
		}

		notice, err := h.launcher.startSession(t.Context(), h.task(), true)

		require.NoError(t, err)
		require.Equal(t, noticeAgentInUse, notice)
		require.Empty(t, h.sessionClient.panePrefills())
	})

	t.Run("its prompt does not show the launched agent in use", func(t *testing.T) {
		h := newPromptDeliveryHarness(t)
		h.afterLaunch = func() {
			h.reports("task-1", ProviderClaude, sameIDOnAnotherServer, HookEventUserPromptSubmit)
			h.agentReports(HookEventSessionStart)
		}

		notice, err := h.launcher.startSession(t.Context(), h.task(), false)

		require.NoError(t, err)
		require.Empty(t, notice)
		require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
	})
}

// The agent runs once it reports, so a prompt that cannot be typed does not
// fail the creation or take the Session down: the task is ready, with a
// notice that says why.
func TestPromptDelivery_APromptThatCannotBePastedIsANoticeOnAReadyTask(t *testing.T) {
	pasteErr := errors.New(`the agent is not running in the task window ("zsh" is), so the prompt was not pasted`)
	for name, test := range map[string]struct {
		submit     bool
		wantNotice string
	}{
		"pasting": {
			wantNotice: "the agent started, but the prompt could not be pasted: " + pasteErr.Error(),
		},
		"pasting and submitting": {
			submit:     true,
			wantNotice: "the agent started, but the prompt could not be pasted and submitted: " + pasteErr.Error(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPromptDeliveryHarness(t)
			h.sessionClient.prefillErr = pasteErr
			h.sessionClient.startOpened = func(TmuxPaneRef) {
				h.reports(h.sessionClient.startedTask.ID, ProviderClaude, launchPane, HookEventSessionStart)
			}

			created := h.create(test.submit)

			require.NoError(t, created.Err)
			require.Equal(t, TaskCreationStatusReady, created.Task.CreationStatus)
			require.Equal(t, test.wantNotice, created.Notice)
			require.Equal(t, pastedOnce(test.submit), h.sessionClient.panePrefills())
			require.Nil(t, h.sessionClient.deletedTask, "the Session with the agent in it must stay")
			require.Empty(t, h.sessionClient.closedPanes)
		})
	}
}

// A creation whose prompt reached its agent has nothing to report.
func TestPromptDelivery_ACreationWhosePromptWasDeliveredHasNoNotice(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.sessionClient.startOpened = func(TmuxPaneRef) {
		h.reports(h.sessionClient.startedTask.ID, ProviderClaude, launchPane, HookEventSessionStart)
	}
	h.sessionClient.prefilled = func(agentPanePrefill) {
		h.reports(h.sessionClient.startedTask.ID, ProviderClaude, launchPane, HookEventUserPromptSubmit)
	}

	created := h.create(true)

	require.NoError(t, created.Err)
	require.Equal(t, TaskCreationStatusReady, created.Task.CreationStatus)
	require.Empty(t, created.Notice)
	require.Equal(t, pastedOnce(true), h.sessionClient.panePrefills())
}

// Retrying a failed creation delivers the prompt the same way, but never
// submits it: the choice to submit belongs to the creation that asked.
func TestPromptDelivery_ARetryPastesThePromptWithoutSubmittingIt(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	failed := failedTaskFixture(TaskCreateProgressStartingSession)
	failed.Provider = ProviderClaude
	h.taskRepo.listTasks = []*Task{failed}
	h.sessionClient.startOpened = func(TmuxPaneRef) {
		h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
	}

	events, err := h.service.RetryTaskCreationStream(t.Context(), failed.ID, "")
	require.NoError(t, err)
	var terminal TaskCreateEvent
	for event := range events {
		terminal = event
	}

	require.NoError(t, terminal.Err)
	require.Equal(t, TaskCreationStatusReady, terminal.Task.CreationStatus)
	require.Empty(t, terminal.Notice)
	require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
}

// A retry tells its caller what became of the prompt, as a creation does.
func TestPromptDelivery_ARetrysNoticeReachesItsCaller(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.launcher.agentReadyWait = shortWait
	failed := failedTaskFixture(TaskCreateProgressStartingSession)
	failed.Provider = ProviderClaude
	h.taskRepo.listTasks = []*Task{failed}

	events, err := h.service.RetryTaskCreationStream(t.Context(), failed.ID, "")
	require.NoError(t, err)
	var terminal TaskCreateEvent
	for event := range events {
		terminal = event
	}

	require.NoError(t, terminal.Err)
	require.Equal(t, TaskCreationStatusReady, terminal.Task.CreationStatus)
	// A retry never submits, so its notice does not promise to.
	require.Equal(t, noticeAgentNotStarted, terminal.Notice)
	require.Empty(t, h.sessionClient.panePrefills())

	h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
	h.awaitDeliveries()
	require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
}

// A retry that finds the task's Session running keeps it, and has no prompt
// to deliver into it.
func TestPromptDelivery_ARetryThatKeepsARunningSessionDeliversNothing(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	failed := failedTaskFixture(TaskCreateProgressStartingSession)
	failed.Provider = ProviderClaude
	h.taskRepo.listTasks = []*Task{failed}
	h.sessionClient.startErr = fmt.Errorf("%w: %s", ErrTaskSessionExists, failed.TmuxSession)

	events, err := h.service.RetryTaskCreationStream(t.Context(), failed.ID, "")
	require.NoError(t, err)
	var terminal TaskCreateEvent
	for event := range events {
		terminal = event
	}

	require.NoError(t, terminal.Err)
	require.Equal(t, TaskCreationStatusReady, terminal.Task.CreationStatus)
	require.Empty(t, terminal.Notice)
	require.Zero(t, h.listeners())
	h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
	require.Empty(t, h.sessionClient.panePrefills())
}

// failedClaudeTask makes the harness's only task a Claude task whose creation
// failed before any agent was launched for it, with deliveredPrompt as its
// prompt and its Session gone. A Reconnect launches its agent in launchPane.
func (h *promptDeliveryHarness) failedClaudeTask() *Task {
	failed := h.failedBeforeItsAgentRan(ProviderClaude)
	h.sessionClient.startPane = launchPane
	return failed
}

// reconnect reconnects the task on ctx and returns the Reconnect's error. It
// fails the test when the Reconnect has not returned shortly, as one that
// waited for the agent to start would not.
func (h *promptDeliveryHarness) reconnect(ctx context.Context, taskID string) error {
	h.t.Helper()
	reconnected := make(chan error, 1)
	go func() { reconnected <- h.service.ReconnectTaskSession(ctx, taskID) }()
	select {
	case err := <-reconnected:
		return err
	case <-time.After(5 * time.Second):
		h.t.Fatal("the Reconnect waited for the agent to report that it started")
		return nil
	}
}

// claudeWithoutThePrompt is the launch the tmux client gets for a Claude
// launched without a prompt: with no input, it returns once it has typed the
// command.
var claudeWithoutThePrompt = TaskSessionLaunchSpec{
	Command:        []string{"claude"},
	ReadyHookEvent: HookEventSessionStart,
}

// Enter on the row of a task whose creation failed before any agent was
// launched for it reconnects it. The agent this launches is the task's first,
// so it gets the task's prompt: pasted once Claude reports that it started,
// and never submitted. The Reconnect launches as it does without a prompt and
// does not wait for Claude, so its caller can attach and answer what Claude
// asks first.
func TestPromptDelivery_AReconnectGivesItsPromptToATaskWhoseAgentNeverRan(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	// A Reconnect that waited for the agent, as a creation does, would not
	// return.
	h.launcher.agentReadyWait = time.Hour
	failed := h.failedClaudeTask()

	require.NoError(t, h.reconnect(t.Context(), failed.ID))

	// The tmux client got the launch without the prompt, so it neither waited
	// for Claude's command to run nor could remove the Session over it, and
	// nothing is typed while Claude has not reported.
	require.Equal(t, claudeWithoutThePrompt, h.sessionClient.startedLaunch)
	require.Empty(t, h.sessionClient.panePrefills())
	// The failed creation may not have got as far as Claude's files and
	// session environment. Its setup script is not run again.
	require.Equal(t, 1, h.claudeRepo.sessionEnvCalls)
	require.True(t, h.workspace.bootstrapCalled)
	require.False(t, h.workspace.setupCalled)
	h.requireCreationStillFailed(t, failed)

	// The user answers Claude's question, and Claude starts.
	h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
	h.awaitDeliveries()

	require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
	require.Zero(t, h.listeners())

	// The task stays failed, and R still finishes its creation, without
	// giving the agent its prompt a second time.
	h.requireCreationStillFailed(t, failed)
	h.retryFinishes(t, failed)
	require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
	require.Zero(t, h.listeners())
}

// The repository's setup script fails a creation that asked to submit its
// prompt. The task it leaves has no agent session, and the agent that Enter
// launches for it gets the prompt without it being submitted: whether to
// submit was the creation's choice.
func TestPromptDelivery_AReconnectAfterACreationFailedInItsSetupScriptPastesThePromptUnsubmitted(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.workspace.setupErr = errors.New("setup script failed")
	created := h.create(true)
	require.EqualError(t, created.Err, "setup workspace: setup script failed")
	require.Nil(t, h.sessionClient.startedTask)
	require.Empty(t, h.agentSessionsWithoutIDs())
	h.sessionClient.inspectState = TaskSessionRuntimeState{}

	require.NoError(t, h.reconnect(t.Context(), created.Task.ID))
	h.reports(created.Task.ID, ProviderClaude, launchPane, HookEventSessionStart)
	h.awaitDeliveries()

	require.Equal(t, claudeWithoutThePrompt, h.sessionClient.startedLaunch)
	require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
}

// The provider's launch spec does not decide whether a Reconnect submits.
func TestPromptDelivery_AReconnectNeverSubmitsThePromptWhateverTheProvidersLaunchSpecSays(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	// A prompt that was submitted would wait this long to be confirmed.
	h.launcher.submitConfirmWait = shortWait
	failed := h.failedClaudeTask()
	h.claudeRepo.launchRequest = TaskSessionLaunchSpec{
		Command:        []string{"claude"},
		ReadyHookEvent: HookEventSessionStart,
		PrefillInput:   []string{deliveredPrompt},
		SubmitPrefill:  true,
	}

	require.NoError(t, h.reconnect(t.Context(), failed.ID))
	h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
	h.awaitDeliveries()

	require.False(t, h.sessionClient.startedLaunch.SubmitPrefill)
	require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
}

// The daemon ends a request's context as soon as it has answered the request.
// The prompt of a reconnected task is delivered after that, however long its
// agent takes to start.
func TestPromptDelivery_AReconnectsDeliveryOutlivesTheReconnectsContext(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	failed := h.failedClaudeTask()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	require.NoError(t, h.reconnect(ctx, failed.ID))
	cancel()
	h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
	h.awaitDeliveries()

	require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
}

// A retry that starts while the prompt of a reconnected task still waits for
// its agent keeps the Session and delivers nothing of its own: the agent gets
// the prompt once, from the Reconnect's delivery.
func TestPromptDelivery_ARetryAfterAReconnectLeavesThePromptToTheReconnectsDelivery(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	failed := h.failedClaudeTask()
	require.NoError(t, h.reconnect(t.Context(), failed.ID))

	h.retryFinishes(t, failed)
	require.Empty(t, h.sessionClient.panePrefills())

	h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
	h.awaitDeliveries()
	require.Equal(t, pastedOnce(false), h.sessionClient.panePrefills())
	require.Zero(t, h.listeners())
}

// Only a task whose creation failed before any agent was launched for it is
// owed its prompt. For any other task a Reconnect launches Claude without the
// prompt, as it always has, and delivers nothing, whatever Claude reports.
func TestPromptDelivery_AReconnectDeliversNothingToATaskThatIsNotOwedItsPrompt(t *testing.T) {
	codexNotConfigured := `reconnect: codex conversation codex-1 not restored: ` +
		`provider "codex" is not configured: run rig setup to enable it`
	for name, test := range map[string]struct {
		// setup changes the task, which failedClaudeTask made, and what is on
		// record about it.
		setup   func(h *promptDeliveryHarness, task *Task)
		wantErr string
	}{
		// The task is taken to have given that agent its prompt.
		"its agent was exited before its Session was lost": {
			setup: func(h *promptDeliveryHarness, _ *Task) {
				h.taskRepo.agentSessions = []AgentSession{{
					ID:                "agent-exited",
					TaskID:            "task-1",
					Provider:          ProviderClaude,
					ProviderSessionID: "claude-1",
					StartedAt:         agentTestStart,
					EndedAt:           agentTestStart.Add(10 * time.Minute),
				}}
			},
		},
		// Its agent session stays open, as its agent is left out of the
		// Reconnect, and Claude, the launch provider, is launched fresh.
		"its only agent is of a provider that is no longer configured": {
			setup: func(h *promptDeliveryHarness, _ *Task) {
				h.taskRepo.agentSessions = []AgentSession{{
					ID:                "agent-codex",
					TaskID:            "task-1",
					Provider:          ProviderCodex,
					TmuxServer:        agentTestServer,
					TmuxPane:          otherPane.ID,
					PaneTrusted:       true,
					ProviderSessionID: "codex-1",
					StartedAt:         agentTestStart,
				}}
				h.userConfig.setup = &ProviderSetup{Configured: []Provider{ProviderClaude}, Default: ProviderClaude}
			},
			wantErr: codexNotConfigured,
		},
		// Its creation launched its agent with the prompt, though no agent
		// session of it is on record, as when tmux did not report the pane.
		"its creation did not fail": {
			setup: func(_ *promptDeliveryHarness, task *Task) {
				task.CreationStatus = TaskCreationStatusReady
				task.CreationStep = ""
				task.CreationError = ""
			},
		},
		// A task made from a pull request has no prompt.
		"it has no prompt": {
			setup: func(_ *promptDeliveryHarness, task *Task) { task.Prompt = "" },
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPromptDeliveryHarness(t)
			failed := h.failedClaudeTask()
			test.setup(h, h.taskRepo.listTasks[0])

			err := h.reconnect(t.Context(), failed.ID)

			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, test.wantErr)
			}
			require.Equal(t, claudeWithoutThePrompt, h.sessionClient.startedLaunch)
			require.Empty(t, h.claudeRepo.launchTask.Prompt)
			require.Zero(t, h.listeners())
			h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
			require.Empty(t, h.sessionClient.panePrefills())
		})
	}
}

// A Reconnect launched an agent for the task, so the task has an agent
// session on record and is taken to have given that agent its prompt, though
// here the agent never reported and the prompt was dropped unpasted. When the
// Session is lost again, the next Reconnect delivers nothing.
func TestPromptDelivery_OnlyTheFirstReconnectOfATaskWhoseAgentNeverRanDeliversItsPrompt(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.launcher.pendingPromptLimit = shortWait
	failed := h.failedClaudeTask()
	require.NoError(t, h.reconnect(t.Context(), failed.ID))
	h.awaitDeliveries()
	require.Empty(t, h.sessionClient.panePrefills())
	h.launcher.pendingPromptLimit = time.Hour

	h.loseSession()
	h.sessionClient.startPane = launchPane
	require.NoError(t, h.reconnect(t.Context(), failed.ID))

	require.Empty(t, h.claudeRepo.launchTask.Prompt)
	require.Zero(t, h.listeners())
	h.reports(failed.ID, ProviderClaude, launchPane, HookEventSessionStart)
	require.Empty(t, h.sessionClient.panePrefills())
}

// A launch that fails has no agent to deliver to.
func TestPromptDelivery_ALaunchThatFailsDeliversNothing(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.sessionClient.startErr = errors.New("timed out waiting for claude to start")

	notice, err := h.launcher.startSession(t.Context(), h.task(), true)

	require.EqualError(t, err, "start task session: timed out waiting for claude to start")
	require.Empty(t, notice)
	require.Zero(t, h.listeners())
	h.agentReports(HookEventSessionStart)
	require.Empty(t, h.sessionClient.panePrefills())
}

// Without the pane the agent was launched in, its hook events cannot be told
// from another pane's, and there is nowhere to type.
func TestPromptDelivery_SaysWhenTmuxDidNotReportTheAgentsPane(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.sessionClient.startPane = TmuxPaneRef{}
	h.sessionClient.startOpened = func(TmuxPaneRef) { h.agentReports(HookEventSessionStart) }

	notice, err := h.launcher.startSession(t.Context(), h.task(), false)

	require.NoError(t, err)
	require.Equal(t,
		"the agent started, but the prompt could not be pasted: tmux did not report the pane the agent runs in",
		notice,
	)
	require.Empty(t, h.sessionClient.panePrefills())
	require.Zero(t, h.listeners())
}

// A prompt does not wait for its agent for ever.
func TestPromptDelivery_APendingPromptIsDroppedAfterItsLimit(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.launcher.agentReadyWait = shortWait
	h.launcher.pendingPromptLimit = shortWait

	notice, err := h.launcher.startSession(t.Context(), h.task(), true)

	require.NoError(t, err)
	require.Equal(t, noticeAgentNotStartedSubmit, notice)
	h.awaitDeliveries()
	require.Zero(t, h.listeners())
	h.agentReports(HookEventSessionStart)
	require.Empty(t, h.sessionClient.panePrefills())
}

// A task without a prompt, as one created from a pull request, has nothing
// to deliver, whatever its agent reports.
func TestPromptDelivery_ALaunchWithoutAPromptDeliversNothing(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	task := h.task()
	task.Prompt = ""
	h.sessionClient.startOpened = func(TmuxPaneRef) { h.agentReports(HookEventSessionStart) }

	notice, err := h.launcher.startSession(t.Context(), task, true)

	require.NoError(t, err)
	require.Empty(t, notice)
	require.Zero(t, h.listeners())
	require.Empty(t, h.sessionClient.panePrefills())
}

// Codex shows that it takes input with a marker on its screen, which the tmux
// client waits for before it types the prompt itself.
func TestPromptDelivery_AProviderWithAReadyMarkerHasItsPromptTypedByTheLaunch(t *testing.T) {
	h := newPromptDeliveryHarness(t)
	h.userConfig.setup.Default = ProviderCodex
	h.providerRepo.suggestedName = "billing retry flow"
	h.sessionClient.startOpened = func(TmuxPaneRef) {
		h.reports(h.sessionClient.startedTask.ID, ProviderCodex, launchPane, HookEventSessionStart)
	}

	created := h.create(true)

	require.NoError(t, created.Err)
	require.Equal(t, TaskCreationStatusReady, created.Task.CreationStatus)
	require.Empty(t, created.Notice)
	require.Equal(t, TaskSessionLaunchSpec{
		Command:       []string{"codex"},
		ReadyMarker:   "›",
		PrefillInput:  []string{deliveredPrompt},
		SubmitPrefill: true,
	}, h.sessionClient.startedLaunch)
	require.Empty(t, h.sessionClient.panePrefills())
	require.Zero(t, h.listeners())
}
