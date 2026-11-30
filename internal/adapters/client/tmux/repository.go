package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BaronBonet/rig/internal/core"
	"github.com/BaronBonet/rig/internal/pkg/subprocess"
)

const (
	promptSubmitDelay      = 500 * time.Millisecond
	promptInputSettleDelay = 500 * time.Millisecond
	// prefillSubmitDelay separates pasting the prefill input from pressing
	// Enter to submit it, so an agent that detects pastes by how fast keys
	// arrive, as Codex does, reads the Enter as a submit rather than as part
	// of the paste.
	prefillSubmitDelay = 500 * time.Millisecond
	taskWindowName     = "task"
)

type repository struct {
	runner subprocess.Runner
	now    func() time.Time
	sleep  func(time.Duration)
	getenv func(string) string
}

func New(runner subprocess.Runner) core.TmuxSessionClient {
	return &repository{
		runner: runner,
		now:    time.Now,
		sleep:  time.Sleep,
		getenv: os.Getenv,
	}
}

func (r *repository) HealthCheck(ctx context.Context) error {
	_, err := r.runner.Run(ctx, "", "tmux", "-V")
	return err
}

// StartTaskSession creates the task's session and launches the agent in its
// task window. It never launches into a session that already exists, where an
// agent may be running: typed keys would reach that agent.
//
// It types the launch's prefill input once the agent's binary runs in the
// foreground and the window shows its ready marker. For an agent that reports
// that it takes input with a hook event instead, it types nothing: it waits
// for the binary alone, and leaves the input to PrefillAgentPane.
func (r *repository) StartTaskSession(
	ctx context.Context,
	task *core.Task,
	launch core.TaskSessionLaunchSpec,
) (core.TmuxPaneRef, error) {
	if r.sessionExists(ctx, task.TmuxSession) {
		return core.TmuxPaneRef{}, fmt.Errorf(
			"%w: %s",
			core.ErrTaskSessionExists,
			normalizedSessionName(task.TmuxSession),
		)
	}
	pane, err := r.createSession(ctx, task.TmuxSession, task.WorktreePath)
	if err != nil {
		return core.TmuxPaneRef{}, err
	}

	if len(launch.Command) == 0 {
		return pane, nil
	}

	target := exactWindowTarget(task.TmuxSession, taskWindowName)
	if err := r.sendKeys(ctx, target, launch.Command); err != nil {
		return core.TmuxPaneRef{}, r.cleanupStartedSession(ctx, task.TmuxSession, err)
	}

	if len(launch.PrefillInput) == 0 {
		return pane, nil
	}

	binary := launch.AgentBinary
	if binary == "" {
		binary = launch.Command[0]
	}
	if launch.ReadyHookEvent != "" {
		if err := r.waitForCommand(ctx, target, binary); err != nil {
			return core.TmuxPaneRef{}, r.cleanupStartedSession(ctx, task.TmuxSession, err)
		}
		return pane, nil
	}
	if err := r.waitForPrompt(ctx, target, binary, launch.ReadyMarker); err != nil {
		return core.TmuxPaneRef{}, r.cleanupStartedSession(ctx, task.TmuxSession, err)
	}
	r.sleep(promptInputSettleDelay)

	buffer := prefillBufferName(normalizedSessionName(task.TmuxSession) + "-" + taskWindowName)
	if err := r.pasteInput(ctx, target, buffer, launch.PrefillInput); err != nil {
		return core.TmuxPaneRef{}, r.cleanupStartedSession(ctx, task.TmuxSession, err)
	}

	if !launch.SubmitPrefill {
		return pane, nil
	}

	r.sleep(prefillSubmitDelay)
	if err := r.ensureAgentInForeground(ctx, target, submittingPrompt); err != nil {
		return core.TmuxPaneRef{}, r.cleanupStartedSession(ctx, task.TmuxSession, err)
	}
	if err := r.pressEnter(ctx, target); err != nil {
		return core.TmuxPaneRef{}, r.cleanupStartedSession(ctx, task.TmuxSession, err)
	}

	return pane, nil
}

// PrefillAgentPane pastes input into the agent running in pane and, when
// submit is set, presses Enter there, once. Like CloseAgentPane it first
// checks that this client's tmux server is the pane's, as pane IDs restart on
// every server. It pastes only once the program in the pane has turned on
// bracketed paste, so the input arrives as one paste. It refuses to type into
// a shell, before the paste and again before Enter: the agent may have
// exited, and Enter would run the input as a command. Whatever fails, it
// leaves the pane and its session as they are.
func (r *repository) PrefillAgentPane(
	ctx context.Context,
	pane core.TmuxPaneRef,
	input []string,
	submit bool,
) error {
	paneID := strings.TrimSpace(pane.ID)
	if paneID == "" {
		return errors.New("tmux did not report the pane the agent runs in")
	}
	result, err := r.runner.Run(ctx, "", "tmux", "display-message", "-p", "-t", paneID, "#{socket_path}\t#{pid}")
	if err != nil {
		return fmt.Errorf("find the agent's pane %s: %w", paneID, err)
	}
	socketPath, serverPID, _ := strings.Cut(strings.TrimRight(result.Stdout, "\r\n"), "\t")
	if !pane.Server.IsZero() && tmuxServer(socketPath, serverPID) != pane.Server {
		return fmt.Errorf("the agent's pane %s is on another tmux server than the one rig reaches", paneID)
	}

	r.sleep(promptInputSettleDelay)
	if err := r.waitForBracketedPaste(ctx, paneID); err != nil {
		return err
	}
	if err := r.ensureAgentInForeground(ctx, paneID, pastingPrompt); err != nil {
		return err
	}
	buffer := prefillBufferName("pane-" + strings.TrimPrefix(paneID, "%"))
	if err := r.pasteInput(ctx, paneID, buffer, input); err != nil {
		return err
	}
	if !submit {
		return nil
	}

	r.sleep(prefillSubmitDelay)
	if err := r.ensureAgentInForeground(ctx, paneID, submittingPrompt); err != nil {
		return err
	}
	return r.pressEnter(ctx, paneID)
}

// SplitAgentPane opens a pane at the right edge of the window that holds pane
// beside, or of the task window when beside is empty, spanning the window's
// height and without selecting it. It evens out the window's panes side by
// side and launches the agent in the new pane. Splitting at the right edge
// puts agents split in one after another left to right in that order; the
// window is found through a pane ID because windows can be renamed. When
// beside has closed, the task window is split instead.
func (r *repository) SplitAgentPane(
	ctx context.Context,
	task *core.Task,
	beside string,
	launch core.TaskSessionLaunchSpec,
) (core.TmuxPaneRef, error) {
	if task == nil || strings.TrimSpace(task.TmuxSession) == "" {
		return core.TmuxPaneRef{}, fmt.Errorf("task tmux session is required")
	}
	if len(launch.Command) == 0 {
		return core.TmuxPaneRef{}, fmt.Errorf("agent launch command is required")
	}
	taskWindow := exactWindowTarget(task.TmuxSession, taskWindowName)
	window := strings.TrimSpace(beside)
	if window == "" {
		window = taskWindow
	}

	result, err := r.splitWindowEdge(ctx, task, window)
	if window != taskWindow && isMissingPaneError(err, result) {
		// The right edge is the same whichever pane of the window is split,
		// so the task window takes the agent where beside would have.
		window = taskWindow
		result, err = r.splitWindowEdge(ctx, task, window)
	}
	if isMissingWindowError(err, result) {
		return core.TmuxPaneRef{}, fmt.Errorf("task window %q is gone: %w", taskWindowName, err)
	}
	if isMissingSessionError(err, result) {
		return core.TmuxPaneRef{}, core.ErrTaskSessionNotFound
	}
	if err != nil {
		return core.TmuxPaneRef{}, err
	}
	pane, ok := parsePaneRef(result.Stdout)
	if !ok {
		err := fmt.Errorf("tmux reported no usable pane for the new agent pane: %q", result.Stdout)
		if pane.ID == "" {
			return core.TmuxPaneRef{}, err
		}
		return core.TmuxPaneRef{}, r.closeUnlaunchedAgentPane(ctx, pane.ID, window, err)
	}
	r.evenOutAgentPanes(ctx, pane.ID)

	if err := r.sendKeys(ctx, pane.ID, launch.Command); err != nil {
		return core.TmuxPaneRef{}, r.closeUnlaunchedAgentPane(ctx, pane.ID, window, err)
	}
	return pane, nil
}

// splitWindowEdge opens a detached pane at the right edge of the window that
// holds target, spanning its height, and reports the new pane.
func (r *repository) splitWindowEdge(ctx context.Context, task *core.Task, target string) (subprocess.Result, error) {
	return r.runner.Run(
		ctx,
		"",
		"tmux",
		"split-window",
		"-d",
		"-h",
		"-f",
		"-P",
		"-F",
		paneRefFormat,
		"-t",
		target,
		"-c",
		task.WorktreePath,
	)
}

// evenOutAgentPanes gives every pane of the window that holds target an equal
// share of its width. It is best-effort: uneven panes still run their agents.
func (r *repository) evenOutAgentPanes(ctx context.Context, target string) {
	_, _ = r.runner.Run(ctx, "", "tmux", "select-layout", "-t", target, "even-horizontal")
}

// closeUnlaunchedAgentPane closes a pane SplitAgentPane opened but could not launch in,
// so no stray shell is left, and evens out the panes left in its window. It
// runs even when the caller's context is done.
func (r *repository) closeUnlaunchedAgentPane(ctx context.Context, paneID string, window string, cause error) error {
	ctx = context.WithoutCancel(ctx)
	_, closeErr := r.runner.Run(ctx, "", "tmux", "kill-pane", "-t", paneID)
	if closeErr == nil {
		r.evenOutAgentPanes(ctx, window)
	}
	return errors.Join(cause, closeErr)
}

func (r *repository) sessionExists(ctx context.Context, sessionName string) bool {
	_, err := r.runner.Run(
		ctx,
		"",
		"tmux",
		"has-session",
		"-t",
		exactSessionOnlyTarget(sessionName),
	)
	return err == nil
}

// AttachTaskSession attaches to the task's Session or, when pane is set, to
// that pane. A pane that no longer exists falls back to the task's Session,
// and so does a pane ID that this client's tmux server, such as another
// server the client runs inside, gives to a different pane.
func (r *repository) AttachTaskSession(ctx context.Context, task *core.Task, pane *core.TmuxPaneRef) error {
	if task == nil || strings.TrimSpace(task.TmuxSession) == "" {
		return fmt.Errorf("task tmux session is required")
	}

	insideTmux := r.getenv != nil && strings.TrimSpace(r.getenv("TMUX")) != ""
	if pane != nil && strings.TrimSpace(pane.ID) != "" {
		if attached, err := r.attachPane(ctx, *pane, insideTmux); attached || err != nil {
			return err
		}
	}

	return r.AttachSession(ctx, task.TmuxSession)
}

// AttachSession switches the client to the session inside tmux, and attaches
// to it outside.
func (r *repository) AttachSession(ctx context.Context, session string) error {
	command := "attach-session"
	if r.getenv != nil && strings.TrimSpace(r.getenv("TMUX")) != "" {
		command = "switch-client"
	}

	result, err := r.runner.Run(
		ctx,
		"",
		"tmux",
		command,
		"-t",
		exactSessionTarget(session),
	)
	if isMissingSessionError(err, result) {
		return core.ErrTaskSessionNotFound
	}
	return err
}

// RepoSession finds the repository's main session among every session's first
// pane, which list-panes -a lists first for each session.
func (r *repository) RepoSession(ctx context.Context, repoRoot string, repoName string) (string, error) {
	result, err := r.runner.Run(ctx, "", "tmux", "list-panes", "-a", "-F", "#{session_name}\t#{pane_current_path}")
	if isNoTmuxServerError(err, result) {
		return "", nil
	}
	if err != nil {
		return "", err
	}

	byPath := ""
	seen := map[string]bool{}
	for line := range strings.Lines(result.Stdout) {
		session, path, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "\t")
		if seen[session] {
			continue
		}
		seen[session] = true
		if strings.EqualFold(session, normalizedSessionName(repoName)) {
			return session, nil
		}
		if byPath == "" && path == repoRoot {
			byPath = session
		}
	}
	return byPath, nil
}

func (r *repository) CreateRepoSession(ctx context.Context, repoRoot string, repoName string) (string, error) {
	result, err := r.runner.Run(
		ctx,
		"",
		"tmux",
		"new-session",
		"-d",
		"-P",
		"-F",
		"#{session_name}",
		"-s",
		strings.ToUpper(normalizedSessionName(repoName)),
		"-c",
		repoRoot,
	)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(result.Stdout), nil
}

// attachPane lands the client on an agent's pane. Pane IDs restart on every
// tmux server, so it first checks that the client's server is the pane's;
// display-message reports the server even for a pane that no longer exists,
// which the attach then finds. Inside tmux the client switches to the pane,
// which selects its session, window and pane at once. Outside, the pane's
// window and the pane are selected before attaching to the session that
// holds it: attach-session selects the window of a pane target but not the
// pane. attached is false, with no error, when the pane cannot be targeted.
func (r *repository) attachPane(ctx context.Context, pane core.TmuxPaneRef, insideTmux bool) (bool, error) {
	paneID := strings.TrimSpace(pane.ID)
	// When tmux cannot say, the task's Session attach reports why.
	if server, ok := r.clientTmuxServer(ctx, paneID); !ok || server != pane.Server {
		return false, nil
	}

	args := []string{"switch-client", "-t", paneID}
	if !insideTmux {
		// tmux stops a command sequence at its first failing command.
		args = []string{"select-window", "-t", paneID, ";", "select-pane", "-t", paneID, ";",
			"attach-session", "-t", paneID}
	}
	result, err := r.runner.Run(ctx, "", "tmux", args...)
	if isMissingPaneError(err, result) {
		return false, nil
	}
	return err == nil, err
}

// clientTmuxServer returns the tmux server this client's tmux commands reach,
// as display-message reports it for target, or false when tmux cannot say.
func (r *repository) clientTmuxServer(ctx context.Context, target string) (core.TmuxServer, bool) {
	result, err := r.runner.Run(ctx, "", "tmux", "display-message", "-p", "-t", target, "#{socket_path}\t#{pid}")
	if err != nil {
		return core.TmuxServer{}, false
	}
	socketPath, serverPID, _ := strings.Cut(strings.TrimRight(result.Stdout, "\r\n"), "\t")
	return tmuxServer(socketPath, serverPID), true
}

// InspectTaskSession reports whether the task's session exists, whichever of
// its windows are still open. Without a tmux server it does not.
func (r *repository) InspectTaskSession(ctx context.Context, task *core.Task) (core.TaskSessionRuntimeState, error) {
	if task == nil || strings.TrimSpace(task.TmuxSession) == "" {
		return core.TaskSessionRuntimeState{}, nil
	}

	result, err := r.runner.Run(ctx, "", "tmux", "has-session", "-t", exactSessionOnlyTarget(task.TmuxSession))
	if isMissingSessionError(err, result) || isNoTmuxServerError(err, result) {
		return core.TaskSessionRuntimeState{}, nil
	}
	if err != nil {
		return core.TaskSessionRuntimeState{}, err
	}

	return core.TaskSessionRuntimeState{Exists: true}, nil
}

// paneInventoryFormat lists every pane on the server. socket_path and pid are
// server-wide, so every line repeats the server's identity. The last four
// fields tell whether an attached client shows the pane.
const paneInventoryFormat = "#{socket_path}\t#{pid}\t#{session_name}\t#{window_index}\t#{window_name}\t" +
	"#{pane_index}\t#{pane_id}\t#{pane_current_command}\t#{pane_pid}\t" +
	"#{session_attached}\t#{window_active}\t#{window_zoomed_flag}\t#{pane_active}"

func (r *repository) InspectTaskSessions(ctx context.Context, tasks []*core.Task) (core.TmuxSnapshot, error) {
	snapshot, _, err := r.inspectServer(ctx, tasks)
	return snapshot, err
}

func (r *repository) LocateProcessPane(
	ctx context.Context,
	task *core.Task,
	pid int,
) (core.TmuxSnapshot, core.ProcessPane, error) {
	snapshot, processes, err := r.inspectServer(ctx, []*core.Task{task})
	if err != nil {
		return core.TmuxSnapshot{}, core.ProcessPane{}, err
	}
	if pid <= 0 || len(snapshot.Panes) == 0 {
		return snapshot, core.ProcessPane{}, nil
	}
	if !processes.available {
		return core.TmuxSnapshot{}, core.ProcessPane{}, fmt.Errorf(
			"locate pane of process %d: process inventory unavailable",
			pid,
		)
	}
	return snapshot, processPane(pid, processes.entries, snapshot.Panes), nil
}

// inspectServer takes one snapshot of the tmux server for the supplied tasks,
// along with the process inventory it was built from.
func (r *repository) inspectServer(
	ctx context.Context,
	tasks []*core.Task,
) (core.TmuxSnapshot, processInventory, error) {
	var snapshot core.TmuxSnapshot
	taskIDsBySession := make(map[string][]string, len(tasks))
	for _, task := range tasks {
		if task == nil {
			continue
		}
		taskID := strings.TrimSpace(task.ID)
		if taskID == "" {
			continue
		}
		session := normalizedSessionName(strings.TrimSpace(task.TmuxSession))
		if session != "" {
			taskIDsBySession[session] = append(taskIDsBySession[session], taskID)
		}
	}

	result, err := r.runner.Run(ctx, "", "tmux", "list-panes", "-a", "-F", paneInventoryFormat)
	if isMissingSessionError(err, result) || isNoTmuxServerError(err, result) {
		return snapshot, processInventory{available: true}, nil
	}
	if err != nil {
		return core.TmuxSnapshot{}, processInventory{}, err
	}

	inventory, complete := parsePaneInventory(result.Stdout)
	if !complete {
		return core.TmuxSnapshot{}, processInventory{}, fmt.Errorf("parse tmux pane inventory: incomplete output")
	}
	allPanePIDs := make([]string, 0, len(inventory))
	for _, pane := range inventory {
		if pane.pid != "" {
			allPanePIDs = append(allPanePIDs, pane.pid)
		}
	}
	processes := r.listProcessesForPanes(ctx, allPanePIDs)
	childProcessesByPID := childProcessesByParentPID(processes.entries, allPanePIDs)

	snapshot.TaskSessionPanes = taskSessionPanes(inventory, taskIDsBySession)
	snapshot.Server, snapshot.Panes = inventoryPanes(
		inventory,
		taskIDsBySession,
		childProcessesByPID,
		processes.available,
	)
	return snapshot, processes, nil
}

// taskSessionPanes lists the IDs of every pane in each tracked task's Session,
// across all its windows, keyed by task ID.
func taskSessionPanes(inventory []paneInventoryEntry, taskIDsBySession map[string][]string) map[string][]string {
	panesByTask := make(map[string][]string)
	listed := make(map[string]bool)
	for _, entry := range inventory {
		for _, taskID := range taskIDsBySession[entry.session] {
			key := taskID + "\x00" + entry.id
			if listed[key] {
				continue
			}
			listed[key] = true
			panesByTask[taskID] = append(panesByTask[taskID], entry.id)
		}
	}
	return panesByTask
}

// maxProcessAncestry bounds the walk from a process up to its pane, which also
// ends a cycle in a malformed process listing. Real chains are a few
// processes deep: hook forwarder, agent CLI, pane shell.
const maxProcessAncestry = 64

// processPane walks from pid up through its ancestors to the first pane root
// process, collecting each process's command on the way. It finds no pane
// when the walk leaves the process inventory or passes maxProcessAncestry.
func processPane(pid int, processes []processEntry, panes []core.TmuxPane) core.ProcessPane {
	paneByRootPID := make(map[int]string, len(panes))
	for _, pane := range panes {
		if pane.PID > 0 {
			paneByRootPID[pane.PID] = pane.ID
		}
	}
	processByPID := make(map[int]processEntry, len(processes))
	for _, process := range processes {
		processByPID[process.pid] = process
	}

	var chain []string
	for depth := 0; depth < maxProcessAncestry && pid > 0; depth++ {
		process, listed := processByPID[pid]
		if listed {
			chain = append(chain, process.process.Command)
		}
		if paneID, ok := paneByRootPID[pid]; ok {
			return core.ProcessPane{Pane: paneID, Chain: chain}
		}
		if !listed {
			return core.ProcessPane{}
		}
		pid = process.ppid
	}
	return core.ProcessPane{}
}

// inventoryPanes returns the server's identity and each pane once. list-panes
// -a prints a pane once per session and window it is linked into, so grouped
// sessions and linked windows repeat pane IDs; a repeat replaces the kept
// entry only when it puts the pane in a task Session and the kept entry does
// not.
func inventoryPanes(
	inventory []paneInventoryEntry,
	taskIDsBySession map[string][]string,
	childProcessesByPID map[string][]core.PaneProcess,
	processInventoryAvailable bool,
) (core.TmuxServer, []core.TmuxPane) {
	var server core.TmuxServer
	panes := make([]core.TmuxPane, 0, len(inventory))
	positionByID := make(map[string]int, len(inventory))
	for _, entry := range inventory {
		if server.IsZero() {
			server = entry.server
		}
		panePID, _ := strconv.Atoi(entry.pid)
		pane := core.TmuxPane{
			ID:                              entry.id,
			Session:                         entry.session,
			WindowIndex:                     entry.windowIndex,
			WindowName:                      entry.window,
			PaneIndex:                       entry.paneIndex,
			Command:                         entry.command,
			PID:                             panePID,
			Children:                        childProcessesByPID[entry.pid],
			ChildProcessEvidenceUnavailable: entry.pid == "" || !processInventoryAvailable,
			Visible:                         entry.visible,
		}
		position, seen := positionByID[entry.id]
		if !seen {
			positionByID[entry.id] = len(panes)
			panes = append(panes, pane)
			continue
		}
		// A pane linked into several sessions is on screen if any of them shows it.
		visible := panes[position].Visible || entry.visible
		_, keptInTaskSession := taskIDsBySession[panes[position].Session]
		_, inTaskSession := taskIDsBySession[entry.session]
		if inTaskSession && !keptInTaskSession {
			panes[position] = pane
		}
		panes[position].Visible = visible
	}
	return server, panes
}

// processInventoryColumns lists every process with its PID, parent PID,
// elapsed time and command name.
const processInventoryColumns = "pid=,ppid=,etime=,comm="

// processInventory is one ps listing of every process. available is false
// when ps failed, so the listing proves nothing.
type processInventory struct {
	entries   []processEntry
	available bool
}

// processEntry is one process of the inventory. parentPID is the parent PID
// as ps printed it, which matches tmux's pane_pid text.
type processEntry struct {
	process   core.PaneProcess
	parentPID string
	pid       int
	ppid      int
}

// listProcessesForPanes lists every process once. Without panes nothing needs
// process evidence, so ps does not run.
func (r *repository) listProcessesForPanes(ctx context.Context, panePIDs []string) processInventory {
	if len(panePIDs) == 0 {
		return processInventory{available: true}
	}

	result, err := r.runner.Run(ctx, "", "ps", "-axo", processInventoryColumns)
	if err != nil {
		return processInventory{}
	}

	now := r.now()
	inventory := processInventory{available: true}
	for _, line := range strings.Split(result.Stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		if pidErr != nil || ppidErr != nil {
			continue
		}
		entry := processEntry{
			process:   core.PaneProcess{Command: strings.Join(fields[3:], " ")},
			parentPID: fields[1],
			pid:       pid,
			ppid:      ppid,
		}
		if elapsed, ok := parseProcessElapsedTime(fields[2]); ok {
			entry.process.StartedAt = now.Add(-elapsed)
		}
		inventory.entries = append(inventory.entries, entry)
	}
	return inventory
}

// childProcessesByParentPID groups the direct children of each pane's root
// process by the pane PID.
func childProcessesByParentPID(processes []processEntry, panePIDs []string) map[string][]core.PaneProcess {
	wanted := make(map[string]bool, len(panePIDs))
	for _, pid := range panePIDs {
		wanted[pid] = true
	}

	processesByPID := make(map[string][]core.PaneProcess)
	for _, entry := range processes {
		if wanted[entry.parentPID] {
			processesByPID[entry.parentPID] = append(processesByPID[entry.parentPID], entry.process)
		}
	}
	return processesByPID
}

// parseProcessElapsedTime parses ps's etime format, [[dd-]hh:]mm:ss.
func parseProcessElapsedTime(raw string) (time.Duration, bool) {
	var days int
	if dayPart, clock, ok := strings.Cut(raw, "-"); ok {
		parsed, err := strconv.Atoi(dayPart)
		if err != nil || parsed < 0 {
			return 0, false
		}
		days, raw = parsed, clock
	}

	parts := strings.Split(raw, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	seconds := 0
	for _, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return 0, false
		}
		seconds = seconds*60 + value
	}
	return time.Duration(days)*24*time.Hour + time.Duration(seconds)*time.Second, true
}

func (r *repository) DeleteTaskSession(ctx context.Context, task *core.Task) error {
	if task == nil || strings.TrimSpace(task.TmuxSession) == "" {
		return nil
	}

	result, err := r.runner.Run(
		ctx,
		"",
		"tmux",
		"kill-session",
		"-t",
		exactSessionTarget(task.TmuxSession),
	)
	if isMissingSessionError(err, result) {
		return nil
	}

	return err
}

// CloseAgentPane kills an agent's pane once it has checked that this client's
// tmux server is the pane's, as pane IDs restart on every server. Like closing
// a pane by hand, it leaves the layout of the panes left in its window to
// tmux, which hands the closed pane's space to a neighbour.
func (r *repository) CloseAgentPane(ctx context.Context, pane core.TmuxPaneRef) error {
	paneID := strings.TrimSpace(pane.ID)
	if paneID == "" {
		return nil
	}

	result, err := r.runner.Run(ctx, "", "tmux", "display-message", "-p", "-t", paneID, "#{socket_path}\t#{pid}")
	if isMissingPaneError(err, result) || isNoTmuxServerError(err, result) {
		return nil
	}
	if err != nil {
		return err
	}
	socketPath, serverPID, _ := strings.Cut(strings.TrimRight(result.Stdout, "\r\n"), "\t")
	if !pane.Server.IsZero() && tmuxServer(socketPath, serverPID) != pane.Server {
		return nil
	}

	result, err = r.runner.Run(ctx, "", "tmux", "kill-pane", "-t", paneID)
	if isMissingPaneError(err, result) {
		return nil
	}
	return err
}

// createSession creates a session with its task and editor windows and
// returns the task window's pane, or a zero pane when tmux did not report it.
func (r *repository) createSession(ctx context.Context, sessionName, workingDir string) (core.TmuxPaneRef, error) {
	sessionName = normalizedSessionName(sessionName)

	result, err := r.runner.Run(
		ctx,
		"",
		"tmux",
		"new-session",
		"-d",
		"-P",
		"-F",
		paneRefFormat,
		"-s",
		sessionName,
		"-n",
		taskWindowName,
		"-c",
		workingDir,
	)
	if err != nil {
		return core.TmuxPaneRef{}, err
	}
	pane, ok := parsePaneRef(result.Stdout)
	if !ok {
		// The task window is known by name, so the launch goes on without the
		// pane; its agent's first hook event places it instead.
		pane = core.TmuxPaneRef{}
	}

	r.sleep(promptSubmitDelay)

	_, err = r.runner.Run(
		ctx,
		"",
		"tmux",
		"new-window",
		"-d",
		"-t",
		exactSessionTarget(sessionName),
		"-n",
		"editor",
		"-c",
		workingDir,
	)
	if err == nil {
		return pane, nil
	}

	_, cleanupErr := r.runner.Run(
		context.WithoutCancel(ctx),
		"",
		"tmux",
		"kill-session",
		"-t",
		exactSessionTarget(sessionName),
	)
	if cleanupErr != nil {
		return core.TmuxPaneRef{}, errors.Join(err, cleanupErr)
	}

	return core.TmuxPaneRef{}, err
}

// cleanupStartedSession kills a session StartTaskSession created but could not
// launch in. It runs even when the caller's context is done.
func (r *repository) cleanupStartedSession(ctx context.Context, sessionName string, cause error) error {
	_, cleanupErr := r.runner.Run(
		context.WithoutCancel(ctx),
		"",
		"tmux",
		"kill-session",
		"-t",
		exactSessionTarget(sessionName),
	)
	if cleanupErr != nil {
		return errors.Join(cause, cleanupErr)
	}

	return cause
}

// sendKeys types command into the target pane's shell and submits it.
func (r *repository) sendKeys(ctx context.Context, target string, command []string) error {
	quoted := make([]string, 0, len(command))
	for _, part := range command {
		quoted = append(quoted, shellWord(part))
	}

	_, err := r.runner.Run(
		ctx,
		"",
		"tmux",
		"send-keys",
		"-t",
		target,
		strings.Join(quoted, " "),
		"C-m",
	)
	return err
}

// shellWord quotes one word of a command for the pane's shell, so the shell
// passes it on as typed. A word of only safe characters stays unquoted, and
// so does one that starts with ~/ followed by only safe characters, which
// keeps a home-relative binary path expanding. Any other word is wrapped in
// single quotes, so a model such as opus[1m] is never globbed, nor $(...)
// substituted. An empty word stays an empty argument. A word that starts
// with = is quoted too, as zsh would replace it with a command's path.
func shellWord(word string) string {
	if word != "" && !strings.HasPrefix(word, "=") &&
		!strings.ContainsFunc(strings.TrimPrefix(word, "~/"), isUnsafeShellRune) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// isUnsafeShellRune reports whether r is outside the characters a word may
// hold unquoted: letters, digits and _@%+=:,./-, the characters Python's shlex
// leaves unquoted. A ~ is not among them: shellWord lets only a leading ~/
// through, as a ~ elsewhere may expand to a user's home, or abort the line
// when there is no such user.
func isUnsafeShellRune(r rune) bool {
	switch {
	case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9':
		return false
	default:
		return !strings.ContainsRune("_@%+=:,./-", r)
	}
}

// shellCommands are the commands of the shells a task window's pane may show
// in the foreground when its agent is not running there.
var shellCommands = map[string]bool{
	"sh":   true,
	"bash": true,
	"zsh":  true,
	"fish": true,
	"dash": true,
	"ksh":  true,
	"tcsh": true,
	"csh":  true,
	"nu":   true,
}

// prefillStep is a step of prefilling an agent that needs the agent in the
// foreground, as the error that refuses the step words it.
type prefillStep struct {
	doing string
	done  string
}

var (
	pastingPrompt    = prefillStep{doing: "pasting", done: "pasted"}
	submittingPrompt = prefillStep{doing: "submitting", done: "submitted"}
)

// ensureAgentInForeground refuses a step of prefilling the agent in the
// target pane while a shell is in its foreground. The ready marker found in
// the pane may be a shell prompt's, as when the agent failed to start, and
// the agent may have exited since it started: input pasted there would not
// reach it, and pressing Enter would run the prompt as a command. Anything
// but a shell counts as the agent, since an agent need not show its own
// name: native Claude Code shows its version.
func (r *repository) ensureAgentInForeground(ctx context.Context, target string, step prefillStep) error {
	result, err := r.runner.Run(ctx, "", "tmux", "display-message", "-p", "-t", target, "#{pane_current_command}")
	if err != nil {
		return fmt.Errorf("check the command in the task window before %s the prompt: %w", step.doing, err)
	}
	command := strings.TrimSpace(result.Stdout)
	if command == "" || r.isShell(command) {
		return fmt.Errorf(
			"the agent is not running in the task window (%q is), so the prompt was not %s",
			command,
			step.done,
		)
	}
	return nil
}

// isShell reports whether a pane's foreground command is a shell: a common
// one or the user's own, either of them as a login shell.
func (r *repository) isShell(command string) bool {
	name := strings.TrimPrefix(filepath.Base(command), "-")
	if shellCommands[name] {
		return true
	}
	if r.getenv == nil {
		return false
	}
	userShell := strings.TrimSpace(r.getenv("SHELL"))
	return userShell != "" && name == strings.TrimPrefix(filepath.Base(userShell), "-")
}

// pressEnter presses Enter in the target pane, submitting the input typed
// there.
func (r *repository) pressEnter(ctx context.Context, target string) error {
	if _, err := r.runner.Run(ctx, "", "tmux", "send-keys", "-t", target, "Enter"); err != nil {
		return fmt.Errorf("submit task input: %w", err)
	}
	return nil
}

func (r *repository) capturePaneContent(ctx context.Context, target string) (string, error) {
	result, err := r.runner.Run(ctx, "", "tmux", "capture-pane", "-t", target, "-p")
	if err != nil {
		return "", err
	}

	return result.Stdout, nil
}

// waitForBracketedPaste waits until the program in the target pane has turned
// on bracketed paste, which an agent does a moment after it starts. Until
// then tmux pastes a buffer raw, and the program reads the input's line
// breaks as Enter: an agent would submit a prompt line by line, and a program
// that never reads its terminal would leave the lines for the shell to run
// once it exits. A program that has not turned it on after a few seconds does
// not take pasted text, and the paste is refused.
//
// A tmux that does not know the flag expands it to nothing: the wait is then
// skipped, and the paste goes ahead as it would without this check.
func (r *repository) waitForBracketedPaste(ctx context.Context, target string) error {
	const (
		pollInterval = 100 * time.Millisecond
		timeout      = 5 * time.Second
	)

	deadline := r.now().Add(timeout)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		result, err := r.runner.Run(ctx, "", "tmux", "display-message", "-p", "-t", target, "#{bracket_paste_flag}")
		if err != nil {
			return fmt.Errorf("check whether the agent's pane takes pasted text: %w", err)
		}
		if flag := strings.TrimSpace(result.Stdout); flag == "1" || flag == "" {
			return nil
		}
		if !r.now().Before(deadline) {
			return errors.New(
				"the program in the agent's pane does not take pasted text (it has not turned on " +
					"bracketed paste), so the prompt was not pasted",
			)
		}

		r.sleep(pollInterval)
	}
}

// prefillBufferName names the tmux buffer that carries prefill input to the
// pane or window name identifies.
func prefillBufferName(name string) string {
	return "rig-prefill-" + name
}

// pasteInput pastes input into the target pane, as one bracketed paste when
// the program there has turned bracketed paste on, so that it takes the
// input's line breaks as text rather than as Enter. It goes through the tmux
// buffer named buffer, which it deletes again.
func (r *repository) pasteInput(ctx context.Context, target, buffer string, input []string) error {
	text := strings.Join(input, " ")

	_, err := r.runner.RunWithStdin(ctx, subprocess.RunWithStdinOptions{
		Cwd:   "",
		Name:  "tmux",
		Args:  []string{"load-buffer", "-b", buffer, "-"},
		Stdin: text,
	})
	if err != nil {
		return fmt.Errorf("load task input into tmux buffer: %w", err)
	}

	_, pasteErr := r.runner.Run(ctx, "", "tmux", "paste-buffer", "-p", "-t", target, "-b", buffer)

	_, deleteErr := r.runner.Run(ctx, "", "tmux", "delete-buffer", "-b", buffer)
	if pasteErr != nil {
		if deleteErr != nil {
			return errors.Join(pasteErr, deleteErr)
		}
		return pasteErr
	}

	return deleteErr
}

// waitForPrompt waits until binary runs in the target pane's foreground and
// the pane shows marker. The marker alone is not enough: a shell prompt can
// show it, as Powerlevel10k's instant prompt shows ❯ while the shell is still
// starting, and input typed into a shell that is starting up may never reach
// the agent.
func (r *repository) waitForPrompt(ctx context.Context, target, binary, marker string) error {
	return r.waitForAgent(ctx, errors.New("timed out waiting for "+marker+" prompt"), func() bool {
		if !r.agentInForeground(ctx, target, binary) {
			return false
		}
		content, err := r.capturePaneContent(ctx, target)
		return err == nil && strings.Contains(content, marker)
	})
}

// waitForCommand waits until binary runs in the target pane's foreground.
// That proves that the agent's command started, not that the agent takes
// input: an agent can run for a long time before it does, as Claude does
// while it asks whether to trust the folder.
func (r *repository) waitForCommand(ctx context.Context, target, binary string) error {
	timedOut := fmt.Errorf("timed out waiting for %s to start", filepath.Base(binary))
	return r.waitForAgent(ctx, timedOut, func() bool {
		return r.agentInForeground(ctx, target, binary)
	})
}

// waitForAgent polls arrived until it reports true, and fails with timedOut
// when it has not after two minutes.
func (r *repository) waitForAgent(ctx context.Context, timedOut error, arrived func() bool) error {
	const (
		pollInterval = 500 * time.Millisecond
		// The wait includes the shell's own startup, which can take tens of
		// seconds on a busy machine.
		timeout = 2 * time.Minute
	)

	deadline := r.now().Add(timeout)
	for r.now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if arrived() {
			return nil
		}

		r.sleep(pollInterval)
	}

	return timedOut
}

// agentInForeground reports whether a process of binary is in the target
// pane's foreground process group, which ps marks with a + in its state. An
// agent run as a script shows its interpreter first and its path second.
func (r *repository) agentInForeground(ctx context.Context, target, binary string) bool {
	tty, err := r.runner.Run(ctx, "", "tmux", "display-message", "-p", "-t", target, "#{pane_tty}")
	if err != nil {
		return false
	}
	result, err := r.runner.Run(ctx, "", "ps", "-o", "stat=,args=", "-t", strings.TrimSpace(tty.Stdout))
	if err != nil {
		return false
	}
	name := filepath.Base(binary)
	for _, line := range strings.Split(result.Stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.Contains(fields[0], "+") {
			continue
		}
		for _, arg := range fields[1:min(len(fields), 3)] {
			if filepath.Base(arg) == name {
				return true
			}
		}
	}
	return false
}

func exactSessionTarget(session string) string {
	return "=" + normalizedSessionName(session)
}

// exactSessionOnlyTarget names the session itself, and never a window or pane.
// Without the colon tmux tries a target as a window of the current session
// first, and reads a dot in the name as a window and pane separator.
func exactSessionOnlyTarget(session string) string {
	return exactSessionTarget(session) + ":"
}

func exactWindowTarget(session, window string) string {
	return "=" + normalizedSessionName(session) + ":" + window
}

func normalizedSessionName(session string) string {
	return strings.ReplaceAll(session, ":", "-")
}

// paneRefFormat reports a pane tmux creates: its ID and its server's
// identity, as paneInventoryFormat reports them.
const paneRefFormat = "#{pane_id}\t#{socket_path}\t#{pid}"

// parsePaneRef parses paneRefFormat output. The server stays zero when tmux
// did not expand its identity, as tmux before 3.2 does not. ok is false when
// the output is not paneRefFormat; the returned pane then has only the pane
// ID the output starts with, if any, so the caller can close its window.
func parsePaneRef(output string) (core.TmuxPaneRef, bool) {
	line, _, _ := strings.Cut(output, "\n")
	fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
	id := strings.TrimSpace(fields[0])
	if !strings.HasPrefix(id, "%") {
		return core.TmuxPaneRef{}, false
	}
	pane := core.TmuxPaneRef{ID: id}
	if len(fields) != 3 {
		return pane, false
	}
	pane.Server = tmuxServer(fields[1], fields[2])
	return pane, true
}

type paneInventoryEntry struct {
	server      core.TmuxServer
	session     string
	window      string
	id          string
	command     string
	pid         string
	windowIndex int
	paneIndex   int
	visible     bool
}

// parsePaneInventory parses paneInventoryFormat output. A line missing its
// session, indexes or pane ID makes the whole inventory incomplete. Windows
// may have empty names, which rename-window accepts, and tmux versions
// without socket_path only leave the server identity unknown.
func parsePaneInventory(output string) ([]paneInventoryEntry, bool) {
	var inventory []paneInventoryEntry
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 13 {
			return nil, false
		}
		session := normalizedSessionName(strings.TrimSpace(fields[2]))
		window := strings.TrimSpace(fields[4])
		id := strings.TrimSpace(fields[6])
		windowIndex, windowIndexErr := strconv.Atoi(strings.TrimSpace(fields[3]))
		paneIndex, paneIndexErr := strconv.Atoi(strings.TrimSpace(fields[5]))
		if session == "" || id == "" || windowIndexErr != nil || paneIndexErr != nil {
			return nil, false
		}
		inventory = append(inventory, paneInventoryEntry{
			server:      tmuxServer(fields[0], fields[1]),
			session:     session,
			window:      window,
			id:          id,
			command:     strings.TrimSpace(fields[7]),
			pid:         strings.TrimSpace(fields[8]),
			windowIndex: windowIndex,
			paneIndex:   paneIndex,
			visible:     paneVisible(fields[9], fields[10], fields[11], fields[12]),
		})
	}
	return inventory, true
}

// paneVisible reports whether an attached client shows a pane: its session
// has a client attached, its window is the session's active one, and the
// window is not zoomed onto another pane.
func paneVisible(sessionAttached, windowActive, windowZoomed, paneActive string) bool {
	clients, _ := strconv.Atoi(strings.TrimSpace(sessionAttached))
	return clients > 0 && strings.TrimSpace(windowActive) == "1" &&
		(strings.TrimSpace(windowZoomed) != "1" || strings.TrimSpace(paneActive) == "1")
}

// tmuxServer returns the identity of the server at socketPath with the given
// PID, or zero unless both are valid.
func tmuxServer(socketPath, pid string) core.TmuxServer {
	socketPath = strings.TrimSpace(socketPath)
	serverPID, err := strconv.Atoi(strings.TrimSpace(pid))
	if socketPath == "" || err != nil || serverPID <= 0 {
		return core.TmuxServer{}
	}
	return core.TmuxServer{SocketPath: socketPath, PID: serverPID}
}

func isMissingSessionError(err error, result subprocess.Result) bool {
	if err == nil {
		return false
	}

	lower := strings.ToLower(commandStderr(err, result))
	return strings.Contains(lower, "can't find session") ||
		strings.Contains(lower, "can't find window") ||
		strings.Contains(lower, "can't find pane")
}

// isMissingPaneError reports whether tmux failed because a pane target no
// longer exists.
// isMissingWindowError reports tmux finding a target's session but not its
// window.
func isMissingWindowError(err error, result subprocess.Result) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(commandStderr(err, result)), "can't find window")
}

func isMissingPaneError(err error, result subprocess.Result) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(commandStderr(err, result)), "can't find pane")
}

// isNoTmuxServerError reports whether tmux failed because no server is
// running, so no Session can exist. tmux says so in two ways: "error connecting
// to <socket> (No such file or directory)" when there is no socket file, as
// after a reboot, and "no server running on <socket>" when a socket file is
// left behind, as after a crash or kill-server. Other connection failures, such
// as Permission denied, are not a missing server. The parenthesised reason is
// strerror text, matched in English: macOS does not localize it, but glibc can
// translate it on Linux, and a translated reason surfaces as an ordinary error.
func isNoTmuxServerError(err error, result subprocess.Result) bool {
	if err == nil {
		return false
	}
	stderr := strings.ToLower(strings.TrimSpace(result.Stderr))
	if stderr == "" {
		var commandErr subprocess.CommandError
		if errors.As(err, &commandErr) {
			stderr = strings.ToLower(strings.TrimSpace(commandErr.Stderr))
		}
	}
	return strings.Contains(stderr, "no server running") ||
		(strings.Contains(stderr, "error connecting to") && strings.Contains(stderr, "(no such file or directory)"))
}

// commandStderr returns a failed tmux command's stderr, from its result or,
// when the runner reported it only there, from its error.
func commandStderr(err error, result subprocess.Result) string {
	if strings.TrimSpace(result.Stderr) != "" {
		return result.Stderr
	}
	var commandErr subprocess.CommandError
	if errors.As(err, &commandErr) {
		return commandErr.Stderr
	}
	return ""
}
