package claude

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BaronBonet/rig/internal/core"

	"github.com/stretchr/testify/require"
)

// writeLongTranscript writes a transcript of turns user prompts, each answered
// by an assistant request with usage, text and a Bash command.
func writeLongTranscript(t *testing.T, turns int) string {
	t.Helper()
	var b strings.Builder
	for turn := range turns {
		fmt.Fprintf(&b, `{"type":"user","timestamp":"2026-07-04T08:00:00Z",`+
			`"message":{"role":"user","content":"prompt %[1]d"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-07-04T08:00:01Z","requestId":"req_%[1]d",`+
			`"message":{"id":"msg_%[1]d","model":"claude-opus-5-5","content":[`+
			`{"type":"text","text":"Working on %[1]d"},`+
			`{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}],`+
			`"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100}}}`+"\n", turn)
	}
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o600))
	return path
}

// The detail view of every open rig asks for its selected task's activity and
// usage every few seconds. Each poll must cost a few file calls for a
// transcript that has not changed, not a parse of the whole transcript:
// transcripts grow to tens of megabytes, and a task gathers dozens.
func TestTranscriptReads_DoNotReparseUnchangedTranscripts(t *testing.T) {
	const tasks, turns = 5, 2000
	repo := &repository{}
	transcripts := make([]string, tasks)
	for i := range transcripts {
		transcripts[i] = writeLongTranscript(t, turns)
	}
	poll := func() {
		for _, path := range transcripts {
			session := claudeSession(path)
			usage, err := repo.ReadSessionTokenUsage(t.Context(), path)
			require.NoError(t, err)
			require.Equal(t, 10*turns, usage.InputTokens)
			activity, err := repo.ReadSessionActivity(t.Context(), session, time.Time{})
			require.NoError(t, err)
			require.Len(t, activity, 3*turns)
			conversation, err := repo.ReadConversationUsage(t.Context(), []core.TaskProviderSession{session})
			require.NoError(t, err)
			require.Equal(t, "claude-opus-5-5", conversation.Model)
		}
	}
	poll()

	// Copying out the activity accounts for most of what is left.
	allocsPerPoll := testing.AllocsPerRun(10, poll)
	t.Logf("allocations per poll: %.0f", allocsPerPoll)
	require.Less(t, allocsPerPoll, float64(tasks*200), "each poll re-parsed unchanged transcripts")
}

func TestTranscriptReads_FollowAGrowingTranscript(t *testing.T) {
	repo := &repository{}
	transcript := writeTranscript(t, claudeAssistantEntry(false, "claude-opus-5-5", 10, 0, 0))
	tokens := func() int {
		t.Helper()
		usage, err := repo.ReadSessionTokenUsage(t.Context(), transcript)
		require.NoError(t, err)
		if usage == nil {
			return 0
		}
		return usage.InputTokens
	}
	require.Equal(t, 10, tokens())

	appendTranscript(t, transcript, claudeAssistantEntry(false, "claude-opus-5-5", 20, 0, 0)+"\n")
	require.Equal(t, 30, tokens())

	// Claude Code may be partway through writing a line.
	line := claudeAssistantEntry(false, "claude-opus-5-5", 40, 0, 0)
	appendTranscript(t, transcript, line[:len(line)/2])
	require.Equal(t, 30, tokens())
	appendTranscript(t, transcript, line[len(line)/2:]+"\n")
	require.Equal(t, 70, tokens())

	// A transcript rewritten shorter is read again from the start.
	require.NoError(t, os.WriteFile(transcript,
		[]byte(claudeAssistantEntry(false, "claude-opus-5-5", 5, 0, 0)+"\n"), 0o600))
	require.Equal(t, 5, tokens())

	require.NoError(t, os.Remove(transcript))
	require.Zero(t, tokens())
}

func TestTranscriptReads_ForgetTranscriptsNoLongerRead(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	repo := &repository{}
	repo.transcripts.now = func() time.Time { return now }
	old := writeTranscript(t, claudeAssistantEntry(false, "claude-opus-5-5", 10, 0, 0))
	recent := writeTranscript(t, claudeAssistantEntry(false, "claude-opus-5-5", 10, 0, 0))

	_, err := repo.ReadSessionTokenUsage(t.Context(), old)
	require.NoError(t, err)
	now = now.Add(transcriptIdleTTL / 2)
	_, err = repo.ReadSessionTokenUsage(t.Context(), recent)
	require.NoError(t, err)
	now = now.Add(transcriptIdleTTL / 2)
	_, err = repo.ReadSessionTokenUsage(t.Context(), recent)
	require.NoError(t, err)

	require.Len(t, repo.transcripts.entries, 1)
	require.Contains(t, repo.transcripts.entries, recent)
}
