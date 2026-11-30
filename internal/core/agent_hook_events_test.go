package core

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// heardHookEvents returns the hook events a listener has been told of and not
// read yet, without waiting for more.
func heardHookEvents(events *agentHookEventListener) []agentHookEvent {
	noWait, cancel := context.WithCancel(context.Background())
	cancel()

	var heard []agentHookEvent
	for {
		event, ok := events.next(noWait)
		if !ok {
			return heard
		}
		heard = append(heard, event)
	}
}

// A listener may start before its task has an agent, and then hears every
// hook event placed in one of the task's agent sessions, in order, with the
// pane and provider of that agent session.
func TestAgentHookEvents_AListenerHearsEachEventPlacedInItsTasksAgentSessions(t *testing.T) {
	svc := newAgentSessionHarness(t)
	svc.sessionClient.locatePaneByPID = map[int]string{101: "%1", 202: "%9"}
	events, stop := svc.observation.hookEvents.listen("task-1")
	defer stop()

	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventSessionStart, "sess-a", 101, "%1", 0),
		TaskStatusPhaseStarting)
	svc.handleAgentHook(t, agentHook(ProviderCodex, HookEventSessionStart, "sess-b", 202, "%9", 1),
		TaskStatusPhaseStarting)
	// An event that changes nothing about its agent session is told too.
	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventPostModelSwitch, "sess-a", 101, "%1", 2), "")
	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventUserPromptSubmit, "sess-a", 101, "%1", 3),
		TaskStatusPhaseWorking)

	claudePane := TmuxPaneRef{Server: agentTestServer, ID: "%1"}
	codexPane := TmuxPaneRef{Server: agentTestServer, ID: "%9"}
	require.Equal(t, []agentHookEvent{
		{pane: claudePane, provider: ProviderClaude, name: HookEventSessionStart},
		{pane: codexPane, provider: ProviderCodex, name: HookEventSessionStart},
		{pane: claudePane, provider: ProviderClaude, name: HookEventPostModelSwitch},
		{pane: claudePane, provider: ProviderClaude, name: HookEventUserPromptSubmit},
	}, heardHookEvents(events))
}

// A SessionEnd is placed in the agent session of its pane, which it ends when
// the agent exited. An event no agent session took says nothing about an
// agent in a pane: one from a Claude outside tmux, or a SessionEnd from a pane
// without an agent session.
func TestAgentHookEvents_AListenerDoesNotHearEventsThatWereNotPlaced(t *testing.T) {
	svc := newAgentSessionHarness(t)
	svc.sessionClient.locatePaneByPID = map[int]string{101: "%1", 202: "%9"}
	events, stop := svc.observation.hookEvents.listen("task-1")
	defer stop()

	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventSessionStart, "sess-x", 900, "", 0),
		TaskStatusPhaseStarting)
	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventSessionEnd, "sess-b", 202, "%9", 0), "")
	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventSessionStart, "sess-a", 101, "%1", 1),
		TaskStatusPhaseStarting)
	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventSessionEnd, "sess-a", 101, "%1", 2), "")

	pane := TmuxPaneRef{Server: agentTestServer, ID: "%1"}
	require.Equal(t, []agentHookEvent{
		{pane: pane, provider: ProviderClaude, name: HookEventSessionStart},
		{pane: pane, provider: ProviderClaude, name: HookEventSessionEnd},
	}, heardHookEvents(events))
	require.False(t, svc.agentSessionsWithoutIDs()[0].IsOpen())
}

func TestAgentHookEvents_AListenerHearsOnlyItsTaskAndOnlyUntilItStops(t *testing.T) {
	svc := newAgentSessionHarness(t)
	svc.sessionClient.locatePaneByPID = map[int]string{101: "%1"}
	ofAnotherTask, stopOther := svc.observation.hookEvents.listen("task-2")
	defer stopOther()
	events, stop := svc.observation.hookEvents.listen("task-1")

	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventSessionStart, "sess-a", 101, "%1", 0),
		TaskStatusPhaseStarting)
	stop()
	svc.handleAgentHook(t, agentHook(ProviderClaude, HookEventUserPromptSubmit, "sess-a", 101, "%1", 1),
		TaskStatusPhaseWorking)
	// Stopping twice is harmless.
	stop()

	require.Len(t, heardHookEvents(events), 1)
	require.Empty(t, heardHookEvents(ofAnotherTask))
}

// A hook reports the pane its agent's environment names, which is stale for an
// agent that outlived its pane's tmux server or was moved. The listener is
// told the pane the hook's process was traced to, where the event was placed.
func TestAgentHookEvents_AListenerIsToldThePaneTheEventWasPlacedOnNotTheOneItsHookNamed(t *testing.T) {
	svc := newAgentSessionHarness(t)
	svc.sessionClient.locatePaneByPID = map[int]string{101: "%1"}
	events, stop := svc.observation.hookEvents.listen("task-1")
	defer stop()
	hook := agentHook(ProviderClaude, HookEventSessionStart, "sess-a", 101, "%44", 0)
	hook.TmuxServer = TmuxServer{SocketPath: "/private/tmp/tmux-501/earlier", PID: 99}

	svc.handleAgentHook(t, hook, TaskStatusPhaseStarting)

	require.Equal(t, []agentHookEvent{
		{pane: TmuxPaneRef{Server: agentTestServer, ID: "%1"}, provider: ProviderClaude, name: HookEventSessionStart},
	}, heardHookEvents(events))
}

// Hooks are synchronous for the agent that runs them, so a listener that does
// not read must not hold them up. Nor may it lose an event meanwhile: the
// launcher does not read while it launches an agent, and the event it waits
// for can come behind any number of events from the task's other panes.
func TestAgentHookEvents_AListenerThatDoesNotReadKeepsEveryEventAndNeverHoldsUpAHook(t *testing.T) {
	const told = 1000
	var listeners agentHookEventListeners
	events, stop := listeners.listen("task-1")
	defer stop()
	want := make([]agentHookEvent, 0, told)
	for i := range told {
		want = append(want, agentHookEvent{name: fmt.Sprintf("event-%d", i)})
	}

	for _, event := range want {
		listeners.tell("task-1", event)
	}

	require.Equal(t, want, heardHookEvents(events))
}

// A reader that waits is woken by the next event, and gives up when its
// context ends.
func TestAgentHookEvents_AReaderWaitsForTheNextEventUntilItsContextEnds(t *testing.T) {
	var listeners agentHookEventListeners
	events, stop := listeners.listen("task-1")
	defer stop()
	read := make(chan agentHookEvent, 1)
	go func() {
		event, _ := events.next(context.Background())
		read <- event
	}()

	listeners.tell("task-1", agentHookEvent{name: HookEventSessionStart})

	select {
	case event := <-read:
		require.Equal(t, agentHookEvent{name: HookEventSessionStart}, event)
	case <-time.After(10 * time.Second):
		t.Fatal("the reader was not woken by the event")
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	_, ok := events.next(ended)
	require.False(t, ok)
}
