package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/BaronBonet/rig/internal/adapters/client/git"
	"github.com/BaronBonet/rig/internal/adapters/client/github"
	"github.com/BaronBonet/rig/internal/adapters/client/tmux"
	"github.com/BaronBonet/rig/internal/adapters/handler/cli"
	"github.com/BaronBonet/rig/internal/adapters/handler/tui"
	"github.com/BaronBonet/rig/internal/adapters/repository/sqlite"
	"github.com/BaronBonet/rig/internal/adapters/repository/userconfig"
	"github.com/BaronBonet/rig/internal/adapters/taskdaemon"
	"github.com/BaronBonet/rig/internal/composition/providerregistry"
	"github.com/BaronBonet/rig/internal/core"
	"github.com/BaronBonet/rig/internal/infrastructure"
	"github.com/BaronBonet/rig/internal/pkg/subprocess"

	repositoryworkspace "github.com/BaronBonet/rig/internal/adapters/repository/workspace"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const (
	// The task daemon is a re-executed child of the same rig binary. The
	// client invocation sets this env var on the spawned child so execute()
	// can choose daemon serving instead of the normal TUI flow.
	daemonModeEnvKey   = "RIG_MODE"
	daemonModeEnvValue = "task-daemon"

	// codexSandboxEnvKey is set for commands Codex runs in its sandbox, which
	// cannot reach the daemon's socket.
	codexSandboxEnvKey = "CODEX_SANDBOX"

	// installScriptURL is the installer the README documents; rig update
	// re-runs it so installing and updating share one download and checksum path.
	installScriptURL = "https://raw.githubusercontent.com/BaronBonet/rig/main/scripts/install.sh"
)

// errInCodexSandbox is why the CLI commands refuse to run in the Codex
// sandbox: they would fail to reach the daemon and start a sandboxed one.
var errInCodexSandbox = errors.New(
	"rig must run outside the Codex sandbox: rerun the command with escalated permissions",
)

var version = "dev"

func main() {
	if err := executeWithArgs(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func executeWithArgs(args []string, stdout io.Writer, stderr io.Writer) error {
	cmd := newRootCommand(newProductionCommandRuntime(stdout, stderr))
	cmd.SetArgs(args)
	return cmd.Execute()
}

func newProductionCommandRuntime(stdout io.Writer, stderr io.Writer) commandRuntime {
	return commandRuntime{
		stdout:          stdout,
		stderr:          stderr,
		stdin:           os.Stdin,
		version:         version,
		taskFrontend:    newCLITaskFrontend,
		getwd:           os.Getwd,
		stdinIsTerminal: func() bool { return term.IsTerminal(int(os.Stdin.Fd())) },
		runTUI: func() error {
			return runTUI(stdout)
		},
		runSetup: func() error {
			return runProviderSetup(stdout)
		},
		runDoctor: func() error {
			cfg, err := infrastructure.LoadConfig()
			if err != nil {
				return err
			}

			return runDoctor(stdout, cfg)
		},
		runUpdate: func() error {
			return runUpdate(stdout, stderr)
		},
		runDaemonStart: func() error {
			return runDaemonLifecycleCommand(
				stdout,
				"running",
				func(ctx context.Context, daemon core.TaskDaemon) error {
					return daemon.EnsureRunning(ctx)
				},
			)
		},
		runDaemonStop: func() error {
			return runDaemonLifecycleCommand(
				stdout,
				"stopped",
				func(ctx context.Context, daemon core.TaskDaemon) error {
					return daemon.Stop(ctx)
				},
			)
		},
		runDaemonRestart: func() error {
			return runDaemonLifecycleCommand(
				stdout,
				"restarted",
				func(ctx context.Context, daemon core.TaskDaemon) error {
					return daemon.Restart(ctx)
				},
			)
		},
		runDaemonStatus: func() error {
			if stdout == nil {
				stdout = os.Stdout
			}

			cfg, err := infrastructure.LoadConfig()
			if err != nil {
				return err
			}
			daemon, err := newClientTaskDaemon(cfg)
			if err != nil {
				return err
			}

			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()

			status, err := daemon.Status(ctx)
			if err != nil {
				return err
			}
			renderDaemonStatus(stdout, status)
			return nil
		},
	}
}

type commandRuntime struct {
	stdout  io.Writer
	stderr  io.Writer
	stdin   io.Reader
	version string

	// taskFrontend returns the ready task frontend the CLI commands use.
	taskFrontend    func(ctx context.Context) (core.TaskFrontend, error)
	getwd           func() (string, error)
	stdinIsTerminal func() bool

	runTUI           func() error
	runSetup         func() error
	runDoctor        func() error
	runUpdate        func() error
	runDaemonStart   func() error
	runDaemonStop    func() error
	runDaemonRestart func() error
	runDaemonStatus  func() error
}

func newRootCommand(runtime commandRuntime) *cobra.Command {
	if runtime.stdout == nil {
		runtime.stdout = os.Stdout
	}
	if runtime.stderr == nil {
		runtime.stderr = os.Stderr
	}

	root := &cobra.Command{
		Use:           "rig",
		Short:         "Manage AI-assisted coding tasks",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       runtime.version,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCommand(runtime.runTUI)
		},
	}
	root.SetOut(runtime.stdout)
	root.SetErr(runtime.stderr)
	root.SetVersionTemplate("{{.Version}}\n")

	root.AddCommand(newSetupCommand(runtime))
	root.AddCommand(newDoctorCommand(runtime))
	root.AddCommand(newUpdateCommand(runtime))
	root.AddCommand(newDaemonCommand(runtime))
	cliDeps := cli.Dependencies{
		Frontend:        runtime.taskFrontend,
		Stdin:           runtime.stdin,
		Stdout:          runtime.stdout,
		Stderr:          runtime.stderr,
		Getwd:           runtime.getwd,
		StdinIsTerminal: runtime.stdinIsTerminal,
	}
	root.AddCommand(cli.NewTaskCommand(cliDeps))
	root.AddCommand(cli.NewRepoCommand(cliDeps))

	return root
}

func newSetupCommand(runtime commandRuntime) *cobra.Command {
	return &cobra.Command{
		Use:   "setup",
		Short: "Configure the AI coding providers and repo directories rig uses",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCommand(runtime.runSetup)
		},
	}
}

func newDoctorCommand(runtime commandRuntime) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check the local rig environment",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCommand(runtime.runDoctor)
		},
	}
}

func newUpdateCommand(runtime commandRuntime) *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Install the latest rig release over this binary",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCommand(runtime.runUpdate)
		},
	}
}

func newDaemonCommand(runtime commandRuntime) *cobra.Command {
	daemon := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the rig task daemon",
		// A command group prints its help, and an unknown subcommand is an
		// error rather than help that exits successfully.
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	daemon.AddCommand(&cobra.Command{
		Use:   "start",
		Short: "Start the task daemon",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCommand(runtime.runDaemonStart)
		},
	})
	daemon.AddCommand(&cobra.Command{
		Use:   "stop",
		Short: "Stop the task daemon",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCommand(runtime.runDaemonStop)
		},
	})
	daemon.AddCommand(&cobra.Command{
		Use:   "restart",
		Short: "Restart the task daemon",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCommand(runtime.runDaemonRestart)
		},
	})
	daemon.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show task daemon status",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCommand(runtime.runDaemonStatus)
		},
	})

	return daemon
}

func runCommand(run func() error) error {
	if run == nil {
		return fmt.Errorf("command not configured")
	}

	return run()
}

// runUpdate re-runs the release installer into the running binary's directory,
// so it replaces this rig instead of installing a second copy. The next rig run
// replaces a daemon still on the old build.
func runUpdate(stdout io.Writer, stderr io.Writer) error {
	execPath, err := os.Executable()
	if err != nil {
		return err
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Download the script before running it, so a failed download fails the
	// update instead of piping nothing into sh.
	cmd := exec.CommandContext(
		ctx, "sh", "-c", `script="$(curl -fsSL "$1")" && printf '%s\n' "$script" | sh`, "sh", installScriptURL,
	)
	cmd.Env = append(os.Environ(), "BIN_DIR="+filepath.Dir(execPath))
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("update rig: %w", err)
	}
	return nil
}

func runDaemonLifecycleCommand(
	stdout io.Writer,
	result string,
	run func(context.Context, core.TaskDaemon) error,
) error {
	if stdout == nil {
		stdout = os.Stdout
	}

	cfg, err := infrastructure.LoadConfig()
	if err != nil {
		return err
	}
	daemon, err := newClientTaskDaemon(cfg)
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, daemon); err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "Task daemon %s\n", result)
	return err
}

func runTUI(stdout io.Writer) error {
	cfg, err := infrastructure.LoadConfig()
	if err != nil {
		return err
	}

	displayVersion := taskdaemon.FrontendBuildVersion()
	execPath, err := os.Executable()
	if err != nil {
		return err
	}
	daemonBuildIdentity, err := taskDaemonBuildIdentity(execPath, version)
	if err != nil {
		return err
	}
	taskdaemon.SetFrontendBuildVersion(daemonBuildIdentity)

	sourceRoot, err := os.Getwd()
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// The daemon is not a separate executable. EnsureRunning re-execs this same
	// binary with RIG_MODE=task-daemon, and that child process takes this path.
	if os.Getenv(daemonModeEnvKey) == daemonModeEnvValue {
		// The mode is for this process alone. A tmux server the daemon starts
		// would otherwise hand it to every pane, where rig would then serve
		// as a second daemon instead of opening the TUI.
		if err := os.Unsetenv(daemonModeEnvKey); err != nil {
			return err
		}
		return serveTaskDaemon(ctx, cfg, cancel)
	}

	adapter, err := newClientTaskDaemon(cfg)
	if err != nil {
		return err
	}
	if err := adapter.EnsureRunning(ctx); err != nil {
		return err
	}

	frontend := adapter.Frontend()
	if frontend == nil {
		return fmt.Errorf("task frontend not configured")
	}

	if stdout == nil {
		stdout = os.Stdout
	}
	// A tmux display-popup sets TMUX but runs its command outside any pane.
	inPopup := os.Getenv("TMUX") != "" && os.Getenv("TMUX_PANE") == ""
	program := tui.NewProgram(
		frontend,
		sourceRoot,
		displayVersion,
		inPopup,
		tea.WithInput(os.Stdin),
		tea.WithOutput(stdout),
	)
	_, err = program.Run()
	return err
}

// newCLITaskFrontend returns the daemon-backed task frontend the CLI commands
// use, starting the daemon first when it is not running. Unlike runTUI it
// never serves the daemon or launches the TUI.
func newCLITaskFrontend(ctx context.Context) (core.TaskFrontend, error) {
	if os.Getenv(codexSandboxEnvKey) != "" {
		return nil, errInCodexSandbox
	}
	cfg, err := infrastructure.LoadConfig()
	if err != nil {
		return nil, err
	}
	adapter, err := newClientTaskDaemon(cfg)
	if err != nil {
		return nil, err
	}
	if err := adapter.EnsureRunning(ctx); err != nil {
		return nil, err
	}

	return adapter.Frontend(), nil
}

func runProviderSetup(stdout io.Writer) error {
	cfg, err := infrastructure.LoadConfig()
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	adapter, err := newClientTaskDaemon(cfg)
	if err != nil {
		return err
	}
	if err := adapter.EnsureRunning(ctx); err != nil {
		return err
	}

	frontend := adapter.Frontend()
	if frontend == nil {
		return fmt.Errorf("task frontend not configured")
	}

	if stdout == nil {
		stdout = os.Stdout
	}
	// The working directory only lets setup suggest a repo directory, so
	// setup runs without one when it cannot be read.
	launchCwd, _ := os.Getwd()
	program := tui.NewSetupProgram(
		frontend,
		launchCwd,
		taskdaemon.FrontendBuildVersion(),
		tea.WithInput(os.Stdin),
		tea.WithOutput(stdout),
	)
	_, err = program.Run()
	return err
}

func newClientTaskDaemon(cfg *infrastructure.ApplicationConfig) (core.TaskDaemon, error) {
	execPath, err := os.Executable()
	if err != nil {
		return nil, err
	}
	daemonBuildIdentity, err := taskDaemonBuildIdentity(execPath, version)
	if err != nil {
		return nil, err
	}
	taskdaemon.SetFrontendBuildVersion(daemonBuildIdentity)

	return taskdaemon.New(taskdaemon.Config{
		SocketPath:     cfg.Daemon.SocketPath,
		HookListenAddr: cfg.Daemon.HookListenAddr,
		ExecPath:       execPath,
		Env: []string{
			// Passed to the re-executed child so it serves the daemon instead of
			// recursively trying to ensure another daemon and launch the TUI.
			daemonModeEnvKey + "=" + daemonModeEnvValue,
		},
	}), nil
}

func renderDaemonStatus(stdout io.Writer, status *core.TaskDaemonStatus) {
	if stdout == nil {
		stdout = os.Stdout
	}
	if status == nil {
		fmt.Fprintln(stdout, "Task daemon: unknown")
		return
	}

	fmt.Fprintf(stdout, "Socket: %s\n", status.SocketPath)
	switch {
	case status.Compatible:
		fmt.Fprintln(stdout, "Task daemon: running")
		fmt.Fprintln(stdout, "Health: ok")
		fmt.Fprintln(stdout, "Compatibility: ok")
	case status.Healthy:
		fmt.Fprintln(stdout, "Task daemon: running")
		fmt.Fprintln(stdout, "Health: ok")
		fmt.Fprintln(stdout, "Compatibility: mismatch")
	case status.Running:
		fmt.Fprintln(stdout, "Task daemon: running")
		fmt.Fprintln(stdout, "Health: failed")
	default:
		fmt.Fprintln(stdout, "Task daemon: stopped")
	}

	if status.Error != "" {
		fmt.Fprintf(stdout, "Error: %s\n", status.Error)
	}
}

func runDoctor(stdout io.Writer, cfg *infrastructure.ApplicationConfig) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	if cfg == nil {
		return fmt.Errorf("application config not configured")
	}
	service := newDoctorService(cfg)

	fmt.Fprintln(stdout, "Rig doctor")
	if cfg.Provider != "" {
		fmt.Fprintf(stdout, "Provider override (RIG_PROVIDER): %s\n", cfg.Provider)
	}
	fmt.Fprintf(stdout, "User config: %s\n", userConfigPathForDisplay(cfg))
	fmt.Fprintf(stdout, "SQLite: %s\n", cfg.SQLite.Path)
	fmt.Fprintf(stdout, "Daemon socket: %s\n\n", cfg.Daemon.SocketPath)

	checks, err := service.HealthCheck(context.Background())
	renderHealthChecks(stdout, checks)

	return err
}

func newDoctorService(cfg *infrastructure.ApplicationConfig) core.HealthChecker {
	runner := subprocess.ExecRunner{}
	providers := providerregistry.NewProviderClients(providerregistry.Dependencies{
		Runner:         runner,
		Codex:          cfg.Codex,
		Claude:         cfg.Claude,
		HookListenAddr: cfg.Daemon.HookListenAddr,
	})

	return core.NewTaskService(core.TaskServiceDependencies{
		Tasks:        sqlite.NewHealthCheckRepository(cfg.SQLite),
		GitWorktree:  git.New(runner),
		TmuxSession:  tmux.New(runner),
		PullRequests: github.New(runner),
		Providers:    providers,
		UserConfig:   userconfig.New(cfg.UserConfig, cfg.Provider),
	})
}

func userConfigPathForDisplay(cfg *infrastructure.ApplicationConfig) string {
	if path := cfg.UserConfig.Path; path != "" {
		return path
	}
	return userconfig.DefaultConfigPath()
}

func renderHealthChecks(stdout io.Writer, checks []core.HealthCheck) {
	for _, check := range checks {
		switch {
		case check.Err == nil:
			fmt.Fprintf(stdout, "OK   %-6s\n", check.Name)
		case check.Required:
			fmt.Fprintf(stdout, "FAIL %-6s %s\n", check.Name, check.Err)
		default:
			fmt.Fprintf(stdout, "WARN %-6s %s\n", check.Name, check.Err)
		}
	}
}

func taskDaemonBuildIdentity(execPath string, version string) (string, error) {
	if version != "" && version != "dev" {
		return version, nil
	}

	info, err := os.Stat(execPath)
	if err != nil {
		return "", fmt.Errorf("stat task daemon executable: %w", err)
	}

	return fmt.Sprintf("dev:%s:%d:%d", execPath, info.Size(), info.ModTime().UnixNano()), nil
}

func serveTaskDaemon(
	ctx context.Context,
	cfg *infrastructure.ApplicationConfig,
	stop func(),
) error {
	if cfg == nil {
		return fmt.Errorf("application config not configured")
	}

	taskRepo, err := sqlite.New(cfg.SQLite)
	if err != nil {
		return err
	}

	runner := subprocess.ExecRunner{}
	// The hook secret persists across daemon restarts so forwarder scripts
	// written by earlier daemons keep authenticating.
	hookSecret, err := providerregistry.LoadOrCreateHookSecret(
		filepath.Join(filepath.Dir(cfg.Daemon.SocketPath), "hook-secret"),
	)
	if err != nil {
		return err
	}

	providers := providerregistry.NewProviderClients(providerregistry.Dependencies{
		Runner:         runner,
		Codex:          cfg.Codex,
		Claude:         cfg.Claude,
		HookListenAddr: cfg.Daemon.HookListenAddr,
		HookSecret:     hookSecret,
	})

	userConfig := userconfig.New(cfg.UserConfig, cfg.Provider)
	// The TUI refreshes every task's pull requests on a timer, so the daemon
	// caches what gh tells it for a while rather than asking gh every time.
	pullRequests := github.NewPullRequestCache(github.New(runner))
	service := core.NewTaskService(core.TaskServiceDependencies{
		Tasks:                taskRepo,
		GitWorktree:          git.New(runner),
		TmuxSession:          tmux.New(runner),
		PullRequests:         pullRequests,
		Providers:            providers,
		Workspace:            repositoryworkspace.New(),
		EnableWorkspaceSetup: true,
		UserConfig:           userConfig,
		ReportWarning: func(err error) {
			fmt.Fprintln(os.Stderr, err)
		},
	})

	for _, refreshErr := range providerregistry.RefreshProviderEnvironments(ctx, providers, userConfig) {
		fmt.Fprintln(os.Stderr, refreshErr)
	}
	for _, refreshErr := range service.RefreshTaskWorkspaceHooks(ctx) {
		fmt.Fprintln(os.Stderr, refreshErr)
	}

	adapter := taskdaemon.New(cfg.Daemon)
	// A creation is unfinished only when no daemon runs it, so they are failed
	// once this daemon is the only one: a daemon started beside a live one
	// would fail the creations the live one is running.
	recoverCreations := func(ctx context.Context) {
		for _, creationErr := range service.FailUnfinishedTaskCreations(ctx) {
			fmt.Fprintln(os.Stderr, creationErr)
		}
		go service.RunTaskCreationQueue(ctx)
	}

	return adapter.Serve(
		ctx,
		service,
		providerregistry.NewHookRoutes(service, nil, hookSecret),
		recoverCreations,
		stop,
	)
}
