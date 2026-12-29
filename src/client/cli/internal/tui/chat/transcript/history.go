// Package transcript retains, replays, and renders TUI conversations.
package transcript

import (
	"encoding/json"
	"fmt"
	"slices"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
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
	// EntryTurnEnd closes a turn with its Outcome, length, and tool count.
	EntryTurnEnd EntryKind = "turn_end"
	// EntryStarted lists the sessions started between two entries. It is only
	// drawn, never held in a history.
	EntryStarted EntryKind = "started"
)

type Entry struct {
	//nolint:forbidigo // mirrors daemon.StreamEvent.ToolArgs JSON tool call arguments
	ToolArgs map[string]any
	Images   []daemon.ImageMetadata
	// Activity caches the activity sidebar's compact row (albedo-suite), never
	// another result body.
	Activity *daemon.PageRow
	// facts is what this entry contributes to a grouped row, computed once
	// when the entry settles. Targets stay as recorded; naming is at render.
	facts        *entryFacts
	ToolTrace    *daemon.ToolTrace
	ShellCommand *daemon.ShellCommand
	// Skill is the skill a user's slash activation loaded.
	Skill           *daemon.SkillLoad
	MessageID       string
	ID              string
	Source          daemon.InputSource
	MailKind        string
	SenderSessionID string
	// MailAnswer marks a child's answer to its parent.
	MailAnswer          bool
	shellExpandedOutput string
	NoteOrigin          string
	Speaker             string
	Mood                Mood
	Text                string
	ToolName            string
	ToolResult          string
	// ToolStatus is the daemon's Outcome of the call: "completed" or "failed".
	ToolStatus string
	ToolTitle  string
	// Strategy is the compaction strategy that produced a compacted entry.
	Strategy  string
	Kind      EntryKind
	Timestamp int64
	SizeBytes int64
	Evicted   int
	Tools     int
	// started are the sessions an EntryStarted lists.
	started []daemon.StartedSession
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
	shellOutputLoaded bool
	// Live is a reply still streaming in. It renders on every token, so it
	// skips the second rendering that marks wraps for a copy until it settles.
	Live bool
}

// pending records whether a user message is awaiting admission, Queued for
// delivery, or Unresolved after its operation receipt expires.
type pending int

const (
	settled pending = iota
	Sending
	Queued
	Unresolved
	// Editing is a Queued message of yours that the composer is changing.
	Editing
)

func (entry *Entry) ComputeSize() int64 {
	size := int64(len(entry.ID) + len(entry.MessageID) + len(entry.Source) + len(entry.MailKind) + len(entry.SenderSessionID) + len(entry.Speaker) + len(entry.Text) + len(entry.ToolName) + len(entry.ToolResult) + 64)
	for _, image := range entry.Images {
		size += int64(len(image.Reference) + len(image.MimeType) + 32)
	}
	if entry.ShellCommand != nil {
		size += int64(len(entry.ShellCommand.ID) + len(entry.ShellCommand.Command) + len(entry.ShellCommand.Output) + len(daemon.ShellCommandErrorText(*entry.ShellCommand)) + 64)
	}
	for k, v := range entry.ToolArgs {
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
	if entry.Skill != nil {
		size += int64(len(entry.Skill.Name) + len(entry.Skill.Scope) + len(entry.Skill.Source) + 16)
	}
	if entry.ToolTrace != nil {
		for _, act := range entry.ToolTrace.Activities {
			size += int64(len(act.Kind) + len(act.Target) + len(chrome.Text(act.Detail)) + 16)
		}
		for _, ch := range entry.ToolTrace.Changes {
			size += int64(len(ch.Path) + len(ch.Kind) + len(ch.Diff) + len(ch.Reason) + 32)
		}
	}
	entry.SizeBytes = size
	return size
}

type BoundedHistory struct {
	// revision invalidates derived selections after retained entries change.
	revision       uint64
	entries        []Entry
	maxEntries     int
	maxBytes       int64
	totalBytes     int64
	evictedEntries int
	// evictedThrough is the newest transcript row among evicted entries: the
	// daemon holds everything up to it, and older pages resume after it.
	evictedThrough int64
	// reading stretches the caps while scrolled up so incoming events do not
	// evict history above the viewport; Trim restores the normal caps.
	reading bool
}

// joinOlderTurn joins a partial earlier turn to a retained signoff or finds
// the user boundary where that turn needs a signoff inserted.
func (h *BoundedHistory) joinOlderTurn(older *openTurn) (boundary, tools int) {
	tools = older.tools
	for i := range h.entries {
		entry := &h.entries[i]
		switch {
		case entry.Kind == EntryTool:
			tools++
		case entry.Kind == EntryTurnEnd:
			entry.extendSignoff(older.start, tools)
			return -1, tools
		case entry.IsPersonMessage():
			return i, tools
		}
	}
	return len(h.entries), tools
}

func NewBoundedHistory(maxEntries int, maxBytes int64) *BoundedHistory {
	if maxEntries <= 0 {
		maxEntries = 500
	}
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	return &BoundedHistory{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		entries:    make([]Entry, 0, 128),
	}
}

func (h *BoundedHistory) Len() int          { return len(h.entries) }
func (h *BoundedHistory) EvictedCount() int { return h.evictedEntries }

// Entries borrows the retained window until the next history change. Appending
// to it must not write into the buffer reserved for incoming entries.
func (h *BoundedHistory) Entries() []Entry { return slices.Clip(h.entries) }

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

func stampTrailingEntries(entries []Entry, seq int64) {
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
	return slices.IndexFunc(h.entries, func(entry Entry) bool { return entry.ID == id })
}

func (h *BoundedHistory) Replace(entry Entry) bool {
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
func (h *BoundedHistory) insert(at int, entry Entry) {
	h.revision++
	h.totalBytes += entry.ComputeSize()
	h.entries = slices.Insert(h.entries, at, entry)
}

// Prepend puts older entries before the retained ones. It does not evict:
// they were asked for, and Trim or the next Append restores the bounds.
func (h *BoundedHistory) Prepend(older []Entry) {
	if len(older) == 0 {
		return
	}
	unique := make([]Entry, 0, len(older))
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
	maxEntries, maxBytes := h.maxEntries, h.maxBytes
	if h.reading {
		maxEntries, maxBytes = maxEntries*ReadingSlack, maxBytes*ReadingSlack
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
	h.entries[0] = Entry{} // Explicitly zero out evicted slot to drop GC references
	h.entries = h.entries[1:]
	h.totalBytes = max(0, h.totalBytes-removed.SizeBytes)
	h.evictedEntries++
	h.evictedThrough = max(h.evictedThrough, removed.Seq)
}

func (h *BoundedHistory) Append(entry Entry) {
	h.revision++
	entry.ComputeSize()
	h.entries = append(h.entries, entry)
	h.totalBytes += entry.SizeBytes
	h.enforceBounds()
}

// Revision changes whenever retained entries change (albedo-suite).
func (h *BoundedHistory) Revision() uint64 { return h.revision }

func (h *BoundedHistory) Clear() {
	clear(h.entries)
	*h = BoundedHistory{revision: h.revision + 1, maxEntries: h.maxEntries, maxBytes: h.maxBytes, entries: h.entries[:0]}
}

func (h *BoundedHistory) FirstLiveIndex(ids []string, all bool) int {
	return slices.IndexFunc(h.entries, func(entry Entry) bool {
		return entry.MessageID != "" && (all || slices.Contains(ids, entry.MessageID))
	})
}

// RetireLive removes provisional chunks without counting them as hidden durable history.
func (h *BoundedHistory) RetireLive(ids []string, all bool) bool {
	removed := false
	h.entries = slices.DeleteFunc(h.entries, func(entry Entry) bool {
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

const (
	// ReadingSlack multiplies the caps while you are scrolled up, so output
	// arriving as you read does not shrink the transcript above you.
	ReadingSlack = 8
)

// ApplyCanonicalEvent replaces persisted content without disturbing row identity.
func (entry *Entry) ApplyCanonicalEvent(evt daemon.StreamEvent) {
	switch evt.Type {
	case daemon.EventUser:
		entry.Speaker, entry.Source = inputSpeaker(evt), evt.Source
		entry.MailKind, entry.SenderSessionID, entry.MailAnswer = evt.MailKind, evt.SenderSessionID, evt.MailAnswer
		entry.Images = evt.Images
		entry.Text = evt.Text
	case daemon.EventMessage, daemon.EventThinking:
		entry.Text = evt.Text
		if evt.Type == daemon.EventMessage && evt.Speaker != "" {
			entry.Speaker = evt.Speaker
		}
		entry.ElapsedMs = evt.ElapsedMs
	case daemon.EventNote:
		entry.Text, entry.NoteOrigin = evt.Text, evt.Origin
	case daemon.EventTool:
		entry.ToolArgs, entry.ToolResult, entry.ToolTrace, entry.ToolStatus = evt.ToolArgs, evt.ToolResult, evt.ToolTrace, evt.ToolStatus
		entry.Images = evt.Images
	case daemon.EventCompacted:
		entry.Text = evt.Summary
	case daemon.EventReset, daemon.EventRetry, daemon.EventText, daemon.EventError,
		daemon.EventInterrupted, daemon.EventTurnMembership, daemon.EventTurnCompleted,
		daemon.EventToolProgress, daemon.EventUsage, daemon.EventKernel, daemon.EventGlances,
		daemon.EventInvalidate, daemon.EventCommitted, daemon.EventShellCommand, daemon.EventSideQuestion:
	}
	if evt.Timestamp != nil {
		entry.Timestamp = *evt.Timestamp
	}
	entry.Seq = evt.Position
	entry.facts = nil
	entry.Activity = nil
}

// IsPersonMessage identifies a user turn opened by the person at the terminal.
func (entry *Entry) IsPersonMessage() bool {
	return entry.Kind == EntryUser && entry.Source.FromPerson()
}

// extendSignoff incorporates the part of a completed turn from an older page.
func (entry *Entry) extendSignoff(start int64, tools int) {
	entry.ElapsedMs = max(entry.ElapsedMs, entry.Timestamp-start)
	entry.Mood = Outcome(entry.Mood == MoodFailed, entry.Mood == MoodStopped, entry.ElapsedMs)
	entry.Tools = max(entry.Tools, tools)
}

// NewShellEntry initializes the transcript row for a shell command.
func NewShellEntry(command daemon.ShellCommand) Entry {
	var entry Entry
	return entry.ReconcileShellCommand(command)
}

// ReconcileShellCommand retains a final command state and a delivery receipt
// when an older update arrives. Loaded output is valid only at its old size.
func (entry *Entry) ReconcileShellCommand(command daemon.ShellCommand) Entry {
	if previous := entry.ShellCommand; previous != nil {
		if previous.Status != "running" && command.Status == "running" {
			command.Status = previous.Status
			command.ExitCode, command.Error = previous.ExitCode, previous.Error
			command.Output, command.OutputBytes, command.Truncated = previous.Output, previous.OutputBytes, previous.Truncated
		}
		if previous.Delivery == "delivered" && command.Delivery != "delivered" {
			command.Delivery = "delivered"
		}
	}
	var seq int64
	if command.HistorySeq != nil {
		seq = *command.HistorySeq
	}
	current := Entry{ID: command.ID, Kind: EntryShell, ShellCommand: &command, Seq: seq}
	if entry.shellOutputLoaded && command.OutputBytes <= int64(len(entry.shellExpandedOutput)) {
		current.CacheShellOutput(entry.shellExpandedOutput)
	}
	return current
}

func (entry *Entry) CacheShellOutput(output string) {
	entry.shellOutputLoaded, entry.shellExpandedOutput = true, output
}

func (entry *Entry) ReleaseShellOutput() {
	entry.shellOutputLoaded, entry.shellExpandedOutput = false, ""
}

// LoadedShellOutput also reports availability so an empty output can be cached.
func (entry *Entry) LoadedShellOutput() (string, bool) {
	return entry.shellExpandedOutput, entry.shellOutputLoaded
}
