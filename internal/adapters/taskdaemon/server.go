package taskdaemon

import (
	"context"
	"errors"
	"net/http"

	"github.com/BaronBonet/rig/internal/core"
)

// server runs the daemon-side transports: the Unix socket serving
// core.TaskService and the loopback HTTP server exposing provider hook
// routes.
type server struct {
	service        core.TaskService
	socketPath     string
	hookListenAddr string
	// beforeServing, when set, runs once this daemon holds the hook port and
	// before it serves anything.
	beforeServing func(context.Context)
	stop          func()
	hookRoutes    []core.TaskDaemonHookRoute
}

// Serve binds the hook port before anything else. Only one process can hold
// it, so that is what makes this daemon the only one: a daemon started beside
// a live one, as when the live one was too slow to answer a health probe,
// fails here, before it runs beforeServing or touches the live one's socket.
func (s *server) Serve(ctx context.Context) error {
	httpHookListener, err := listenForHTTPHooks(ctx, s.hookListenAddr)
	if err != nil {
		return err
	}
	defer httpHookListener.Close()

	// Nothing is served yet: the socket has no listener, and a hook event sent
	// meanwhile waits on the bound port for the hook server to accept it.
	if s.beforeServing != nil {
		s.beforeServing(ctx)
	}

	unixSocketServer := &unixSocketServer{
		socketPath: s.socketPath,
		service:    s.service,
		stop:       s.stop,
	}

	httpHookServer := &http.Server{Handler: newHTTPHookServer(s.hookRoutes)}

	errCh := make(chan error, 2)
	go func() {
		errCh <- unixSocketServer.Serve(ctx)
	}()
	go func() {
		errCh <- httpHookServer.Serve(httpHookListener)
	}()

	select {
	case <-ctx.Done():
	case serveErr := <-errCh:
		if serveErr != nil && !errorsIsHTTPServerClosed(serveErr) {
			_ = httpHookServer.Shutdown(context.Background())
			return serveErr
		}
	}

	_ = httpHookServer.Shutdown(context.Background())
	return nil
}

func errorsIsHTTPServerClosed(err error) bool {
	return errors.Is(err, http.ErrServerClosed)
}
