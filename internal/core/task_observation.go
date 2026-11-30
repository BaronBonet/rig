package core

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultTaskStatusRecoveryPollInterval = 2 * time.Second
const defaultTaskStatusRecoveryWorkerLimit = 2

// taskObservation is the Task observation module: everything Rig derives
// from provider hook events and provider session history lives here — the
// agent sessions hook events are attributed to, each agent session's runtime
// status (including read-time liveness against the live tmux session and
// provider-side recovery of stale status), the task's runtime status rolled
// up from them, persisted activity, and usage: token usage, compactions and
// context usage.
type taskObservation struct {
	tasks       TaskRepository
	tmuxSession TmuxSessionClient
	providers   map[Provider]ProviderClient
	userConfig  UserConfigStore
	// recoveryPollInterval paces the subscription recovery loop that
	// re-derives status while at least one task has live interest.
	recoveryPollInterval time.Duration
	recoveryWorkerLimit  int
	statusCacheMaxAge    time.Duration
	statusObserver       *taskStatusObserver
	// paneTraces caches where hook processes were traced to, and
	// codexFallbackRetries when the Codex fallback may next inspect tmux for
	// a conversation it could not place or failed to inspect, keyed by
	// Provider session ID.
	paneTraces           *boundedCache[paneTraceKey, paneTrace]
	codexFallbackRetries *boundedCache[string, time.Time]
	// agentNamings records the conversations whose naming has started.
	agentNamings      *boundedCache[agentNamingKey, struct{}]
	newAgentSessionID func() string
	now               func() time.Time
	// startBackground runs work that must not hold up its caller, such as
	// naming an agent.
	startBackground func(func())
	// agentSessionMu serializes reading and writing agent sessions, because
	// concurrent hook events can come from the same pane.
	agentSessionMu sync.Mutex
	// hookEvents tells its listeners of each hook event placed in an agent
	// session.
	hookEvents agentHookEventListeners
}

type taskObservationOptions struct {
	recoveryPollInterval time.Duration
	recoveryWorkerLimit  int
	statusCacheMaxAge    time.Duration
}

func newTaskObservation(
	tasks TaskRepository,
	tmuxSession TmuxSessionClient,
	providers map[Provider]ProviderClient,
	userConfig UserConfigStore,
) *taskObservation {
	return newTaskObservationWithOptions(
		tasks,
		tmuxSession,
		providers,
		userConfig,
		taskObservationOptions{},
	)
}

func newTaskObservationWithOptions(
	tasks TaskRepository,
	tmuxSession TmuxSessionClient,
	providers map[Provider]ProviderClient,
	userConfig UserConfigStore,
	options taskObservationOptions,
) *taskObservation {
	if options.recoveryPollInterval <= 0 {
		options.recoveryPollInterval = defaultTaskStatusRecoveryPollInterval
	}
	if options.recoveryWorkerLimit <= 0 {
		options.recoveryWorkerLimit = defaultTaskStatusRecoveryWorkerLimit
	}
	if options.statusCacheMaxAge <= 0 {
		options.statusCacheMaxAge = options.recoveryPollInterval
	}
	observation := &taskObservation{
		tasks:                tasks,
		tmuxSession:          tmuxSession,
		providers:            providers,
		userConfig:           userConfig,
		recoveryPollInterval: options.recoveryPollInterval,
		recoveryWorkerLimit:  options.recoveryWorkerLimit,
		statusCacheMaxAge:    options.statusCacheMaxAge,
		paneTraces:           newBoundedCache[paneTraceKey, paneTrace](maxPaneTraceEntries),
		codexFallbackRetries: newBoundedCache[string, time.Time](maxPaneTraceEntries),
		agentNamings:         newBoundedCache[agentNamingKey, struct{}](maxAgentNamingEntries),
		newAgentSessionID:    newAgentSessionID,
		now:                  time.Now,
		startBackground:      func(work func()) { go work() },
	}
	observation.statusObserver = newTaskStatusObserver(observation)
	return observation
}

// supportedProviderClient returns the adapter client for a supported provider
// without requiring the provider to be configured. Use it for read-side
// behavior that must keep working for agents whose provider is no longer
// configured.
func supportedProviderClient(
	providers map[Provider]ProviderClient,
	provider Provider,
) (ProviderClient, error) {
	providerClient, ok := providers[provider]
	if !ok {
		return nil, fmt.Errorf("provider %q unavailable", provider)
	}

	return providerClient, nil
}

func (o *taskObservation) GetTaskActivity(
	ctx context.Context,
	taskID string,
	limit int,
) ([]TaskActivityEvent, error) {
	taskID = strings.TrimSpace(taskID)
	events, err := o.tasks.GetTaskActivity(ctx, taskID, 0)
	if err != nil {
		return nil, err
	}
	events = mergeTaskActivity(events, o.recoveredTaskActivity(ctx, taskID, events))

	if limit <= 0 {
		return events, nil
	}

	return activityWindowWithLastUserPrompt(events, limit), nil
}

// GetTaskUsage reads a task's token usage, and its open agent sessions'
// compactions, context usage and models, from their transcripts.
func (o *taskObservation) GetTaskUsage(ctx context.Context, taskID string) (*TaskUsage, error) {
	taskID = strings.TrimSpace(taskID)
	sessions, err := o.tasks.ListTaskProviderSessions(ctx, taskID)
	if err != nil {
		return nil, err
	}

	tokens, err := o.taskTokenUsage(ctx, sessions)
	if err != nil {
		return nil, err
	}
	agents, err := o.agentConversationUsage(ctx, taskID, sessions)
	if err != nil {
		return nil, err
	}
	if tokens == nil && len(agents.compactions) == 0 && len(agents.context) == 0 && len(agents.models) == 0 {
		return nil, nil
	}

	return &TaskUsage{
		Tokens:           tokens,
		AgentCompactions: agents.compactions,
		AgentContext:     agents.context,
		AgentModels:      agents.models,
	}, nil
}

// taskTokenUsage sums the token usage of the latest transcript of each of a
// task's Provider sessions.
func (o *taskObservation) taskTokenUsage(ctx context.Context, sessions []TaskProviderSession) (*TaskTokenUsage, error) {
	latestBySession := latestProviderSessionsByID(sessions)
	if len(latestBySession) == 0 {
		return nil, nil
	}

	var total TaskTokenUsage
	for _, session := range latestBySession {
		transcriptPath := strings.TrimSpace(session.TranscriptPath)
		if transcriptPath == "" {
			continue
		}
		providerClient, err := supportedProviderClient(o.providers, session.Provider)
		if err != nil {
			continue
		}
		usage, err := providerClient.ReadSessionTokenUsage(ctx, transcriptPath)
		if err != nil {
			return nil, fmt.Errorf("read session token usage %q: %w", transcriptPath, err)
		}
		if usage == nil || usage.IsZero() {
			continue
		}

		total.SessionCount++
		total.InputTokens += usage.InputTokens
		total.OutputTokens += usage.OutputTokens
		total.CachedInputTokens += usage.CachedInputTokens
		total.CacheCreationInputTokens += usage.CacheCreationInputTokens
		total.ReasoningOutputTokens += usage.ReasoningOutputTokens
		total.TotalTokens += usage.TotalTokens
	}

	if total.IsZero() {
		return nil, nil
	}

	return &total, nil
}

// agentUsage is what open agent sessions' transcripts record, by Agent
// session ID.
type agentUsage struct {
	compactions map[string]Compactions
	context     map[string]ContextUsage
	models      map[string]AgentModel
}

// agentConversationUsage reads the compactions, context usage and model of
// each open agent session's current Provider session, leaving out an agent
// session's compactions when it has none, and its context usage and model
// when nothing records them. /clear starts a new Provider session, so it
// starts them over. An agent whose transcript cannot be read is left out too, as its
// markers are not worth failing the task's token usage over.
func (o *taskObservation) agentConversationUsage(
	ctx context.Context,
	taskID string,
	history []TaskProviderSession,
) (agentUsage, error) {
	open, err := o.tasks.ListOpenAgentSessions(ctx, taskID)
	if err != nil {
		return agentUsage{}, fmt.Errorf("list open agent sessions: %w", err)
	}

	var agents agentUsage
	for _, session := range open {
		conversation := conversationHistory(history, session)
		if len(conversation) == 0 {
			continue
		}
		providerClient, err := supportedProviderClient(o.providers, session.Provider)
		if err != nil {
			continue
		}
		usage, err := providerClient.ReadConversationUsage(ctx, conversation)
		if err != nil {
			continue
		}
		if usage.Compactions.Total > 0 {
			if agents.compactions == nil {
				agents.compactions = make(map[string]Compactions)
			}
			agents.compactions[session.ID] = usage.Compactions
		}
		if usage.Context != nil {
			if agents.context == nil {
				agents.context = make(map[string]ContextUsage)
			}
			agents.context[session.ID] = *usage.Context
		}
		if usage.Model != "" {
			if agents.models == nil {
				agents.models = make(map[string]AgentModel)
			}
			agents.models[session.ID] = AgentModel{Model: usage.Model, ReasoningLevel: usage.ReasoningLevel}
		}
	}
	return agents, nil
}

func (o *taskObservation) LatestTaskStatus(ctx context.Context, taskID string) (*TaskStatusUpdate, error) {
	return o.statusObserver.LatestTaskStatus(ctx, strings.TrimSpace(taskID))
}

func (o *taskObservation) SubscribeTaskStatus(
	ctx context.Context,
	taskID string,
) (<-chan TaskStatusUpdate, error) {
	return o.statusObserver.SubscribeTaskStatus(ctx, strings.TrimSpace(taskID))
}

func (o *taskObservation) HandleHookEvent(ctx context.Context, input HookEventInput) error {
	if input.Provider == "" {
		return ErrUnmanagedHookEvent
	}

	providerClient, err := supportedProviderClient(o.providers, input.Provider)
	if err != nil {
		return err
	}

	// Hook routes exist for every supported provider, so observation decides
	// here whether an incoming hook is actionable: hooks from providers the
	// user has not configured are ignored without task changes.
	if o.userConfig == nil {
		return fmt.Errorf("user config store not configured")
	}
	setup, err := o.userConfig.GetProviderSetup(ctx)
	if err != nil {
		return err
	}
	if setup == nil || !setup.IsConfigured(input.Provider) {
		return ErrUnmanagedHookEvent
	}

	input.TaskID = strings.TrimSpace(input.TaskID)
	if input.TaskID == "" {
		resolvedTaskID, err := o.resolveTaskIDFromCwd(ctx, input)
		if err != nil {
			return err
		}
		input.TaskID = resolvedTaskID
	}

	if err := o.recordHookSession(ctx, input); err != nil {
		return err
	}

	update, err := providerClient.HookEventToTaskStatus(input)
	if err != nil {
		return err
	}
	if update != nil {
		normalizeProviderHookStatusUpdate(update, input)
	}

	// The event drives the status of the agent session it came from, whatever
	// provider the task was created with, and its activity is recorded
	// against that agent session. Without a task record, task is nil and
	// there is nothing to place the event in.
	task, _ := taskByID(ctx, o.tasks, input.TaskID)
	return o.recordAgentSession(ctx, task, input, update, taskActivityEventFromHookInput(input))
}

func (o *taskObservation) resolveTaskIDFromCwd(ctx context.Context, input HookEventInput) (string, error) {
	cwd := strings.TrimSpace(input.Cwd)
	if cwd == "" {
		return "", ErrUnmanagedHookEvent
	}

	tasks, err := o.tasks.ListTasks(ctx)
	if err != nil {
		return "", fmt.Errorf("list tasks for hook resolution: %w", err)
	}

	// Only an agent at the worktree root is the task's: Reconnect restores
	// agents there, where one started in a subdirectory could not resume.
	for _, task := range tasks {
		if task != nil && strings.TrimSpace(task.WorktreePath) == cwd {
			return strings.TrimSpace(task.ID), nil
		}
	}

	// An agent started at the root stays the task's after its cwd moves
	// below it, as a cd in Claude's Bash tool moves it: the task's open agent
	// session in the hook's pane vouches for it.
	task := FindTaskAtPath(tasks, cwd)
	if task == nil || input.TmuxPane == "" {
		return "", ErrUnmanagedHookEvent
	}
	session, err := o.tasks.OpenAgentSessionOnPane(ctx, input.TmuxServer, input.TmuxPane)
	if err != nil {
		return "", fmt.Errorf("find agent session on hook pane: %w", err)
	}
	if session == nil || session.TaskID != task.ID || session.Provider != input.Provider {
		return "", ErrUnmanagedHookEvent
	}
	return task.ID, nil
}

func (o *taskObservation) recoveredTaskActivity(
	ctx context.Context,
	taskID string,
	events []TaskActivityEvent,
) []TaskActivityEvent {
	sessions, err := o.tasks.ListTaskProviderSessions(ctx, taskID)
	if err != nil {
		return nil
	}

	after := latestTaskActivityObservedAt(events)
	var recovered []TaskActivityEvent
	for _, session := range latestProviderSessionsByID(sessions) {
		providerClient, err := supportedProviderClient(o.providers, session.Provider)
		if err != nil {
			continue
		}
		activity, err := providerClient.ReadSessionActivity(ctx, session, after)
		if err != nil {
			continue
		}
		recovered = append(recovered, activity...)
	}
	return recovered
}

func (o *taskObservation) recordHookSession(ctx context.Context, input HookEventInput) error {
	input.SessionID = strings.TrimSpace(input.SessionID)
	if input.SessionID == "" {
		return nil
	}
	// A SessionEnd adds nothing to its Provider session's history, and Codex
	// sends one up to 30 minutes after the agent left that Provider session:
	// recording it could change which transcript token usage and activity
	// recovery read.
	if strings.TrimSpace(input.EventName) == HookEventSessionEnd {
		return nil
	}

	observedAt := input.OccurredAt
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	if err := o.tasks.UpsertTaskProviderSession(ctx, TaskProviderSession{
		TaskID:            input.TaskID,
		Provider:          input.Provider,
		ProviderSessionID: input.SessionID,
		TranscriptPath:    strings.TrimSpace(input.TranscriptPath),
		StartSource:       strings.TrimSpace(input.StartSource),
		Model:             strings.TrimSpace(input.Model),
		ModelSwitch:       strings.TrimSpace(input.EventName) == HookEventPostModelSwitch,
		Cwd:               strings.TrimSpace(input.Cwd),
		FirstObservedAt:   observedAt,
		LastObservedAt:    observedAt,
		LastEventName:     strings.TrimSpace(input.EventName),
	}); err != nil {
		return fmt.Errorf("upsert task provider session: %w", err)
	}
	return nil
}

// recordHookActivity records a hook event's activity, if any, against the
// agent session the event was placed in, or none. An agent session's new
// prompt changes what its task's status carries, so it marks the task
// changed. Callers hold agentSessionMu.
func (o *taskObservation) recordHookActivity(
	ctx context.Context,
	activity *TaskActivityEvent,
	agentSessionID string,
	changes agentSessionChanges,
) error {
	if activity == nil {
		return nil
	}
	event := *activity
	event.AgentSessionID = agentSessionID
	if err := o.tasks.RecordTaskActivity(ctx, event); err != nil {
		return fmt.Errorf("record task activity: %w", err)
	}
	if agentSessionID != "" && event.Role == TaskActivityRoleUser {
		changes[event.TaskID] = true
	}
	return nil
}

func normalizeProviderHookStatusUpdate(update *TaskStatusUpdate, input HookEventInput) {
	if strings.TrimSpace(update.TaskID) == "" {
		update.TaskID = input.TaskID
	}
	if update.Provider == "" {
		update.Provider = input.Provider
	}
	if update.ObservedAt.IsZero() {
		update.ObservedAt = input.OccurredAt
	}
	update.TaskID = strings.TrimSpace(update.TaskID)
}

// taskStatusUpdatesEqual reports whether two updates say the same thing,
// including about every live agent session, so a side agent's change is
// published even when the task's own status stays the same.
func taskStatusUpdatesEqual(left *TaskStatusUpdate, right *TaskStatusUpdate) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.ObservedAt.Equal(right.ObservedAt) &&
		left.TaskID == right.TaskID &&
		left.RawEventName == right.RawEventName &&
		left.Provider == right.Provider &&
		left.Phase == right.Phase &&
		left.BackgroundWork == right.BackgroundWork &&
		left.Unseen == right.Unseen &&
		left.LeadAgentSessionID == right.LeadAgentSessionID &&
		slices.EqualFunc(left.AgentSessions, right.AgentSessions, liveAgentSessionsEqual)
}

func liveAgentSessionsEqual(left LiveAgentSession, right LiveAgentSession) bool {
	sameLocation := left.Location == nil && right.Location == nil ||
		left.Location != nil && right.Location != nil && *left.Location == *right.Location
	return left.ID == right.ID &&
		left.Provider == right.Provider &&
		left.Pane == right.Pane &&
		sameLocation &&
		agentSessionStatusesEqual(left.Status, right.Status) &&
		left.LatestPrompt == right.LatestPrompt &&
		left.Name == right.Name &&
		left.Unseen == right.Unseen
}

func taskSessionCommandsMatch(activeCommand, expectedCommand string) bool {
	if activeCommand == expectedCommand {
		return true
	}
	return strings.HasPrefix(activeCommand, expectedCommand+"-")
}

func taskActivityEventFromHookInput(input HookEventInput) *TaskActivityEvent {
	event := TaskActivityEvent{
		TaskID:     strings.TrimSpace(input.TaskID),
		TurnID:     strings.TrimSpace(input.TurnID),
		EventName:  strings.TrimSpace(input.EventName),
		ObservedAt: input.OccurredAt,
	}

	switch event.EventName {
	case HookEventUserPromptSubmit:
		event.Role = TaskActivityRoleUser
		event.Text = compactActivityText(input.PromptText)
	case HookEventPostToolUse:
		event.Role = TaskActivityRoleAssistant
		event.Text = compactActivityText(input.CommandText)
	case HookEventStop:
		event.Role = TaskActivityRoleAssistant
		event.Text = compactActivityText(input.LastAssistantMessage)
	default:
		return nil
	}

	if event.TaskID == "" || event.Text == "" {
		return nil
	}

	return &event
}

func activityWindowWithLastUserPrompt(events []TaskActivityEvent, limit int) []TaskActivityEvent {
	if limit <= 0 || len(events) <= limit {
		return events
	}

	window := append([]TaskActivityEvent(nil), events[len(events)-limit:]...)

	lastUserIndex := -1
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Role == TaskActivityRoleUser && strings.TrimSpace(events[i].Text) != "" {
			lastUserIndex = i
			break
		}
	}
	if lastUserIndex < 0 {
		return window
	}

	lastUser := events[lastUserIndex]
	for _, event := range window {
		if event == lastUser {
			return window
		}
	}

	return append([]TaskActivityEvent{lastUser}, window...)
}

func latestTaskActivityObservedAt(events []TaskActivityEvent) time.Time {
	var latest time.Time
	for _, event := range events {
		if event.ObservedAt.After(latest) {
			latest = event.ObservedAt
		}
	}
	return latest
}

func mergeTaskActivity(stored []TaskActivityEvent, recovered []TaskActivityEvent) []TaskActivityEvent {
	merged := make([]TaskActivityEvent, 0, len(stored)+len(recovered))
	merged = append(merged, stored...)
	merged = append(merged, recovered...)
	sort.SliceStable(merged, func(i, j int) bool {
		left := merged[i]
		right := merged[j]
		if !left.ObservedAt.Equal(right.ObservedAt) {
			return left.ObservedAt.Before(right.ObservedAt)
		}
		if left.Role != right.Role {
			return left.Role < right.Role
		}
		if left.EventName != right.EventName {
			return left.EventName < right.EventName
		}
		return left.Text < right.Text
	})
	return merged
}

func latestProviderSessionsByID(sessions []TaskProviderSession) []TaskProviderSession {
	latestByKey := make(map[string]TaskProviderSession)
	for _, session := range sessions {
		provider := strings.TrimSpace(string(session.Provider))
		sessionID := strings.TrimSpace(session.ProviderSessionID)
		transcriptPath := strings.TrimSpace(session.TranscriptPath)
		if provider == "" || sessionID == "" || transcriptPath == "" {
			continue
		}

		session.Provider = Provider(provider)
		session.ProviderSessionID = sessionID
		session.TranscriptPath = transcriptPath
		key := provider + "\x00" + sessionID
		current, ok := latestByKey[key]
		if !ok || session.LastObservedAt.After(current.LastObservedAt) {
			latestByKey[key] = session
		}
	}

	latest := make([]TaskProviderSession, 0, len(latestByKey))
	for _, session := range latestByKey {
		latest = append(latest, session)
	}
	sort.SliceStable(latest, func(i, j int) bool {
		left := latest[i]
		right := latest[j]
		if !left.LastObservedAt.Equal(right.LastObservedAt) {
			return left.LastObservedAt.Before(right.LastObservedAt)
		}
		if left.Provider != right.Provider {
			return left.Provider < right.Provider
		}
		return left.ProviderSessionID < right.ProviderSessionID
	})
	return latest
}

func compactActivityText(value string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
}
