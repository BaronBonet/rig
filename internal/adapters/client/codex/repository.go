package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BaronBonet/rig/internal/adapters/client/providerkit"
	"github.com/BaronBonet/rig/internal/core"
	"github.com/BaronBonet/rig/internal/pkg/prompts"
	"github.com/BaronBonet/rig/internal/pkg/subprocess"
)

const (
	readyMarker          = "›"
	codexHookPath        = "/codex-hook"
	legacyCodexHookPath  = "/hook"
	defaultCodexHooksURL = "http://127.0.0.1:4124" + codexHookPath
	// noDaemonFlag keeps a Rig-launched Codex off the shared background
	// app-server. Hooks run in the process that owns the session and see its
	// environment, so only an embedded session's hooks report the tmux pane
	// Codex runs in; the shared server's hooks report the pane of whichever
	// client started the server.
	noDaemonFlag = "--no-daemon"
)

// hookCatalog is Codex's hook event catalog: the one declaration of which
// hook events Rig observes from Codex, how each is matched, and which
// runtime phase it drives. Registration rules, the required-events health
// check, and the hook-to-status mapping are derived from it.
//
// SessionStart matches every source that starts a Provider session in the
// agent: a new session, a resume and /clear. Not compact: it can fire
// mid-turn, and SessionStart drives starting, which would reset a working
// agent. Not fork either: the model can fork the conversation into a
// background task and start that task mid-turn, and its SessionStart would
// move the agent session off the conversation the user is in. A fork the
// user makes reaches the agent session with its first prompt instead. Until
// then the agent session stays on the conversation it left; if that one idles
// out first, its SessionEnd ends the agent session, and the fork's first
// prompt opens a new one.
//
// SessionEnd drives no phase: task observation ends the agent session when
// its current Provider session ends. Codex runs it for the main thread during
// teardown, with a 1s default timeout, shorter than the forwarder's POST may
// take.
//
// Tool hooks match Bash only: Codex reports shell commands through Bash tool
// events, and those are the tool signals Rig ingests for activity and status.
//
// PreCompact starts work even when Codex has yet to run UserPromptSubmit for
// a queued prompt. Transcript recovery observes the end of a standalone compaction.
//
// SubagentStart drives no phase. It records a thread-spawned subagent's
// transcript in provider session history as soon as the subagent is spawned,
// so status recovery can count subagents still running after the root agent's
// turn ends.
var hookCatalog = providerkit.Catalog{
	{Event: core.HookEventSessionStart, Matcher: "startup|resume|clear", Phase: core.TaskStatusPhaseStarting},
	{Event: core.HookEventSessionEnd, Timeout: providerkit.SessionEndTimeout},
	{Event: core.HookEventUserPromptSubmit, Phase: core.TaskStatusPhaseWorking},
	{Event: core.HookEventPreToolUse, Matcher: "Bash", Phase: core.TaskStatusPhaseWorking},
	{Event: core.HookEventPostToolUse, Matcher: "Bash", Phase: core.TaskStatusPhaseWorking},
	{Event: core.HookEventPreCompact, Phase: core.TaskStatusPhaseWorking},
	{Event: core.HookEventPermissionRequest, Phase: core.TaskStatusPhaseWaitingForInput},
	{Event: core.HookEventStop, Phase: core.TaskStatusPhaseWaitingForInput},
	{Event: core.HookEventSubagentStart},
}

// titleSkipPrefixes rejects Codex-specific CLI noise when parsing task title
// suggestions (common CLI noise is rejected by providerkit).
var titleSkipPrefixes = []string{"tokens used", "openai codex"}

type repository struct {
	runner       subprocess.Runner
	codexHomeDir func() (string, error)
	// userHomeDir is the user's home directory. Codex reads user skills from
	// ~/.agents/skills, not from Codex home.
	userHomeDir         func() (string, error)
	binary              string
	collectorURL        string
	hookSecret          string
	transcriptIndexOnce sync.Once
	transcripts         *codexTranscriptIndex
	transcriptKindMu    sync.Mutex
	transcriptKinds     map[string]codexTranscriptKind
	transcriptKindOrder []string
}

func New(runner subprocess.Runner, cfg Config, hooks HookForwardingConfig) core.ProviderClient {
	collectorURL := strings.TrimSpace(hooks.CollectorURL)
	if collectorURL == "" {
		collectorURL = defaultCodexHooksURL
	}

	return &repository{
		runner:       runner,
		binary:       cfg.Binary,
		collectorURL: collectorURL,
		hookSecret:   strings.TrimSpace(hooks.HookSecret),
		codexHomeDir: defaultCodexHomeDir,
		userHomeDir:  os.UserHomeDir,
		transcripts:  newCodexTranscriptIndex(defaultCodexTranscriptIndexBudget),
	}
}

func NewHookForwardingConfig(hookListenAddr string, hookSecret string) HookForwardingConfig {
	collectorURL := strings.TrimSpace(hookListenAddr)
	if collectorURL != "" &&
		!strings.HasPrefix(collectorURL, "http://") &&
		!strings.HasPrefix(collectorURL, "https://") {
		collectorURL = "http://" + collectorURL + codexHookPath
	}

	return HookForwardingConfig{
		CollectorURL: collectorURL,
		HookSecret:   strings.TrimSpace(hookSecret),
	}
}

func (r *repository) Doctor(ctx context.Context) error {
	if _, err := r.runner.Run(ctx, "", r.binary, "--version"); err != nil {
		return err
	}

	if err := r.healthCheckHookForwarding(); err != nil {
		return fmt.Errorf("codex rig hook forwarding: %w", err)
	}

	return nil
}

// SuggestTaskName names a task with codex exec in the task's repository. The
// read-only sandbox lets Codex read a ticket the prompt refers to with the
// user's own tools (gh, tracker MCP servers) without touching the checkout.
func (r *repository) SuggestTaskName(ctx context.Context, repoRoot string, prompt string) (core.TaskSuggestion, error) {
	return providerkit.SuggestWithTicketLookup(
		ctx,
		func(ctx context.Context, lookupTickets bool) (core.TaskSuggestion, error) {
			return r.suggestTaskName(ctx, repoRoot, prompt, lookupTickets)
		},
	)
}

func (r *repository) suggestTaskName(
	ctx context.Context,
	repoRoot string,
	prompt string,
	lookupTickets bool,
) (core.TaskSuggestion, error) {
	tmpFile, err := os.CreateTemp("", "rig-codex-name-*.txt")
	if err != nil {
		return core.TaskSuggestion{}, err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	result, err := r.runner.Run(
		ctx,
		repoRoot,
		r.binary,
		"exec",
		"--sandbox",
		"read-only",
		"--ephemeral",
		"--skip-git-repo-check",
		"--output-last-message",
		tmpPath,
		prompts.SuggestTask(prompt, lookupTickets),
	)

	fileOutput := readOutputFile(tmpPath)
	if suggestion, ok := parsePreferredSuggestion(fileOutput, result.Stdout, !lookupTickets); ok {
		return suggestion, nil
	}
	if err != nil {
		return core.TaskSuggestion{}, fmt.Errorf("codex exec failed: %w", err)
	}

	return core.TaskSuggestion{}, fmt.Errorf("codex did not return a usable task title")
}

func (r *repository) EnsureTaskSessionEnvironment(context.Context) error {
	codexHome, err := r.resolveCodexHomeDir()
	if err != nil {
		return err
	}

	scriptPath := filepath.Join(codexHome, "hooks", "forward-to-rig.sh")
	if err := r.forwarder().WriteScript(scriptPath); err != nil {
		return err
	}

	hooksPath := filepath.Join(codexHome, "hooks.json")
	cfg, err := r.loadHookConfig(hooksPath)
	if err != nil {
		return err
	}

	if err := r.ensureRigHookRules(&cfg, scriptPath); err != nil {
		return err
	}

	hooksJSON, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal codex hooks config: %w", err)
	}
	hooksJSON = append(hooksJSON, '\n')
	if err := os.WriteFile(hooksPath, hooksJSON, 0o644); err != nil {
		return fmt.Errorf("write codex hooks config: %w", err)
	}

	return nil
}

// InstallRigSkill writes the Rig skill to the user's Codex skills, replacing
// the one an earlier Rig wrote.
func (r *repository) InstallRigSkill(context.Context) error {
	path, err := r.rigSkillPath()
	if err != nil {
		return err
	}

	return providerkit.WriteRigSkill(path)
}

// CheckRigSkill fails when the user's Codex skills lack the Rig skill this
// Rig version installs.
func (r *repository) CheckRigSkill(context.Context) error {
	path, err := r.rigSkillPath()
	if err != nil {
		return err
	}

	return providerkit.CheckRigSkill(path)
}

func (r *repository) rigSkillPath() (string, error) {
	home, err := r.userHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve codex user skills dir: %w", err)
	}
	home = strings.TrimSpace(home)
	if home == "" {
		return "", fmt.Errorf("home directory is required")
	}

	return filepath.Join(home, ".agents", "skills", "rig", "SKILL.md"), nil
}

func (r *repository) BuildWorkspaceBootstrapSpec(_ *core.Task) (core.WorkspaceBootstrapSpec, error) {
	return core.WorkspaceBootstrapSpec{}, nil
}

// BuildTaskSessionLaunchSpec starts Codex on the task's launch model and
// reasoning level, when the task was launched on Codex and they are set.
func (r *repository) BuildTaskSessionLaunchSpec(task *core.Task) (core.TaskSessionLaunchSpec, error) {
	var prefillInput []string
	if strings.TrimSpace(task.Prompt) != "" {
		prefillInput = []string{task.Prompt}
	}

	codexHome, err := r.taskCodexHome()
	if err != nil {
		return core.TaskSessionLaunchSpec{}, err
	}
	args := append([]string{noDaemonFlag}, launchChoiceArgs(task.LaunchChoiceFor(core.ProviderCodex))...)

	return core.TaskSessionLaunchSpec{
		Command:      r.codexTaskCommand(codexHome, args...),
		AgentBinary:  r.binary,
		ReadyMarker:  readyMarker,
		PrefillInput: prefillInput,
	}, nil
}

// BuildReconnectTaskSessionLaunchSpec resumes sessionID on the model and
// reasoning level it last ran a turn with. Codex resumes a session on the
// model of the user's config rather than its own, so they are read from the
// session's rollout, which follows a /model change too. Without one to read,
// a task launched on Codex resumes on its launch choice, and the agent
// session of any other task on the user's config.
func (r *repository) BuildReconnectTaskSessionLaunchSpec(
	task *core.Task,
	sessionID string,
) (core.TaskSessionLaunchSpec, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return core.TaskSessionLaunchSpec{}, fmt.Errorf("session ID is required")
	}

	codexHome, err := r.taskCodexHome()
	if err != nil {
		return core.TaskSessionLaunchSpec{}, err
	}
	model, reasoningLevel := task.LaunchChoiceFor(core.ProviderCodex)
	if turn, ok := lastTurnContext(findRollout(codexHome, sessionID)); ok {
		model, reasoningLevel = turn.Model, turn.Effort
	}
	args := append([]string{"resume", noDaemonFlag}, launchChoiceArgs(model, reasoningLevel)...)

	return core.TaskSessionLaunchSpec{
		Command:     r.codexTaskCommand(codexHome, append(args, sessionID)...),
		AgentBinary: r.binary,
		ReadyMarker: readyMarker,
	}, nil
}

// launchChoiceArgs returns the Codex flags for a model and reasoning level,
// leaving out each that is empty, so the user's config applies to it. Codex
// parses the reasoning level as TOML, and takes a bare word that is not TOML
// as a literal string.
func launchChoiceArgs(model string, reasoningLevel string) []string {
	var args []string
	if model != "" {
		args = append(args, "-m", model)
	}
	if reasoningLevel != "" {
		args = append(args, "-c", "model_reasoning_effort="+reasoningLevel)
	}
	return args
}

func (r *repository) TaskSessionCommandName() string {
	commandName := filepath.Base(strings.TrimSpace(r.binary))
	if commandName == "." {
		return "codex"
	}
	return commandName
}

// taskCodexHome resolves the Codex home a task's Codex runs with.
func (r *repository) taskCodexHome() (string, error) {
	codexHome, err := r.resolveCodexHomeDir()
	if err != nil {
		return "", err
	}
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return "", fmt.Errorf("codex home is required")
	}
	return codexHome, nil
}

func (r *repository) codexTaskCommand(codexHome string, args ...string) []string {
	command := []string{"env", "CODEX_HOME=" + codexHome, r.binary}
	return append(command, args...)
}

func readOutputFile(path string) string {
	fileBytes, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return string(fileBytes)
}

// parsePreferredSuggestion reads the suggestion from the last message file
// before stdout. allowPlainTitle accepts a plain-text line as the title, which
// is unsafe after a ticket lookup: its last line may be commentary.
func parsePreferredSuggestion(fileOutput, stdout string, allowPlainTitle bool) (core.TaskSuggestion, bool) {
	for _, candidate := range []string{fileOutput, stdout} {
		if suggestion, ok := providerkit.ParseSuggestion(candidate, titleSkipPrefixes); ok {
			return suggestion, true
		}
		if !allowPlainTitle {
			continue
		}
		if title := providerkit.ExtractTitle(candidate, titleSkipPrefixes); title != "" {
			return core.TaskSuggestion{Name: title, BranchType: "feat"}, true
		}
	}

	return core.TaskSuggestion{}, false
}

func (r *repository) commandForEvent(scriptPath string, eventName string) string {
	return "/bin/sh " + providerkit.ShellQuote(scriptPath) + " " + providerkit.ShellQuote(strings.TrimSpace(eventName))
}

func (r *repository) forwarder() providerkit.Forwarder {
	return providerkit.Forwarder{
		ProviderLabel: "codex",
		EventHeader:   "X-Codex-Hook-Event",
		CollectorURL:  r.collectorURL,
		HookSecret:    r.hookSecret,
	}
}

func (r *repository) loadHookConfig(path string) (providerkit.HookConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return providerkit.HookConfig{Hooks: map[string][]providerkit.HookRule{}}, nil
		}
		return providerkit.HookConfig{}, fmt.Errorf("read codex hooks config: %w", err)
	}

	var cfg providerkit.HookConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return providerkit.HookConfig{}, fmt.Errorf("decode codex hooks config: %w", err)
	}
	if cfg.Hooks == nil {
		cfg.Hooks = map[string][]providerkit.HookRule{}
	}

	return cfg, nil
}

func (r *repository) healthCheckHookForwarding() error {
	codexHome, err := r.resolveCodexHomeDir()
	if err != nil {
		return err
	}
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return fmt.Errorf("codex home is required")
	}

	scriptPath := filepath.Join(codexHome, "hooks", "forward-to-rig.sh")
	if err := providerkit.HealthCheckScript(scriptPath, r.collectorURL); err != nil {
		return err
	}

	cfg, err := r.loadHookConfig(filepath.Join(codexHome, "hooks.json"))
	if err != nil {
		return err
	}
	for _, eventName := range hookCatalog.EventNames() {
		if !hookConfigHasScriptCommand(cfg, eventName, scriptPath) {
			return fmt.Errorf("missing %s hook for %s", eventName, scriptPath)
		}
	}

	return nil
}

func hookConfigHasScriptCommand(cfg providerkit.HookConfig, eventName string, scriptPath string) bool {
	for _, rule := range cfg.Hooks[eventName] {
		if providerkit.HookRuleHasScriptCommand(rule, scriptPath) {
			return true
		}
	}
	return false
}

func (r *repository) ensureRigHookRules(cfg *providerkit.HookConfig, scriptPath string) error {
	if cfg == nil {
		return nil
	}

	cfg.Hooks = providerkit.MergeRigHookRules(cfg.Hooks, hookCatalog.HookRules(func(eventName string) string {
		return r.commandForEvent(scriptPath, eventName)
	}), scriptPath)

	return nil
}

func (r *repository) resolveCodexHomeDir() (string, error) {
	if r.codexHomeDir == nil {
		return defaultCodexHomeDir()
	}
	return r.codexHomeDir()
}

func defaultCodexHomeDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("CODEX_HOME")); custom != "" {
		return custom, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve codex home: %w", err)
	}

	return filepath.Join(home, ".codex"), nil
}
