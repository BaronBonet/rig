package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/BaronBonet/rig/internal/core"
)

// transcriptIdleTTL is how long a transcript nobody reads stays indexed. The
// detail view of each open rig reads its selected task's transcripts every few
// seconds.
const transcriptIdleTTL = 10 * time.Minute

// transcriptIndex keeps what each transcript's lines add up to, so a read
// parses only the lines appended since the last one. Transcripts grow to tens
// of megabytes and are read every few seconds while a task is selected.
// The zero value is ready to use.
type transcriptIndex struct {
	mu      sync.Mutex
	entries map[string]*transcriptEntry
	swept   time.Time
	now     func() time.Time
}

type transcriptEntry struct {
	mu       sync.Mutex
	lastRead time.Time // guarded by transcriptIndex.mu
	identity os.FileInfo
	// offset is where the next line to read starts.
	offset int64
	transcriptFold
}

// transcriptFold is what the lines read so far add up to.
type transcriptFold struct {
	lines       int
	tokens      core.SessionTokenUsage
	seenUsage   map[string]bool
	compactions core.Compactions
	// contextTokens is what the root agent's latest request put in its
	// context; 0 while unknown.
	contextTokens int
	// model and effort are the root agent's latest request's; empty before
	// the first and after a /model command until the next.
	model, effort string
	// activity holds every timestamped activity event, without a task ID.
	activity []core.TaskActivityEvent
}

// read brings the transcript at path up to date and calls fn with what its
// lines add up to. A missing transcript adds up to nothing.
func (i *transcriptIndex) read(ctx context.Context, path string, fn func(*transcriptFold)) error {
	path = strings.TrimSpace(path)
	if path == "" {
		fn(&transcriptFold{})
		return nil
	}
	entry := i.acquire(path)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if err := entry.refresh(ctx, path); err != nil {
		return err
	}
	fn(&entry.transcriptFold)
	return nil
}

func (i *transcriptIndex) acquire(path string) *transcriptEntry {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := time.Now()
	if i.now != nil {
		now = i.now()
	}
	if now.Sub(i.swept) >= transcriptIdleTTL {
		for p, entry := range i.entries {
			if now.Sub(entry.lastRead) >= transcriptIdleTTL {
				delete(i.entries, p)
			}
		}
		i.swept = now
	}
	if i.entries == nil {
		i.entries = make(map[string]*transcriptEntry)
	}
	entry := i.entries[path]
	if entry == nil {
		entry = &transcriptEntry{}
		i.entries[path] = entry
	}
	entry.lastRead = now
	return entry
}

func (e *transcriptEntry) refresh(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			e.identity, e.offset, e.transcriptFold = nil, 0, transcriptFold{}
			return nil
		}
		return fmt.Errorf("open transcript %q: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat transcript %q: %w", path, err)
	}

	// Claude Code only appends to a transcript; one replaced, shortened or
	// rewritten in place is read again from the start.
	if e.identity == nil || !os.SameFile(e.identity, info) || info.Size() < e.identity.Size() ||
		(info.Size() == e.identity.Size() && !info.ModTime().Equal(e.identity.ModTime())) {
		e.offset, e.transcriptFold = 0, transcriptFold{}
	}
	e.identity = info

	reader := bufio.NewReader(io.NewSectionReader(f, e.offset, info.Size()-e.offset))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := reader.ReadBytes('\n')
		// A last line without its newline may be partway written: it is read
		// once it is whole.
		if len(line) > 0 && (readErr == nil || json.Valid(line)) {
			e.add(line)
			e.offset += int64(len(line))
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		return fmt.Errorf("read transcript %q: %w", path, readErr)
	}
}

func (f *transcriptFold) add(line []byte) {
	f.lines++
	f.addTokenUsage(line)
	f.addConversationUsage(line)
	f.addActivity(line)
}
