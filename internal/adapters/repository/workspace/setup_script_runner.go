package workspace

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BaronBonet/rig/internal/pkg/subprocess"
)

const (
	outputTailLineLimit = 20
	// setupScriptStopGrace lets a stopped setup script clean up after itself
	// before it is killed.
	setupScriptStopGrace = 5 * time.Second
)

type runSetupScriptInput struct {
	RepoRoot     string
	WorktreePath string
	ScriptPath   string
	// Timeout is how long the script may run before it is stopped.
	Timeout time.Duration
	// StopGrace is how long a stopped script and the other processes in its
	// process group get to exit on their own before they are killed.
	StopGrace time.Duration
}

func validateSetupScript(repoRoot string, scriptPath string) error {
	absPath := filepath.Join(repoRoot, scriptPath)

	rel, err := filepath.Rel(repoRoot, absPath)
	if err != nil {
		return err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("setup script %q escapes repo root", scriptPath)
	}

	info, err := os.Lstat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("setup script %q not found", scriptPath)
		}
		return err
	}

	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("setup script %q is a symlink", scriptPath)
	}
	if info.IsDir() {
		return fmt.Errorf("setup script %q is not a file", scriptPath)
	}

	return nil
}

// runSetupScript runs the script in the worktree and returns once the script
// has exited and its output has ended. When in.Timeout passes or ctx is done
// first, it stops the script and every process still in the script's process
// group. output, when set, receives each line the script prints.
func runSetupScript(ctx context.Context, in runSetupScriptInput, output func(string)) error {
	scriptAbsPath := filepath.Join(in.RepoRoot, in.ScriptPath)

	cmd := exec.CommandContext(ctx, "bash", scriptAbsPath)
	cmd.Dir = in.WorktreePath
	// The script leads its own process group, so stopping it reaches what it
	// started too, such as a database client that never returns. The stopping
	// is done below, for the whole group. Left to exec, a done context would
	// kill bash alone, so exec is told to do nothing.
	subprocess.StartInOwnProcessGroup(cmd)
	cmd.Cancel = func() error { return nil }

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("setup script: %w", err)
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("setup script: %w", err)
	}

	outputTail := newLineTail(outputTailLineLimit)
	var scanErr, waitErr error
	// unreadable is closed if the output can no longer be read, after scanErr
	// is set. finished is closed once the output has ended and the script has
	// exited, after waitErr is set; outputTail is complete by then.
	unreadable := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)

		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			outputTail.Add(scanner.Text())
			if output != nil {
				output(scanner.Text())
			}
		}
		if scanErr = scanner.Err(); scanErr != nil {
			close(unreadable)
		}
		waitErr = cmd.Wait()
	}()

	// stop ends the script and whatever else is in its process group, whether
	// or not that holds the output. A process that left the group is out of
	// reach and can hold the output open, so if the reader has not finished
	// when the grace is over, the output is closed, which ends it.
	stop := func() {
		grace := time.NewTimer(in.StopGrace)
		defer grace.Stop()

		subprocess.StopProcessGroup(cmd.Process, in.StopGrace)
		select {
		case <-finished:
		case <-grace.C:
			_ = stdout.Close()
			<-finished
		}
	}
	// withLastOutput adds the lines the script printed last, which show where
	// it was when it failed or was stopped.
	withLastOutput := func(err error) error {
		lastOutput := outputTail.String()
		if lastOutput == "" {
			return err
		}
		return fmt.Errorf("%w\nlast output:\n%s", err, lastOutput)
	}

	timeLimit := time.NewTimer(in.Timeout)
	defer timeLimit.Stop()

	select {
	case <-finished:
	case <-unreadable:
		// Nothing reads the output any more, so the script would block on it.
		stop()
	case <-timeLimit.C:
		stop()
		return withLastOutput(fmt.Errorf(
			"setup script %q was stopped after %s: it ran longer than its time limit",
			in.ScriptPath,
			in.Timeout,
		))
	case <-ctx.Done():
		stop()
		return withLastOutput(fmt.Errorf("setup script %q was stopped: %w", in.ScriptPath, ctx.Err()))
	}

	if scanErr != nil {
		return fmt.Errorf("setup script %q output failed: %w", in.ScriptPath, scanErr)
	}
	if waitErr != nil {
		return withLastOutput(fmt.Errorf("setup script %q failed: %w", in.ScriptPath, waitErr))
	}
	return nil
}

type lineTail struct {
	lines []string
	max   int
}

func newLineTail(max int) *lineTail {
	return &lineTail{max: max}
}

func (t *lineTail) Add(line string) {
	if t.max <= 0 {
		return
	}
	if len(t.lines) == t.max {
		copy(t.lines, t.lines[1:])
		t.lines[t.max-1] = line
		return
	}
	t.lines = append(t.lines, line)
}

// String joins the lines kept, without the blank ones at their end: those say
// nothing about where the script was, and would set whatever follows the
// output apart from it. Blank lines between the others stay.
func (t *lineTail) String() string {
	lines := t.lines
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}
