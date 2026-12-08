package tui

import (
	"encoding/json"
	"fmt"
	"slices"

	"albedo/cli/internal/daemon"
)

type EntryKind string

const (
	EntryUser      EntryKind = "user"
	EntryAssistant EntryKind = "assistant"
	EntryThinking  EntryKind = "thinking"
	EntryTool      EntryKind = "tool"
	EntryShell     EntryKind = "shell_command"
	EntryNote      EntryKind = "note"
	EntryError     EntryKind = "error"
	EntryCompacted EntryKind = "compacted"
	// EntryTurnEnd closes a turn with its outcome, length, and tool count.
	EntryTurnEnd EntryKind = "turn_end"
)

type HistoryEntry struct {
	//nolint:forbidigo // mirrors daemon.StreamEvent.ToolArgs JSON tool call arguments
	ToolArgs map[string]any
	Images   []daemon.ImageMetadata
	// activity caches only the safe compact row, never another result body.
	activity *PageRow
	// facts is what this entry contributes to a grouped row, computed once
	// when the entry settles. Targets stay as recorded; naming is at render.
	facts        *entryFacts
	ToolTrace    *daemon.ToolTrace
	ShellCommand *daemon.ShellCommand
	// Skill is the skill a user's slash activation loaded.
	Skill               *daemon.SkillLoad
	MessageID           string
	ID                  string
	Source              daemon.InputSource
	MailKind            string
	SenderSessionID     string
	ShellExpandedOutput string
	NoteOrigin          string
	Speaker             string
	Mood                mood
	Text                string
	ToolName            string
	ToolResult          string
	// ToolStatus is the daemon's outcome of the call: "completed" or "failed".
	ToolStatus string
	ToolTitle  string
	// Strategy is the compaction strategy that produced a compacted entry.
	Strategy  string
	Kind      EntryKind
	Timestamp int64
	SizeBytes int64
	Evicted   int
	Tools     int
	// Pending is a message of yours the daemon has not echoed back yet.
	Pending   pending
	ElapsedMs int64
	// TokensPerSecond is the output rate of a turn's latest timed call; 0 when
	// none was timed.
	TokensPerSecond float64
	// CacheMissTokens is what the turn's calls read uncached that the call
	// before each had left cached, summed; 0 when none lost enough to mention.
	CacheMissTokens int
	// CacheDriftTokens is the same loss where albedo caused it, a call that
	// did not repeat the history the call before it sent.
	CacheDriftTokens int
	// Seq is the newest transcript row this entry came from; 0 until a
	// `committed` event says which rows cover it.
	Seq               int64
	ShellOutputLoaded bool
	// Live is a reply still streaming in. It renders on every token, so it
	// skips the second rendering that marks wraps for a copy until it settles.
	Live bool
}

// pending records whether a user message is awaiting admission, queued for
// delivery, or unresolved after its operation receipt expires.
type pending int

const (
	settled pending = iota
	sending
	queued
	unresolved
	// editing is a queued message of yours that the composer is changing.
	editing
)

func (e *HistoryEntry) ComputeSize() int64 {
	size := int64(len(e.ID) + len(e.MessageID) + len(e.Source) + len(e.MailKind) + len(e.SenderSessionID) + len(e.Speaker) + len(e.Text) + len(e.ToolName) + len(e.ToolResult) + 64)
	for _, image := range e.Images {
		size += int64(len(image.Reference) + len(image.MimeType) + 32)
	}
	if e.ShellCommand != nil {
		size += int64(len(e.ShellCommand.ID) + len(e.ShellCommand.Command) + len(e.ShellCommand.Output) + len(daemon.ShellCommandErrorText(*e.ShellCommand)) + 64)
	}
	for k, v := range e.ToolArgs {
		size += int64(len(k) + 16)
		switch val := v.(type) {
		case string:
			size += int64(len(val))
		default:
			if data, err := json.Marshal(val); err == nil {
				size += int64(len(data))
			}
		}
	}
	if e.Skill != nil {
		size += int64(len(e.Skill.Name) + len(e.Skill.Scope) + len(e.Skill.Source) + 16)
	}
	if e.ToolTrace != nil {
		for _, act := range e.ToolTrace.Activities {
			size += int64(len(act.Kind) + len(act.Target) + len(act.Detail) + 16)
		}
		for _, ch := range e.ToolTrace.Changes {
			size += int64(len(ch.Path) + len(ch.Kind) + len(ch.Diff) + len(ch.Reason) + 32)
		}
	}
	e.SizeBytes = size
	return size
}

type BoundedHistory struct {
	// revision invalidates derived selections after retained entries change.
	revision       uint64
	entries        []HistoryEntry
	MaxEntries     int
	MaxBytes       int64
	totalBytes     int64
	evictedEntries int
	// evictedThrough is the newest transcript row among evicted entries: the
	// daemon holds everything up to it, and older pages resume after it.
	evictedThrough int64
	// reading stretches the caps while scrolled up so incoming events do not
	// evict history above the viewport; Trim restores the normal caps.
	reading bool
}

func NewBoundedHistory(maxEntries int, maxBytes int64) *BoundedHistory {
	if maxEntries <= 0 {
		maxEntries = 500
	}
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	return &BoundedHistory{
		MaxEntries: maxEntries,
		MaxBytes:   maxBytes,
		entries:    make([]HistoryEntry, 0, 128),
	}
}

func (h *BoundedHistory) Len() int                { return len(h.entries) }
func (h *BoundedHistory) EvictedCount() int       { return h.evictedEntries }
func (h *BoundedHistory) Entries() []HistoryEntry { return h.entries }

func (h *BoundedHistory) TruncationNotice() string {
	if h.evictedEntries > 0 {
		return fmt.Sprintf("[%d older messages hidden; the full history is saved]", h.evictedEntries)
	}
	return ""
}

// EvictedThrough is the newest transcript row among evicted entries, or 0.
func (h *BoundedHistory) EvictedThrough() int64 {
	return h.evictedThrough
}

// Stamp marks the trailing entries no row covered yet as covered by seq.
func (h *BoundedHistory) Stamp(seq int64) {
	stampTrailingEntries(h.entries, seq)
}

func stampTrailingEntries(entries []HistoryEntry, seq int64) {
	for i := len(entries) - 1; i >= 0 && entries[i].Seq == 0; i-- {
		if entries[i].MessageID == "" {
			entries[i].Seq = seq
		}
	}
}

func (h *BoundedHistory) Find(id string) int {
	if id == "" {
		return -1
	}
	return slices.IndexFunc(h.entries, func(entry HistoryEntry) bool { return entry.ID == id })
}

func (h *BoundedHistory) Replace(entry HistoryEntry) bool {
	index := h.Find(entry.ID)
	if index < 0 {
		return false
	}
	entry.ComputeSize()
	h.totalBytes += entry.SizeBytes - h.entries[index].SizeBytes
	h.revision++
	h.entries[index] = entry
	h.enforceBounds()
	return true
}

// insert adds a reconstructed boundary while an older page is being joined.
func (h *BoundedHistory) insert(at int, entry HistoryEntry) {
	h.revision++
	h.totalBytes += entry.ComputeSize()
	h.entries = slices.Insert(h.entries, at, entry)
}

// Prepend puts older entries before the retained ones. It does not evict:
// they were asked for, and Trim or the next Append restores the bounds.
func (h *BoundedHistory) Prepend(older []HistoryEntry) {
	if len(older) == 0 {
		return
	}
	unique := make([]HistoryEntry, 0, len(older))
	seen := map[string]bool{}
	for _, entry := range h.entries {
		if entry.ID != "" {
			seen[entry.ID] = true
		}
	}
	for _, entry := range older {
		if entry.ID != "" && seen[entry.ID] {
			continue
		}
		if entry.ID != "" {
			seen[entry.ID] = true
		}
		h.totalBytes += entry.ComputeSize()
		unique = append(unique, entry)
	}
	if len(unique) > 0 {
		h.revision++
	}
	h.entries = slices.Concat(unique, h.entries)
	h.evictedThrough = 0
	h.reading = true
}

// SetReading stretches or restores the retention caps while scrolling.
func (h *BoundedHistory) SetReading(reading bool) {
	h.reading = reading
	if !reading {
		h.enforceBounds()
	}
}

// Trim evicts the oldest entries past the bounds Prepend or reading stretched.
func (h *BoundedHistory) Trim() {
	h.reading = false
	h.enforceBounds()
}

func (h *BoundedHistory) enforceBounds() {
	maxEntries, maxBytes := h.MaxEntries, h.MaxBytes
	if h.reading {
		maxEntries, maxBytes = maxEntries*readingSlack, maxBytes*readingSlack
	}
	for len(h.entries) > 0 && (len(h.entries) > maxEntries || h.totalBytes > maxBytes) {
		h.evictFirst()
		// A row's entries leave together, so re-reading from the next row
		// never repeats what is still shown.
		for seq := h.evictedThrough; seq > 0 && len(h.entries) > 0 && h.entries[0].Seq == seq; {
			h.evictFirst()
		}
	}
}

func (h *BoundedHistory) evictFirst() {
	h.revision++
	removed := h.entries[0]
	h.entries[0] = HistoryEntry{} // Explicitly zero out evicted slot to drop GC references
	h.entries = h.entries[1:]
	h.totalBytes = max(0, h.totalBytes-removed.SizeBytes)
	h.evictedEntries++
	h.evictedThrough = max(h.evictedThrough, removed.Seq)
}

func (h *BoundedHistory) Append(entry HistoryEntry) {
	h.revision++
	entry.ComputeSize()
	h.entries = append(h.entries, entry)
	h.totalBytes += entry.SizeBytes
	h.enforceBounds()
}

func (h *BoundedHistory) Clear() {
	clear(h.entries)
	*h = BoundedHistory{revision: h.revision + 1, MaxEntries: h.MaxEntries, MaxBytes: h.MaxBytes, entries: h.entries[:0]}
}

func (h *BoundedHistory) firstLiveIndex(ids []string, all bool) int {
	return slices.IndexFunc(h.entries, func(entry HistoryEntry) bool {
		return entry.MessageID != "" && (all || slices.Contains(ids, entry.MessageID))
	})
}

// Retire provisional chunks without counting them as hidden durable history.
func (h *BoundedHistory) retireLive(ids []string, all bool) bool {
	removed := false
	h.entries = slices.DeleteFunc(h.entries, func(entry HistoryEntry) bool {
		retire := entry.MessageID != "" && (all || slices.Contains(ids, entry.MessageID))
		if retire {
			h.totalBytes -= entry.SizeBytes
			removed = true
		}
		return retire
	})
	if removed {
		h.revision++
	}
	return removed
}
