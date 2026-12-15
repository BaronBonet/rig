package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A task whose branch exists fails at creating the worktree, and its retry
// deletes the branch or moves the task to a free name, as asked.
func TestRetryTaskCreation_ExistingBranch(t *testing.T) {
	for name, tc := range map[string]struct {
		action           ExistingBranchAction
		wantErr          bool
		wantBranch       string
		wantWorktree     string
		wantSession      string
		wantDeleted      []string
		wantStillPresent []string
	}{
		"no action fails again": {
			wantErr:          true,
			wantStillPresent: []string{"fix/livesync-errors"},
		},
		"delete recreates the branch": {
			action:       ExistingBranchDelete,
			wantBranch:   "fix/livesync-errors",
			wantWorktree: "/tmp/repo_livesync-errors",
			wantSession:  "repo_livesync-errors",
			wantDeleted:  []string{"fix/livesync-errors"},
		},
		"rename skips names whose branch exists": {
			action:           ExistingBranchRename,
			wantBranch:       "fix/livesync-errors-3",
			wantWorktree:     "/tmp/repo_livesync-errors-3",
			wantSession:      "repo_livesync-errors-3",
			wantStillPresent: []string{"fix/livesync-errors", "fix/livesync-errors-2"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc := newTestTaskService(t)
			svc.repoClient.branches = map[string]bool{"fix/livesync-errors": true, "fix/livesync-errors-2": true}
			svc.taskRepo.listTasks = []*Task{{
				ID:             "task-1",
				Slug:           "livesync-errors",
				Prompt:         "diagnose livesync errors",
				DisplayName:    "livesync errors",
				RepoRoot:       "/tmp/repo",
				RepoName:       "repo",
				BranchName:     "fix/livesync-errors",
				WorktreePath:   "/tmp/repo_livesync-errors",
				TmuxSession:    "repo_livesync-errors",
				Provider:       ProviderCodex,
				CreationStatus: TaskCreationStatusFailed,
				CreationStep:   TaskCreateProgressCreatingWorktree,
			}}

			events, err := svc.service.RetryTaskCreationStream(t.Context(), "task-1", tc.action)
			require.NoError(t, err)
			var terminal TaskCreateEvent
			for event := range events {
				terminal = event
			}

			for _, branch := range tc.wantStillPresent {
				require.True(t, svc.repoClient.branches[branch], branch)
			}
			require.Equal(t, tc.wantDeleted, svc.repoClient.deletedBranches)
			if tc.wantErr {
				require.ErrorIs(t, terminal.Err, ErrBranchExists)
				require.True(t, terminal.Task.CreationFailedOnExistingBranch())
				require.Nil(t, svc.repoClient.createdTask)
				return
			}
			require.NoError(t, terminal.Err)
			require.Equal(t, tc.wantBranch, svc.repoClient.createdTask.BranchName)
			require.Equal(t, tc.wantWorktree, svc.repoClient.createdTask.WorktreePath)
			require.Equal(t, tc.wantSession, terminal.Task.TmuxSession)
			require.Equal(t, "livesync errors", terminal.Task.DisplayName)
		})
	}
}
