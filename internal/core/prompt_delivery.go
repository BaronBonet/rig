package core

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// defaultAgentReadyWait is how long a creation waits for the agent it
	// launched to report that it takes input, which an agent that asks
	// nothing first does a second or two after its launch. An agent that
	// asks a question before it starts, such as whether to trust the folder,
	// takes as long as its user does to answer, and while the creation
	// waits, its task takes no other operation, so its user cannot open it
	// through Rig to answer. The creation therefore goes on without the
	// agent after this long.
	defaultAgentReadyWait = 15 * time.Second
	// defaultSubmitConfirmWait is how long Rig waits, once it pressed Enter on
	// a prompt, for the agent to report that it received the prompt.
	defaultSubmitConfirmWait = 15 * time.Second
	// defaultPendingPromptLimit is how long a prompt waits for an agent that
	// has not reported that it takes input.
	defaultPendingPromptLimit = 24 * time.Hour
)

// errLaunchPaneUnknown is why a prompt cannot be delivered when tmux did not
// report the pane it launched the agent in.
var errLaunchPaneUnknown = errors.New("tmux did not report the pane the agent runs in")

// promptOutcome is what became of a task's prompt on its way to the agent Rig
// launched for it.
type promptOutcome int

const (
	// promptPending: the agent has not reported that it takes input, so
	// nothing was typed yet.
	promptPending promptOutcome = iota
	// promptDelivered: the prompt was pasted and, when that was asked, the
	// agent confirmed receiving it once it was submitted.
	promptDelivered
	// promptUnconfirmed: the prompt was pasted and Enter was pressed, but the
	// agent did not report receiving a prompt in time.
	promptUnconfirmed
	// promptNotTyped: the agent takes input, but typing the prompt failed.
	promptNotTyped
	// promptAgentInUse: the agent's pane reported something else before it
	// reported that the agent takes input, so nothing was typed.
	promptAgentInUse
)

// promptDeliveryResult is how a prompt delivery ended, or that it has not.
type promptDeliveryResult struct {
	// err is why the prompt was not typed, for promptNotTyped.
	err     error
	outcome promptOutcome
}

// notice is what the caller of a creation should know about its prompt, or
// "" when the prompt reached the agent as asked. submitted says whether the
// creation asked for the prompt to be submitted.
func (r promptDeliveryResult) notice(submitted bool) string {
	switch r.outcome {
	case promptPending:
		// Rig cannot tell an agent that has not started from one whose start
		// it did not hear of, so the notice covers both.
		then := "Rig pastes the prompt once the agent reports that it started"
		if submitted {
			then = "Rig pastes the prompt and submits it once the agent reports that it started"
		}
		return "the agent has not reported that it started. It may be waiting in the task's window for an " +
			"answer, such as whether to trust the folder: " + then + ". If the agent is already waiting for " +
			"input there, Rig missed its start and the prompt has to be pasted by hand"
	case promptUnconfirmed:
		return "the prompt was pasted and Enter was pressed, but the agent has not confirmed receiving it: " +
			"check the task's window"
	case promptNotTyped:
		if submitted {
			return fmt.Sprintf("the agent started, but the prompt could not be pasted and submitted: %v", r.err)
		}
		return fmt.Sprintf("the agent started, but the prompt could not be pasted: %v", r.err)
	case promptAgentInUse:
		return "the prompt was not pasted, because the agent was already in use before Rig could paste it"
	default:
		return ""
	}
}

// promptDelivery is a task's prompt on its way to the agent Rig launched for
// it in pane: an agent that reports that it takes input with a hook event,
// rather than with a marker on its screen. The delivery runs in the
// background, so that an agent that takes long to start, as one waiting for
// its user to answer a question does, still gets its prompt after the
// creation or the Reconnect that launched it has ended.
type promptDelivery struct {
	// events holds the hook events placed in the task's agent sessions since
	// before the agent was launched.
	events *agentHookEventListener
	// agentHeard is closed once the agent's pane has reported a hook event,
	// and done once the delivery has ended, when result says how.
	agentHeard chan struct{}
	done       chan struct{}
	pane       TmuxPaneRef
	provider   Provider
	launch     TaskSessionLaunchSpec
	result     promptDeliveryResult
}

// run delivers the prompt and records how the delivery ended. It waits for
// the first hook event from the agent's pane, which must be the launch's
// ready event from the provider Rig launched: any other shows that the agent
// started without Rig hearing of it and has been used since, or that another
// agent runs in the pane now, and the prompt is not typed over that. It then
// has the prompt pasted and, when the launch says so, submitted, and waits up
// to confirmWait for the agent to report the prompt it received.
//
// A delivery whose context ends while it waits for the agent stays pending:
// nothing was typed.
func (d *promptDelivery) run(ctx context.Context, tmuxSession TmuxSessionClient, confirmWait time.Duration) {
	defer close(d.done)

	first, ok := d.nextPaneEvent(ctx)
	if !ok {
		return
	}
	close(d.agentHeard)
	if first.name != d.launch.ReadyHookEvent || first.provider != d.provider {
		d.result = promptDeliveryResult{outcome: promptAgentInUse}
		return
	}

	if err := tmuxSession.PrefillAgentPane(ctx, d.pane, d.launch.PrefillInput, d.launch.SubmitPrefill); err != nil {
		d.result = promptDeliveryResult{outcome: promptNotTyped, err: err}
		return
	}
	if !d.launch.SubmitPrefill {
		d.result = promptDeliveryResult{outcome: promptDelivered}
		return
	}

	confirmCtx, cancel := context.WithTimeout(ctx, confirmWait)
	defer cancel()
	for {
		event, ok := d.nextPaneEvent(confirmCtx)
		if !ok {
			d.result = promptDeliveryResult{outcome: promptUnconfirmed}
			return
		}
		if event.name == HookEventUserPromptSubmit {
			d.result = promptDeliveryResult{outcome: promptDelivered}
			return
		}
	}
}

// nextPaneEvent returns the next hook event placed in an agent session on the
// delivery's pane, passing over the task's other panes, or false once there
// is none and ctx is done. A pane is the delivery's only with its tmux
// server: pane IDs restart on every server.
func (d *promptDelivery) nextPaneEvent(ctx context.Context) (agentHookEvent, bool) {
	for {
		event, ok := d.events.next(ctx)
		if !ok {
			return agentHookEvent{}, false
		}
		if event.pane == d.pane {
			return event, true
		}
	}
}

// await waits for the delivery on behalf of the creation that started it, and
// returns the notice for the creation's caller. It waits up to readyWait for
// the agent's pane to report a hook event. If it does, await waits for the
// delivery to end, which the tmux calls and the wait for the agent's
// confirmation bound. If it does not, the delivery is pending: the creation
// goes on, and the prompt is typed when the agent reports that it takes
// input. A creation whose context ends stops waiting and has nothing to
// report.
func (d *promptDelivery) await(ctx context.Context, readyWait time.Duration) string {
	ready := time.NewTimer(readyWait)
	defer ready.Stop()

	select {
	case <-d.agentHeard:
	case <-d.done:
	case <-ready.C:
		return promptDeliveryResult{outcome: promptPending}.notice(d.launch.SubmitPrefill)
	case <-ctx.Done():
		return ""
	}

	select {
	case <-d.done:
		return d.result.notice(d.launch.SubmitPrefill)
	case <-ctx.Done():
		return ""
	}
}
