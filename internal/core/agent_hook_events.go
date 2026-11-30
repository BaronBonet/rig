package core

import (
	"context"
	"sync"
)

// agentHookEvent is a hook event that was placed in an agent session: its
// name, and the pane and provider of the agent session that took it.
type agentHookEvent struct {
	pane     TmuxPaneRef
	provider Provider
	name     string
}

// agentHookEventListener holds the hook events placed in the agent sessions
// of one task since it started listening, until they are read with next. It
// keeps every event however long nobody reads: the session launcher does not
// read while it launches the agent, and the event it waits for must not be
// lost to the events of the task's other panes meanwhile.
type agentHookEventListener struct {
	// wake has room for one signal that an event was added.
	wake    chan struct{}
	pending []agentHookEvent
	mu      sync.Mutex
}

// add appends an event for next to return. It never waits for a reader.
func (l *agentHookEventListener) add(event agentHookEvent) {
	l.mu.Lock()
	l.pending = append(l.pending, event)
	l.mu.Unlock()

	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// next returns the oldest event that was not read yet, waiting for one until
// ctx is done. Events that have arrived are returned even once ctx is done;
// false means that there is none and ctx is done.
func (l *agentHookEventListener) next(ctx context.Context) (agentHookEvent, bool) {
	for {
		l.mu.Lock()
		if len(l.pending) > 0 {
			event := l.pending[0]
			l.pending = l.pending[1:]
			if len(l.pending) == 0 {
				// Let go of the events already read.
				l.pending = nil
			}
			l.mu.Unlock()
			return event, true
		}
		l.mu.Unlock()

		select {
		case <-ctx.Done():
			return agentHookEvent{}, false
		case <-l.wake:
		}
	}
}

// agentHookEventListeners tells whoever listens for a task's hook events of
// each one placed in an agent session of that task, in the order they were
// placed. The session launcher listens, to learn when the agent it launched
// takes input.
//
// Telling runs on the hook path, so it never waits for a listener: it only
// queues the event for the listener to read.
type agentHookEventListeners struct {
	byTask map[string]map[uint64]*agentHookEventListener
	nextID uint64
	mu     sync.Mutex
}

// listen returns a listener that holds the hook events placed in the task's
// agent sessions from now on, and a function that stops it. Listening can
// start before the task has an agent, so the first event of an agent launched
// afterwards is not missed.
func (l *agentHookEventListeners) listen(taskID string) (*agentHookEventListener, func()) {
	listener := &agentHookEventListener{wake: make(chan struct{}, 1)}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.nextID++
	id := l.nextID
	if l.byTask == nil {
		l.byTask = make(map[string]map[uint64]*agentHookEventListener)
	}
	if l.byTask[taskID] == nil {
		l.byTask[taskID] = make(map[uint64]*agentHookEventListener)
	}
	l.byTask[taskID][id] = listener

	return listener, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.byTask[taskID], id)
		if len(l.byTask[taskID]) == 0 {
			delete(l.byTask, taskID)
		}
	}
}

// tell passes a hook event placed in one of the task's agent sessions to the
// task's listeners.
func (l *agentHookEventListeners) tell(taskID string, event agentHookEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, listener := range l.byTask[taskID] {
		listener.add(event)
	}
}
