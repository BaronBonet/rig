//go:build unix

package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// stopOnceStarted runs the script and cancels the run when the script prints
// "started". It returns how long the run then took to return, and its error.
// Stopping on that line, not at a time limit, keeps a test independent of how
// fast its script starts.
//
// A script must start nothing after it prints that line. A process that is
// being started while its group is signalled misses the signal, and would
// leave the test to the grace.
func stopOnceStarted(t *testing.T, in runSetupScriptInput) (time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var stopRequested time.Time
	err := runSetupScript(ctx, in, func(line string) {
		if line == "started" {
			stopRequested = time.Now()
			cancel()
		}
	})

	require.False(t, stopRequested.IsZero(), "the script never printed started: %v", err)
	return time.Since(stopRequested), err
}

// pidIn returns the PID a setup script wrote to the named file in its
// worktree.
func pidIn(t *testing.T, in runSetupScriptInput, name string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(in.WorktreePath, name))
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	return pid
}

// requireProcessGone waits for the process to be gone. A killed process takes
// a moment to go, and one whose parent has exited goes once init has waited
// for it.
func requireProcessGone(t *testing.T, pid int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	}, promptly, 20*time.Millisecond)
}

func TestRunSetupScript_StopsTheScriptAndItsChildWhenTheContextIsCancelled(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
echo $$ > script.pid
sleep 30 &
echo $! > child.pid
echo started
wait
`)

	elapsed, err := stopOnceStarted(t, in)

	require.ErrorIs(t, err, context.Canceled)
	require.EqualError(t, err, "setup script \"setup.sh\" was stopped: context canceled\nlast output:\nstarted")
	require.Less(t, elapsed, promptly)
	requireProcessGone(t, pidIn(t, in, "script.pid"))
	requireProcessGone(t, pidIn(t, in, "child.pid"))
}

// The child keeps the script's output open after the script itself has
// exited, which is what kept a run waiting forever.
func TestRunSetupScript_StopsAChildThatOutlivesTheScript(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
sleep 30 &
echo $! > child.pid
echo started
`)

	elapsed, err := stopOnceStarted(t, in)

	require.EqualError(t, err, "setup script \"setup.sh\" was stopped: context canceled\nlast output:\nstarted")
	require.Less(t, elapsed, promptly)
	requireProcessGone(t, pidIn(t, in, "child.pid"))
}

// The grace is far longer than the test allows the stop to take, so the trap
// has run because the script was asked to stop and was given the time to, and
// the stop has not waited for the grace to pass.
//
// The script starts its child before it sets the trap. A child started under
// the trap has the shell's handler until it becomes sleep, and a signal that
// reaches it in that moment is lost.
func TestRunSetupScript_LetsAScriptCleanUpWhenItIsStopped(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
sleep 30 &
trap 'echo cleaned up; exit 0' TERM
echo started
wait
`)
	in.StopGrace = time.Minute

	elapsed, err := stopOnceStarted(t, in)

	require.EqualError(t, err,
		"setup script \"setup.sh\" was stopped: context canceled\nlast output:\nstarted\ncleaned up")
	require.Less(t, elapsed, promptly)
}

// An ignored signal stays ignored in the processes a shell starts, so neither
// the script nor its child exits when asked to.
func TestRunSetupScript_KillsAScriptAndChildThatIgnoreTheRequestToStop(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
trap '' TERM
echo $$ > script.pid
sleep 30 &
echo $! > child.pid
echo started
wait
`)

	elapsed, err := stopOnceStarted(t, in)

	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, elapsed, promptly)
	requireProcessGone(t, pidIn(t, in, "script.pid"))
	requireProcessGone(t, pidIn(t, in, "child.pid"))
}

// The child's output goes elsewhere, so the script's output ends as soon as
// the script is stopped, while the child is still running. The child writes
// its PID once it ignores the signal, and the script waits for that.
func TestRunSetupScript_KillsAChildThatIgnoresTheRequestToStopAndDoesNotHoldTheOutput(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
(trap '' TERM; exec sh -c 'echo $$ > child.pid; exec sleep 30') >/dev/null 2>&1 &
sleep 30 &
until [ -s child.pid ]; do sleep 0.05; done
echo started
wait
`)

	elapsed, err := stopOnceStarted(t, in)

	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, elapsed, promptly)
	requireProcessGone(t, pidIn(t, in, "child.pid"))
}

// The child does not hold the output either, and it takes a moment to exit
// once asked to. The run waits for it rather than killing it or leaving it.
// The child starts its own sleep before it sets the trap, for the reason
// given above.
func TestRunSetupScript_WaitsForAChildThatTakesAMomentToStop(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
(
	sleep 30 &
	trap 'sleep 0.2; touch child-cleaned-up; exit 0' TERM
	touch child-ready
	wait
) >/dev/null 2>&1 &
sleep 30 &
until [ -e child-ready ]; do sleep 0.05; done
echo started
wait
`)
	in.StopGrace = time.Minute

	elapsed, err := stopOnceStarted(t, in)

	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, elapsed, promptly)
	require.FileExists(t, filepath.Join(in.WorktreePath, "child-cleaned-up"))
}

// The child exits as soon as it is asked to, so nothing is left to wait for
// although the grace has only begun.
func TestRunSetupScript_DoesNotWaitOutTheGraceOnceEveryProcessHasStopped(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
sleep 30 >/dev/null 2>&1 &
echo $! > child.pid
echo started
wait
`)
	in.StopGrace = time.Minute

	elapsed, err := stopOnceStarted(t, in)

	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, elapsed, promptly)
	requireProcessGone(t, pidIn(t, in, "child.pid"))
}

// Job control gives a background job its own process group, which the signals
// to the script's group do not reach.
func TestRunSetupScript_ReturnsWhenAProcessOutsideItsGroupHoldsTheOutput(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
set -m
sleep 30 &
echo $! > child.pid
echo started
`)

	elapsed, err := stopOnceStarted(t, in)

	child := pidIn(t, in, "child.pid")
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, elapsed, promptly)
	require.NoError(t, syscall.Kill(child, 0), "the child must still hold the output")
}

// A line too long to read ends the reading. The script is stopped then, since
// it would otherwise block on output nobody reads until its time limit.
func TestRunSetupScript_StopsAScriptWhoseOutputCannotBeRead(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, `
echo $$ > script.pid
sleep 30 &
echo $! > child.pid
head -c 200000 /dev/zero | tr '\0' x
wait
`)
	start := time.Now()

	err := runSetupScript(t.Context(), in, nil)

	require.EqualError(t, err, `setup script "setup.sh" output failed: bufio.Scanner: token too long`)
	require.Less(t, time.Since(start), promptly)
	requireProcessGone(t, pidIn(t, in, "script.pid"))
	requireProcessGone(t, pidIn(t, in, "child.pid"))
}
