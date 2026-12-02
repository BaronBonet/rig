package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/BaronBonet/rig/internal/core"
)

// ReadSessionTokenUsage sums per-request token usage from a Claude Code
// transcript. Each assistant API request reports its own usage; one logical
// message spans multiple transcript lines that repeat identical usage, so
// usage is counted once per message ID.
func (r *repository) ReadSessionTokenUsage(
	ctx context.Context,
	transcriptPath string,
) (*core.SessionTokenUsage, error) {
	var total core.SessionTokenUsage
	if err := r.transcripts.read(ctx, transcriptPath, func(f *transcriptFold) { total = f.tokens }); err != nil {
		return nil, err
	}
	if total.IsZero() {
		return nil, nil
	}

	return &total, nil
}

func (f *transcriptFold) addTokenUsage(line []byte) {
	var entry claudeTranscriptLine
	if err := json.Unmarshal(line, &entry); err != nil {
		return
	}
	if entry.Type != "assistant" || entry.Message.Usage == nil {
		return
	}

	key := strings.TrimSpace(entry.Message.ID)
	if key == "" {
		key = strings.TrimSpace(entry.RequestID)
	}
	if key == "" {
		key = "line-" + strconv.Itoa(f.lines)
	}
	if f.seenUsage[key] {
		return
	}
	if f.seenUsage == nil {
		f.seenUsage = make(map[string]bool)
	}
	f.seenUsage[key] = true

	usage := entry.Message.Usage
	f.tokens.InputTokens += usage.InputTokens
	f.tokens.OutputTokens += usage.OutputTokens
	f.tokens.CachedInputTokens += usage.CacheReadInputTokens
	f.tokens.CacheCreationInputTokens += usage.CacheCreationInputTokens
	f.tokens.TotalTokens += usage.InputTokens +
		usage.OutputTokens +
		usage.CacheReadInputTokens +
		usage.CacheCreationInputTokens
}

// compactBoundaryMarker is the subtype of the system entry Claude Code
// records where it compacted the conversation, assistantEntryMarker the type
// of the entry that records an API request's usage, and modelCommandMarker
// the start of the user entry that records a /model command. Lines with none
// are skipped undecoded.
var (
	compactBoundaryMarker = []byte(`"compact_boundary"`)
	assistantEntryMarker  = []byte(`"type":"assistant"`)
	modelCommandMarker    = []byte(`"content":"<command-name>/model</command-name>`)
)

// ReadConversationUsage reads, in one pass over a conversation's transcript,
// the compactions Claude Code recorded and how full the root agent's context
// is. Compactions are split by what triggered each: running out of context,
// or /compact. The context is what the root agent's latest request put in it,
// as Claude Code's status line counts it. A compaction since then leaves it
// unknown until the next request: the size Claude Code records for the
// compacted conversation leaves out the system prompt and tools.
//
// The transcript does not record the context window, so the window is the
// one Claude reports for the model the conversation records, which the
// context window cache holds, and 0 until Claude has reported it. The window
// is looked up even while the context is unknown, so the first read after the
// conversation starts sets Claude probing before the agent's first request.
//
// The model and reasoning level are the latest request's. Before the first
// request, and after a /model command until the next, the model is the one
// the conversation's hooks reported, which a switch updates at once, and the
// reasoning level is unknown.
func (r *repository) ReadConversationUsage(
	ctx context.Context,
	conversation []core.TaskProviderSession,
) (core.ConversationUsage, error) {
	session := claudeConversationTranscript(conversation)
	if session == nil {
		return core.ConversationUsage{}, nil
	}
	window := r.contextWindows.lookup(ctx, session.Model)

	usage := core.ConversationUsage{Model: session.Model}
	err := r.transcripts.read(ctx, session.TranscriptPath, func(f *transcriptFold) {
		usage.Compactions = f.compactions
		if f.contextTokens > 0 {
			usage.Context = &core.ContextUsage{Tokens: f.contextTokens, Window: window}
		}
		if f.model != "" {
			usage.Model, usage.ReasoningLevel = f.model, f.effort
		}
	})
	if err != nil {
		return core.ConversationUsage{}, err
	}

	return usage, nil
}

func (f *transcriptFold) addConversationUsage(line []byte) {
	if !bytes.Contains(line, compactBoundaryMarker) && !bytes.Contains(line, assistantEntryMarker) &&
		!bytes.Contains(line, modelCommandMarker) {
		return
	}
	var entry claudeConversationUsageLine
	if err := json.Unmarshal(line, &entry); err != nil || entry.IsSidechain {
		return
	}

	switch {
	case entry.Type == "system" && entry.Subtype == "compact_boundary":
		f.compactions.Total++
		switch entry.CompactMetadata.Trigger {
		case "auto":
			f.compactions.Auto++
		case "manual":
			f.compactions.Manual++
		}
		f.contextTokens = 0
	case entry.Type == "user" && bytes.Contains(line, modelCommandMarker):
		f.model, f.effort = "", ""
	case entry.Type == "assistant" && entry.Message.Usage != nil:
		// Output tokens are left out, as the status line leaves them. A
		// synthetic message, such as an API error, reports no usage and
		// says nothing about the context, nor the model: its model is
		// "<synthetic>".
		requestUsage := entry.Message.Usage
		if tokens := requestUsage.InputTokens +
			requestUsage.CacheCreationInputTokens +
			requestUsage.CacheReadInputTokens; tokens > 0 {
			f.contextTokens = tokens
			if model := strings.TrimSpace(entry.Message.Model); model != "" {
				f.model, f.effort = model, strings.TrimSpace(entry.Effort)
			}
		}
	}
}

// claudeConversationUsageLine decodes only what ReadConversationUsage needs,
// as assistant entries carry the whole response.
type claudeConversationUsageLine struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	IsSidechain bool   `json:"isSidechain"`
	// Effort is the reasoning level the request ran on.
	Effort  string `json:"effort"`
	Message struct {
		Model string       `json:"model"`
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
	CompactMetadata struct {
		Trigger string `json:"trigger"`
	} `json:"compactMetadata"`
}

type claudeTranscriptLine struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
	Message   struct {
		ID    string       `json:"id"`
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
}

type claudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}
