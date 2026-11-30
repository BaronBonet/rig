package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkspacePackage_ExposesSetupScriptRunner(t *testing.T) {
	repoRoot := t.TempDir()
	scriptDir := filepath.Join(repoRoot, "scripts")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(scriptDir, "setup.sh"), []byte("#!/bin/bash\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	if err := validateSetupScript(repoRoot, "scripts/setup.sh"); err != nil {
		t.Fatalf("expected runner to validate script, got %v", err)
	}
}

// promptly bounds how long these tests let a stop take. It is far less than
// the 30 seconds their scripts sleep and than a grace a test must not wait
// out, and leaves room for a busy machine.
const promptly = 10 * time.Second

// setupScriptInput writes body as a repository's setup script and returns the
// input that runs it in an empty worktree, with a time limit no test reaches
// by accident and a short wait before a stopped script is killed.
func setupScriptInput(t *testing.T, body string) runSetupScriptInput {
	t.Helper()
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "setup.sh"), []byte(body), 0o755))
	return runSetupScriptInput{
		RepoRoot:     repoRoot,
		WorktreePath: t.TempDir(),
		ScriptPath:   "setup.sh",
		Timeout:      time.Minute,
		StopGrace:    100 * time.Millisecond,
	}
}

func TestRunSetupScript_SucceedsWhenTheScriptFinishesInTime(t *testing.T) {
	in := setupScriptInput(t, "echo one\necho two >&2\n")
	var lines []string

	err := runSetupScript(t.Context(), in, func(line string) { lines = append(lines, line) })

	require.NoError(t, err)
	require.Equal(t, []string{"one", "two"}, lines)
}

func TestRunSetupScript_FailsWithTheExitStatusAndTheLastOutput(t *testing.T) {
	in := setupScriptInput(t, "echo installing\necho boom >&2\nexit 3\n")

	err := runSetupScript(t.Context(), in, nil)

	require.EqualError(t, err, "setup script \"setup.sh\" failed: exit status 3\nlast output:\ninstalling\nboom")
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
}

// Whatever follows the last output, such as a hint, must not be set apart
// from it by the blank lines a script printed last.
func TestRunSetupScript_LeavesTheBlankLinesAtTheEndOutOfTheLastOutput(t *testing.T) {
	for name, test := range map[string]struct {
		script  string
		wantErr string
	}{
		"blank lines within the output stay": {
			script:  "echo installing\necho\necho boom\necho\necho '  '\nexit 3\n",
			wantErr: "setup script \"setup.sh\" failed: exit status 3\nlast output:\ninstalling\n\nboom",
		},
		"output of blank lines alone is no output": {
			script:  "echo\necho\nexit 3\n",
			wantErr: `setup script "setup.sh" failed: exit status 3`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := runSetupScript(t.Context(), setupScriptInput(t, test.script), nil)

			require.EqualError(t, err, test.wantErr)
		})
	}
}

func TestRunSetupScript_FailsWithOnlyTheExitStatusWhenThereIsNoOutput(t *testing.T) {
	in := setupScriptInput(t, "exit 3\n")

	err := runSetupScript(t.Context(), in, nil)

	require.EqualError(t, err, `setup script "setup.sh" failed: exit status 3`)
}

// This test waits for the time limit itself, which is also all the time the
// script has to print its line, so the limit leaves room for a slow start.
// The other tests of stopping cancel the run once the script is ready.
func TestRunSetupScript_StopsAScriptThatOutlivesItsTimeLimit(t *testing.T) {
	t.Parallel()
	in := setupScriptInput(t, "echo started\nsleep 30\n")
	in.Timeout = 2 * time.Second
	start := time.Now()

	err := runSetupScript(t.Context(), in, nil)

	elapsed := time.Since(start)
	require.EqualError(t, err, "setup script \"setup.sh\" was stopped after 2s: "+
		"it ran longer than its time limit\nlast output:\nstarted")
	require.GreaterOrEqual(t, elapsed, in.Timeout)
	require.Less(t, elapsed, in.Timeout+promptly)
}
