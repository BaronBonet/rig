package taskdaemon

import (
	"context"
	"fmt"

	"github.com/BaronBonet/rig/internal/adapters/client/git"
	"github.com/BaronBonet/rig/internal/adapters/client/tmux"
	"github.com/BaronBonet/rig/internal/core"
	"github.com/BaronBonet/rig/internal/pkg/subprocess"
)

type adapter struct {
	frontend core.TaskFrontend
	cfg      Config
}

func New(cfg Config) core.TaskDaemon {
	return &adapter{
		cfg: cfg,
		frontend: &frontend{
			socketPath: cfg.SocketPath,
			sessions:   tmux.New(subprocess.ExecRunner{}),
			git:        git.New(subprocess.ExecRunner{}),
		},
	}
}

func (a *adapter) Frontend() core.TaskFrontend {
	if a == nil {
		return nil
	}

	return a.frontend
}

func (a *adapter) EnsureRunning(ctx context.Context) error {
	if a == nil {
		return fmt.Errorf("task daemon adapter not configured")
	}

	return ensureRunning(ctx, a.cfg)
}

func (a *adapter) Stop(ctx context.Context) error {
	if a == nil {
		return fmt.Errorf("task daemon adapter not configured")
	}

	return stopDaemonIfRunning(ctx, a.cfg)
}

func (a *adapter) Restart(ctx context.Context) error {
	if a == nil {
		return fmt.Errorf("task daemon adapter not configured")
	}

	return restartDaemon(ctx, a.cfg)
}

func (a *adapter) Status(ctx context.Context) (*core.TaskDaemonStatus, error) {
	if a == nil {
		return nil, fmt.Errorf("task daemon adapter not configured")
	}

	return daemonStatus(ctx, a.cfg)
}

func (a *adapter) Serve(
	ctx context.Context,
	service core.TaskService,
	hookRoutes []core.TaskDaemonHookRoute,
	beforeServing func(context.Context),
	stop func(),
) error {
	if a == nil {
		return fmt.Errorf("task daemon adapter not configured")
	}

	server := &server{
		socketPath:     a.cfg.SocketPath,
		hookListenAddr: a.cfg.HookListenAddr,
		service:        service,
		hookRoutes:     hookRoutes,
		beforeServing:  beforeServing,
		stop:           stop,
	}

	return server.Serve(ctx)
}
