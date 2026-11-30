package tmux

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/BaronBonet/rig/internal/adapters/client/claude"
	"github.com/BaronBonet/rig/internal/core"
	"github.com/BaronBonet/rig/internal/pkg/subprocess"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// trustQuestionScreen is a task window in which Claude asks whether to trust
// the folder: ❯, the marker of Claude's input box, shows beside the selected
// answer and in the shell line the command was typed at.
const trustQuestionScreen = `╭─   ~/f/repo_task   feat/task
╰─❯ claude
────────────────────────────────────────────────────────────────────────────────
 Accessing workspace:
 /tmp/repo-task
 Quick safety check: Is this a project you created or one you trust? (Like your
 own code, a well-known open source project, or work from your team). If not,
 take a moment to review what's in this folder first.
 Claude Code'll be able to read, edit, and execute files here.
 Security guide
 ❯ No, exit
   Yes, I trust this folder
 Enter to confirm · Esc to cancel
`

// shellLineScreen is a task window in which Claude runs but has drawn nothing
// yet: only the shell line its command was typed at shows ❯.
const shellLineScreen = `╭─   ~/f/repo_task   feat/task
╰─❯ claude
`

// readyEventLaunch is the launch of an agent that reports that it takes input
// with a hook event, as Claude's launch spec is, asking for its prompt to be
// submitted.
var readyEventLaunch = core.TaskSessionLaunchSpec{
	Command:        []string{"claude"},
	ReadyHookEvent: core.HookEventSessionStart,
	PrefillInput:   []string{"fix billing retry flow"},
	SubmitPrefill:  true,
}

// expectReadyEventLaunch expects StartTaskSession to start claude in a new
// repo_task session. The runner fails any call that is not expected, such as
// one that types into the session.
func expectReadyEventLaunch(runner *subprocess.MockRunner) []*mock.Call {
	return []*mock.Call{
		expectTmuxRun(runner, subprocess.Result{}, errors.New("no session"),
			"has-session", "-t", "=repo_task:",
		),
		expectTmuxRun(runner, subprocess.Result{Stdout: "%4\t/private/tmp/tmux-501/default\t4722\n"}, nil,
			"new-session", "-d", "-P", "-F", paneRefFormat, "-s", "repo_task", "-n", "task", "-c", "/tmp/repo-task",
		),
		expectTmuxRun(runner, subprocess.Result{}, nil,
			"new-window", "-d", "-t", "=repo_task", "-n", "editor", "-c", "/tmp/repo-task",
		),
		expectTmuxRun(runner, subprocess.Result{}, nil,
			"send-keys", "-t", "=repo_task:task", "claude", "C-m",
		),
	}
}

func startReadyEventLaunch(repo *repository) (core.TmuxPaneRef, error) {
	return repo.StartTaskSession(context.Background(), &core.Task{
		TmuxSession:  "repo_task",
		WorktreePath: "/tmp/repo-task",
	}, readyEventLaunch)
}

// The marker of Claude's input box also shows on screens that take no prompt.
// Typing the prompt there loses it, and Enter there answers the question: on
// the folder trust question it picks "No, exit". So for an agent that reports
// that it takes input with a hook event, as Claude's real launch spec says it
// does, the launch types nothing, whatever the screen shows.
func TestRepositoryStartTaskSession_TypesNothingForAnAgentThatReportsWhenItTakesInput(t *testing.T) {
	for name, screen := range map[string]string{
		"the folder trust question": trustQuestionScreen,
		"only the shell line":       shellLineScreen,
	} {
		t.Run(name, func(t *testing.T) {
			runner := subprocess.NewMockRunner(t)
			repo := New(runner).(*repository)
			repo.now = func() time.Time { return time.Unix(0, 0) }
			var slept []time.Duration
			repo.sleep = func(d time.Duration) { slept = append(slept, d) }
			repo.getenv = func(string) string { return "/bin/zsh" }
			task := &core.Task{
				TmuxSession: "repo_task", WorktreePath: "/tmp/repo-task", Prompt: "fix billing retry flow",
			}
			provider := claude.New(runner, claude.Config{Binary: "claude"}, claude.HookForwardingConfig{})
			launch, err := provider.BuildTaskSessionLaunchSpec(task)
			require.NoError(t, err)
			launch.SubmitPrefill = true
			require.Equal(t, readyEventLaunch, launch)
			mock.InOrder(append(expectReadyEventLaunch(runner),
				expectPaneTTY(runner),
				expectForegroundProcesses(runner, "Ss   -zsh\nS+   claude\n"),
			)...)
			// The screen is not what the launch goes by, should it look.
			runner.On("Run", mock.Anything, "", "tmux", "capture-pane", "-t", "=repo_task:task", "-p").
				Return(subprocess.Result{Stdout: screen}, nil).Maybe()

			pane, err := repo.StartTaskSession(t.Context(), task, launch)

			require.NoError(t, err)
			require.Equal(t, core.TmuxPaneRef{
				Server: core.TmuxServer{SocketPath: "/private/tmp/tmux-501/default", PID: 4722},
				ID:     "%4",
			}, pane)
			runner.AssertNotCalled(t, "RunWithStdin", mock.Anything, mock.Anything)
			runner.AssertNotCalled(t, "Run", mock.Anything, "", "tmux", "send-keys", "-t", "=repo_task:task", "Enter")
			// It does not wait for the input to settle either: it types none.
			require.Equal(t, []time.Duration{promptSubmitDelay}, slept)
		})
	}
}

// The launch still waits for the agent's command to start, which a shell that
// is starting up delays.
func TestRepositoryStartTaskSession_WaitsForTheCommandOfAnAgentThatReportsWhenItTakesInput(t *testing.T) {
	runner := subprocess.NewMockRunner(t)
	repo := New(runner).(*repository)
	repo.now = func() time.Time { return time.Unix(0, 0) }
	var slept []time.Duration
	repo.sleep = func(d time.Duration) { slept = append(slept, d) }
	mock.InOrder(append(expectReadyEventLaunch(runner),
		expectPaneTTY(runner),
		expectForegroundProcesses(runner, "Ss+  -zsh\n"),
		expectPaneTTY(runner),
		expectForegroundProcesses(runner, "Ss   -zsh\nS+   claude\n"),
	)...)

	pane, err := startReadyEventLaunch(repo)

	require.NoError(t, err)
	require.Equal(t, "%4", pane.ID)
	require.Equal(t, []time.Duration{promptSubmitDelay, 500 * time.Millisecond}, slept)
}

// A command that never starts, as when the binary is missing, fails the launch
// and leaves no Session behind.
func TestRepositoryStartTaskSession_FailsWhenTheCommandOfSuchAnAgentNeverStarts(t *testing.T) {
	runner := subprocess.NewMockRunner(t)
	repo := New(runner).(*repository)
	now := time.Unix(0, 0)
	repo.now = func() time.Time { return now }
	repo.sleep = func(d time.Duration) { now = now.Add(d) }
	mock.InOrder(expectReadyEventLaunch(runner)...)
	runner.On("Run", mock.Anything, "", "tmux", "display-message", "-p", "-t", "=repo_task:task", "#{pane_tty}").
		Return(subprocess.Result{Stdout: "/dev/ttys004\n"}, nil)
	runner.On("Run", mock.Anything, "", "ps", "-o", "stat=,args=", "-t", "/dev/ttys004").
		Return(subprocess.Result{Stdout: "Ss+  -zsh\n"}, nil)
	expectTmuxRun(runner, subprocess.Result{}, nil, "kill-session", "-t", "=repo_task")

	pane, err := startReadyEventLaunch(repo)

	require.EqualError(t, err, "timed out waiting for claude to start")
	require.Zero(t, pane)
	// The wait is the one a marker launch has: two minutes.
	require.Equal(t, time.Unix(0, 0).Add(promptSubmitDelay+2*time.Minute), now)
}

// Without input to type, as when a Reconnect launches such an agent, the
// launch returns once the command is typed. It does not wait for the command
// to run, so a command that never starts leaves the Session for its user to
// look at.
func TestRepositoryStartTaskSession_DoesNotWaitForTheCommandOfSuchAnAgentWithoutInput(t *testing.T) {
	runner := subprocess.NewMockRunner(t)
	repo := New(runner).(*repository)
	repo.now = func() time.Time { return time.Unix(0, 0) }
	var slept []time.Duration
	repo.sleep = func(d time.Duration) { slept = append(slept, d) }
	// The runner fails any other call, such as one that looks for the command.
	mock.InOrder(expectReadyEventLaunch(runner)...)
	launch := readyEventLaunch
	launch.PrefillInput = nil

	pane, err := repo.StartTaskSession(t.Context(), &core.Task{
		TmuxSession:  "repo_task",
		WorktreePath: "/tmp/repo-task",
	}, launch)

	require.NoError(t, err)
	require.Equal(t, "%4", pane.ID)
	require.Equal(t, []time.Duration{promptSubmitDelay}, slept)
}

// prefillTestRepository returns a repository whose user's shell is zsh and
// whose clock only moves when it sleeps, and what it slept.
func prefillTestRepository(t *testing.T) (*repository, *subprocess.MockRunner, *[]time.Duration) {
	t.Helper()
	runner := subprocess.NewMockRunner(t)
	repo := New(runner).(*repository)
	repo.getenv = func(string) string { return "/bin/zsh" }
	now := time.Unix(0, 0)
	repo.now = func() time.Time { return now }
	slept := &[]time.Duration{}
	repo.sleep = func(d time.Duration) {
		*slept = append(*slept, d)
		now = now.Add(d)
	}
	return repo, runner, slept
}

// bracketedPastePoll is how long PrefillAgentPane sleeps between two looks at
// whether the pane's program has turned on bracketed paste.
const bracketedPastePoll = 100 * time.Millisecond

// expectBracketedPaste expects one look at whether the program in pane %7 has
// turned on bracketed paste, reporting flag as tmux prints it.
func expectBracketedPaste(runner *subprocess.MockRunner, flag string) *mock.Call {
	return expectTmuxRun(runner, subprocess.Result{Stdout: flag + "\n"}, nil,
		"display-message", "-p", "-t", "%7", "#{bracket_paste_flag}",
	)
}

// expectPaneForeground expects the check of what runs in the foreground of
// pane %7, reporting command.
func expectPaneForeground(runner *subprocess.MockRunner, command string) *mock.Call {
	return expectTmuxRun(runner, subprocess.Result{Stdout: command + "\n"}, nil,
		"display-message", "-p", "-t", "%7", "#{pane_current_command}",
	)
}

// expectPaste expects "fix billing retry flow" to be pasted into pane %7.
func expectPaste(runner *subprocess.MockRunner) []*mock.Call {
	return []*mock.Call{
		expectTmuxRunWithStdin(runner, subprocess.RunWithStdinOptions{
			Cwd:   "",
			Name:  "tmux",
			Args:  []string{"load-buffer", "-b", "rig-prefill-pane-7", "-"},
			Stdin: "fix billing retry flow",
		}, subprocess.Result{}, nil),
		expectTmuxRun(runner, subprocess.Result{}, nil,
			"paste-buffer", "-p", "-t", "%7", "-b", "rig-prefill-pane-7",
		),
		expectTmuxRun(runner, subprocess.Result{}, nil,
			"delete-buffer", "-b", "rig-prefill-pane-7",
		),
	}
}

// expectPaneCheckedAndPasted expects PrefillAgentPane to find pane %7 on its
// server, with bracketed paste on and an agent in its foreground, and to
// paste "fix billing retry flow" into it.
func expectPaneCheckedAndPasted(runner *subprocess.MockRunner) []*mock.Call {
	return append([]*mock.Call{
		expectClientServer(runner, attachTestPane.Server),
		expectBracketedPaste(runner, "1"),
		// Native Claude Code shows its version as its command.
		expectPaneForeground(runner, "2.1.332"),
	}, expectPaste(runner)...)
}

var prefillInput = []string{"fix billing retry flow"}

func TestRepositoryPrefillAgentPane_PastesIntoThePaneWithoutSubmitting(t *testing.T) {
	repo, runner, slept := prefillTestRepository(t)
	mock.InOrder(expectPaneCheckedAndPasted(runner)...)

	err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, false)

	require.NoError(t, err)
	runner.AssertNotCalled(t, "Run", mock.Anything, "", "tmux", "send-keys", "-t", "%7", "Enter")
	require.Equal(t, []time.Duration{promptInputSettleDelay}, *slept)
}

func TestRepositoryPrefillAgentPane_PressesEnterOnceAfterThePasteWhenAskedToSubmit(t *testing.T) {
	repo, runner, slept := prefillTestRepository(t)
	mock.InOrder(append(expectPaneCheckedAndPasted(runner),
		expectPaneForeground(runner, "2.1.332"),
		expectTmuxRun(runner, subprocess.Result{}, nil, "send-keys", "-t", "%7", "Enter"),
	)...)

	err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

	require.NoError(t, err)
	runner.AssertNumberOfCalls(t, "RunWithStdin", 1)
	// The paste settles before Enter, so the agent reads Enter as a submit.
	require.Equal(t, []time.Duration{promptInputSettleDelay, prefillSubmitDelay}, *slept)
}

// Claude turns on bracketed paste a moment after it reports that it started.
// A paste before that is not bracketed: tmux sends the text raw, and the
// agent reads its line breaks as Enter.
func TestRepositoryPrefillAgentPane_PastesOnlyOnceTheAgentHasTurnedOnBracketedPaste(t *testing.T) {
	repo, runner, slept := prefillTestRepository(t)
	mock.InOrder(append([]*mock.Call{
		expectClientServer(runner, attachTestPane.Server),
		expectBracketedPaste(runner, "0"),
		expectBracketedPaste(runner, "0"),
		expectBracketedPaste(runner, "1"),
		expectPaneForeground(runner, "2.1.332"),
	}, expectPaste(runner)...)...)

	err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, false)

	require.NoError(t, err)
	runner.AssertNumberOfCalls(t, "RunWithStdin", 1)
	require.Equal(t, []time.Duration{promptInputSettleDelay, bracketedPastePoll, bracketedPastePoll}, *slept)
}

// A program that never turns on bracketed paste, as a claude -p someone runs
// in the pane, does not take pasted text: a prompt's lines would be left on
// the terminal for the shell to run once the program exits.
func TestRepositoryPrefillAgentPane_TypesNothingIntoAProgramThatNeverTurnsOnBracketedPaste(t *testing.T) {
	repo, runner, slept := prefillTestRepository(t)
	expectClientServer(runner, attachTestPane.Server)
	runner.On("Run", mock.Anything, "", "tmux", "display-message", "-p", "-t", "%7", "#{bracket_paste_flag}").
		Return(subprocess.Result{Stdout: "0\n"}, nil)

	err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

	require.EqualError(t, err, "the program in the agent's pane does not take pasted text "+
		"(it has not turned on bracketed paste), so the prompt was not pasted")
	runner.AssertNotCalled(t, "RunWithStdin", mock.Anything, mock.Anything)
	runner.AssertNotCalled(t, "Run", mock.Anything, "", "tmux", "send-keys", "-t", "%7", "Enter")
	// It looked for five seconds, every tenth of a second, before giving up.
	var waited time.Duration
	for _, nap := range (*slept)[1:] {
		require.Equal(t, bracketedPastePoll, nap)
		waited += nap
	}
	require.Equal(t, 5*time.Second, waited)
}

// A tmux that does not know the flag prints nothing for it, and the paste
// goes ahead as it would without the check.
func TestRepositoryPrefillAgentPane_PastesWhenTmuxCannotSayWhetherBracketedPasteIsOn(t *testing.T) {
	repo, runner, slept := prefillTestRepository(t)
	mock.InOrder(append([]*mock.Call{
		expectClientServer(runner, attachTestPane.Server),
		expectBracketedPaste(runner, ""),
		expectPaneForeground(runner, "2.1.332"),
	}, expectPaste(runner)...)...)

	err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, false)

	require.NoError(t, err)
	require.Equal(t, []time.Duration{promptInputSettleDelay}, *slept)
}

func TestRepositoryPrefillAgentPane_TakesAPaneWithNoRecordedServerToBeOnTheClientsServer(t *testing.T) {
	repo, runner, _ := prefillTestRepository(t)
	mock.InOrder(expectPaneCheckedAndPasted(runner)...)

	require.NoError(t, repo.PrefillAgentPane(context.Background(), core.TmuxPaneRef{ID: "%7"}, prefillInput, false))
}

// Pane IDs restart on every tmux server, so on another server %7 is another
// pane, which may run anything.
func TestRepositoryPrefillAgentPane_TypesNothingIntoAPaneIDOfAnotherServer(t *testing.T) {
	repo, runner, slept := prefillTestRepository(t)
	expectClientServer(runner, core.TmuxServer{SocketPath: "/private/tmp/tmux-501/other", PID: 9001})

	err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

	require.EqualError(t, err, "the agent's pane %7 is on another tmux server than the one rig reaches")
	require.Empty(t, *slept)
}

// tmux answers display-message for a pane that has closed without an error:
// it still names its server, and prints nothing for what is in the pane. With
// no command in its foreground, the pane takes no prompt.
func TestRepositoryPrefillAgentPane_TypesNothingIntoAPaneThatIsGone(t *testing.T) {
	repo, runner, _ := prefillTestRepository(t)
	mock.InOrder(
		expectClientServer(runner, attachTestPane.Server),
		expectBracketedPaste(runner, ""),
		expectPaneForeground(runner, ""),
	)

	err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

	require.EqualError(t, err,
		`the agent is not running in the task window ("" is), so the prompt was not pasted`)
	runner.AssertNotCalled(t, "RunWithStdin", mock.Anything, mock.Anything)
	runner.AssertNotCalled(t, "Run", mock.Anything, "", "tmux", "send-keys", "-t", "%7", "Enter")
}

// A check tmux cannot answer, as when its server has stopped, fails the
// prefill with tmux's own error, and nothing is typed.
func TestRepositoryPrefillAgentPane_ReturnsTheErrorOfACheckTmuxCannotAnswer(t *testing.T) {
	const noServer = "no server running on /private/tmp/tmux-501/default"

	t.Run("which server the pane is on", func(t *testing.T) {
		repo, runner, _ := prefillTestRepository(t)
		expectTmuxFailure(runner, noServer, "display-message", "-p", "-t", "%7", "#{socket_path}\t#{pid}")

		err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

		require.ErrorContains(t, err, "find the agent's pane %7: ")
		require.ErrorContains(t, err, noServer)
	})

	t.Run("whether bracketed paste is on", func(t *testing.T) {
		repo, runner, _ := prefillTestRepository(t)
		mock.InOrder(
			expectClientServer(runner, attachTestPane.Server),
			expectTmuxFailure(runner, noServer, "display-message", "-p", "-t", "%7", "#{bracket_paste_flag}"),
		)

		err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

		require.ErrorContains(t, err, "check whether the agent's pane takes pasted text: ")
		require.ErrorContains(t, err, noServer)
		runner.AssertNotCalled(t, "RunWithStdin", mock.Anything, mock.Anything)
	})
}

func TestRepositoryPrefillAgentPane_FailsWithoutAPane(t *testing.T) {
	repo, _, _ := prefillTestRepository(t)

	err := repo.PrefillAgentPane(
		context.Background(), core.TmuxPaneRef{Server: attachTestPane.Server}, prefillInput, true,
	)

	require.EqualError(t, err, "tmux did not report the pane the agent runs in")
}

// A shell in the pane's foreground means the agent has exited: a prompt pasted
// there would sit at the shell's prompt, and Enter would run it as a command.
func TestRepositoryPrefillAgentPane_TypesNothingIntoAShell(t *testing.T) {
	for _, shell := range []string{"zsh", "-zsh", "bash"} {
		t.Run(shell, func(t *testing.T) {
			repo, runner, _ := prefillTestRepository(t)
			mock.InOrder(
				expectClientServer(runner, attachTestPane.Server),
				// A shell's line editor turns on bracketed paste too.
				expectBracketedPaste(runner, "1"),
				expectPaneForeground(runner, shell),
			)

			err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

			require.EqualError(t, err, fmt.Sprintf(
				"the agent is not running in the task window (%q is), so the prompt was not pasted",
				shell,
			))
			runner.AssertNotCalled(t, "RunWithStdin", mock.Anything, mock.Anything)
		})
	}
}

// The agent may exit between the paste and Enter.
func TestRepositoryPrefillAgentPane_DoesNotPressEnterInAShell(t *testing.T) {
	repo, runner, _ := prefillTestRepository(t)
	mock.InOrder(append(expectPaneCheckedAndPasted(runner),
		expectPaneForeground(runner, "zsh"),
	)...)

	err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

	require.EqualError(t, err,
		`the agent is not running in the task window ("zsh" is), so the prompt was not submitted`)
	runner.AssertNotCalled(t, "Run", mock.Anything, "", "tmux", "send-keys", "-t", "%7", "Enter")
}

// A paste or an Enter that fails is reported, and the pane and its Session
// are left as they are: the agent runs there.
func TestRepositoryPrefillAgentPane_ReportsWhatFailsAndClosesNothing(t *testing.T) {
	t.Run("the paste", func(t *testing.T) {
		repo, runner, _ := prefillTestRepository(t)
		mock.InOrder(
			expectClientServer(runner, attachTestPane.Server),
			expectBracketedPaste(runner, "1"),
			expectPaneForeground(runner, "2.1.332"),
			expectTmuxRunWithStdin(runner, subprocess.RunWithStdinOptions{
				Cwd:   "",
				Name:  "tmux",
				Args:  []string{"load-buffer", "-b", "rig-prefill-pane-7", "-"},
				Stdin: "fix billing retry flow",
			}, subprocess.Result{}, errors.New("load-buffer failed")),
		)

		err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

		require.EqualError(t, err, "load task input into tmux buffer: load-buffer failed")
	})

	t.Run("enter", func(t *testing.T) {
		repo, runner, _ := prefillTestRepository(t)
		mock.InOrder(append(expectPaneCheckedAndPasted(runner),
			expectPaneForeground(runner, "2.1.332"),
			expectTmuxRun(runner, subprocess.Result{}, errors.New("send-keys failed"),
				"send-keys", "-t", "%7", "Enter"),
		)...)

		err := repo.PrefillAgentPane(context.Background(), attachTestPane, prefillInput, true)

		require.EqualError(t, err, "submit task input: send-keys failed")
		runner.AssertNumberOfCalls(t, "RunWithStdin", 1)
	})
}
