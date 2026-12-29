package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"albedo/cli/internal/currency"
	"albedo/cli/internal/daemon/protocol"
)

type streamBatch struct {
	Generation string            `json:"generation"`
	Cursor     *int64            `json:"cursor"`
	Events     []json.RawMessage `json:"events"`
	Snapshot   json.RawMessage   `json:"snapshot"`
}

func (c *ChatClient) ResetStream() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.progressCallIDs = nil
	c.afterSeq = -1
	c.afterGeneration = ""
}

func streamFailure(kind StreamFailureKind, cause error) error {
	return &StreamError{Kind: kind, Cause: cause}
}

func classifyStreamFailure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*StreamError](err); ok {
		return err
	}
	if api, ok := errors.AsType[*APIError](err); ok {
		kind := StreamTerminal
		if api.StatusCode == http.StatusRequestTimeout || api.StatusCode == http.StatusTooManyRequests || api.StatusCode >= http.StatusInternalServerError {
			kind = StreamTransient
		}
		return streamFailure(kind, err)
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return streamFailure(StreamTransient, err)
	}
	if isConnectionError(err) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return streamFailure(StreamTransient, err)
	}
	return streamFailure(StreamTerminal, err)
}

func (c *ChatClient) Stream(ctx context.Context, tail int, onEvent func(StreamEvent) error) error {
	return c.StreamWithProgress(ctx, tail, onEvent, nil)
}

func (c *ChatClient) StreamWithProgress(ctx context.Context, tail int, onEvent func(StreamEvent) error, onBatchConsumed func()) error {
	return c.streamSubscribed(ctx, tail, onEvent, onBatchConsumed, nil)
}

// StreamSubscribed calls subscribed once the daemon accepts the follow, when
// its first batch arrives and before that batch is consumed.
func (c *ChatClient) StreamSubscribed(ctx context.Context, onEvent func(StreamEvent) error, subscribed func()) error {
	return c.streamSubscribed(ctx, 0, onEvent, nil, subscribed)
}

// StreamReady signals readiness after the first validated batch is consumed.
func (c *ChatClient) StreamReady(ctx context.Context, onEvent func(StreamEvent) error, ready func()) error {
	return c.streamSubscribed(ctx, 0, onEvent, sync.OnceFunc(ready), nil)
}

func (c *ChatClient) streamSubscribed(ctx context.Context, tail int, onEvent func(StreamEvent) error, onBatchConsumed, subscribed func()) error {
	defer func() {
		if ctx.Err() != nil {
			c.ResetStream()
		}
	}()
	c.mu.Lock()
	after, generation := c.afterSeq, c.afterGeneration
	c.mu.Unlock()
	command := followCommand{Type: "session", SessionID: c.agentID, Tail: new(int64(min(200, max(0, tail))))}
	if generation != "" {
		command.AfterGeneration = &generation
		command.AfterSeq = &after
	}
	err := c.conn.followEvents(ctx, command, subscribed, func(payload []byte) error {
		return c.handleStreamBatch(ctx, payload, onBatchConsumed, onEvent)
	})
	return classifyStreamFailure(err)
}

func (c *ChatClient) handleStreamBatch(ctx context.Context, payload []byte, onBatchConsumed func(), onEvent func(StreamEvent) error) error {
	batch, first, err := decodeStreamBatchHeader(payload)
	if err != nil {
		return err
	}
	if first.Type == "failure" {
		return decodeFailureBatch(batch, first)
	}
	reset := first.Type == "reset"
	sequence, events, current, outputs, err := c.prepareBatchBase(ctx, batch, reset)
	if err != nil {
		return err
	}
	restoredEvents := len(events)
	sequence, events, err = c.decodeBatchEvents(ctx, batch, reset, sequence, events)
	if err != nil {
		return err
	}
	if sequence != *batch.Cursor {
		return streamFailure(StreamProtocol, errors.New("batch cursor does not cover its events"))
	}
	active, err := c.nextProgressCallIDs(current, events, reset)
	if err != nil {
		return streamFailure(StreamProtocol, err)
	}
	stage, err := c.stageResetActiveOutput(ctx, outputs)
	if err != nil {
		return err
	}
	if err := deliverBatchEvents(ctx, stage, events, reset, restoredEvents, onEvent); err != nil {
		return err
	}
	c.commitStreamBatch(batch, active, onBatchConsumed)
	return nil
}

func decodeStreamBatchHeader(payload []byte) (streamBatch, sessionEventEnvelope, error) {
	var batch streamBatch
	if err := decodeRequired(payload, &batch, "generation", "cursor", "events"); err != nil {
		return streamBatch{}, sessionEventEnvelope{}, streamFailure(StreamProtocol, err)
	}
	if !validGeneration(batch.Generation) || batch.Cursor == nil || *batch.Cursor < 0 || batch.Events == nil || len(batch.Events) > 256 {
		return streamBatch{}, sessionEventEnvelope{}, streamFailure(StreamProtocol, fieldError("stream batch"))
	}
	var first sessionEventEnvelope
	if len(batch.Events) > 0 {
		if err := json.Unmarshal(batch.Events[0], &first); err != nil {
			return streamBatch{}, sessionEventEnvelope{}, streamFailure(StreamProtocol, err)
		}
	}
	return batch, first, nil
}

func (c *ChatClient) prepareBatchBase(ctx context.Context, batch streamBatch, reset bool) (int64, []wireChatEvent, []ToolProgress, []protocol.ActiveOutput, error) {
	if reset {
		return c.decodeResetSnapshot(ctx, batch)
	}
	c.mu.Lock()
	previous, generation := c.afterSeq, c.afterGeneration
	c.mu.Unlock()
	if batch.Snapshot != nil || generation == "" || generation != batch.Generation {
		return 0, nil, nil, nil, streamFailure(StreamProtocol, errors.New("initial or changed generation requires a snapshot reset"))
	}
	return previous, nil, nil, nil, nil
}

func (c *ChatClient) stageResetActiveOutput(ctx context.Context, outputs []protocol.ActiveOutput) (*activeOutputStage, error) {
	stage, err := stageActiveOutput(ctx, c.conn, outputs)
	if err == nil {
		return stage, nil
	}
	if api, ok := errors.AsType[*APIError](err); ok && (api.StatusCode == http.StatusNotFound || api.StatusCode == http.StatusGone) {
		c.ResetStream()
		return nil, streamFailure(StreamTransient, err)
	}
	return nil, classifyStreamFailure(err)
}

func (c *ChatClient) commitStreamBatch(batch streamBatch, active map[string]struct{}, onBatchConsumed func()) {
	c.mu.Lock()
	c.progressCallIDs = active
	c.afterSeq = *batch.Cursor
	c.afterGeneration = batch.Generation
	c.mu.Unlock()
	if onBatchConsumed != nil {
		onBatchConsumed()
	}
}

func decodeFailureBatch(batch streamBatch, first sessionEventEnvelope) error {
	if len(batch.Events) != 1 || batch.Snapshot != nil {
		return streamFailure(StreamProtocol, fieldError("failure batch"))
	}
	var reason protocol.SafeReason
	if err := json.Unmarshal(first.Data, &reason); err != nil || reason.Code == "" {
		return streamFailure(StreamProtocol, fieldError("failure reason"))
	}
	failure := &APIError{Code: reason.Code, Message: reason.Detail}
	if failure.DaemonRestarting() {
		// older daemons end streams this way while they shut down
		return streamFailure(StreamTransient, failure)
	}
	return streamFailure(StreamTerminal, failure)
}

func (c *ChatClient) decodeResetSnapshot(ctx context.Context, batch streamBatch) (int64, []wireChatEvent, []ToolProgress, []protocol.ActiveOutput, error) {
	snapshot, err := decodeSession(batch.Snapshot)
	if err != nil {
		return 0, nil, nil, nil, streamFailure(StreamProtocol, err)
	}
	if snapshot.ID != c.agentID || snapshot.wire.Cursor.Generation != batch.Generation {
		return 0, nil, nil, nil, streamFailure(StreamProtocol, fieldError("snapshot identity"))
	}
	shellCommands, err := decodeSnapshotShellCommands(batch.Snapshot)
	if err != nil {
		return 0, nil, nil, nil, err
	}
	before := int64(0)
	if len(snapshot.wire.History.Items) > 0 {
		before = snapshot.wire.History.Items[0].Position
	}
	events := []wireChatEvent{{Type: EventReset, Before: before, More: snapshot.wire.History.Older != nil, Snapshot: &snapshot, ShellCommands: shellCommands, SideQuestion: snapshot.SideQuestion}}
	historyEvents, err := c.decodeSnapshotHistory(ctx, snapshot.wire.History.Items)
	if err != nil {
		return 0, nil, nil, nil, err
	}
	events = append(events, historyEvents...)
	events = append(events, wireChatEvent{Type: EventUsage, Usage: readableUsage(snapshot.wire.Usage), Replayed: true, EndsIdleHistory: snapshot.Status.Idle})
	progressEvents, err := decodeSnapshotProgress(snapshot.wire.CurrentProgress)
	if err != nil {
		return 0, nil, nil, nil, err
	}
	events = append(events, progressEvents...)
	return snapshot.wire.Cursor.Sequence, events, snapshot.wire.CurrentProgress, snapshot.wire.ActiveOutput, nil
}

func decodeSnapshotShellCommands(raw json.RawMessage) ([]ShellCommand, error) {
	var shellSnapshot struct {
		ShellCommands []ShellCommand `json:"shell_commands"`
	}
	if err := json.Unmarshal(raw, &shellSnapshot); err != nil || len(shellSnapshot.ShellCommands) > 32 {
		return nil, streamFailure(StreamProtocol, fieldError("shell commands snapshot"))
	}
	for _, command := range shellSnapshot.ShellCommands {
		if err := validShellCommand(command); err != nil || command.HistorySeq != nil {
			return nil, streamFailure(StreamProtocol, fieldError("shell command snapshot"))
		}
	}
	return shellSnapshot.ShellCommands, nil
}

func (c *ChatClient) decodeSnapshotHistory(ctx context.Context, items []protocol.HistoryEntry) ([]wireChatEvent, error) {
	decoded, err := decodeHistoryEntries(items)
	if err != nil {
		return nil, streamFailure(StreamProtocol, err)
	}
	hydrated, err := hydrateHistory(ctx, c.conn, c.agentID, decoded)
	if err != nil {
		return nil, streamFailure(StreamTransient, err)
	}
	history, err := historyEvents(hydrated)
	if err != nil {
		return nil, streamFailure(StreamProtocol, err)
	}
	events := make([]wireChatEvent, 0, len(history))
	for _, event := range history {
		events = append(events, wireChatEvent{StreamEvent: event})
	}
	return events, nil
}

func decodeSnapshotProgress(items []ToolProgress) ([]wireChatEvent, error) {
	if err := checkProgress(items); err != nil {
		return nil, streamFailure(StreamProtocol, fieldError("current progress"))
	}
	var events []wireChatEvent
	for i := range items {
		events = append(events, wireChatEvent{Type: EventToolProgress, Progress: &items[i]})
	}
	return events, nil
}

func (c *ChatClient) decodeBatchEvents(ctx context.Context, batch streamBatch, reset bool, sequence int64, events []wireChatEvent) (int64, []wireChatEvent, error) {
	start := len(events)
	for index, raw := range batch.Events {
		var envelope sessionEventEnvelope
		if err := decodeRequired(raw, &envelope, "type", "data"); err != nil {
			return 0, nil, streamFailure(StreamProtocol, err)
		}
		if reset && index == 0 {
			reason, err := decodeResetEnvelope(raw)
			if err != nil {
				return 0, nil, err
			}
			events[0].Reset = reason
			continue
		}
		if envelope.Type == "reset" || envelope.Type == "failure" || envelope.Sequence == nil || *envelope.Sequence != sequence+1 {
			return 0, nil, streamFailure(StreamProtocol, errors.New("stream events are not contiguous"))
		}
		sequence = *envelope.Sequence
		event, keep, err := c.decodeStreamEnvelope(envelope, raw)
		if err != nil {
			return 0, nil, err
		}
		if keep {
			events = append(events, *event)
		}
	}
	events, err := c.resolveBatchNotices(ctx, events, start)
	if err != nil {
		return 0, nil, err
	}
	return sequence, events, nil
}

// resolveBatchNotices replaces each notice in events[start:] with the history
// entry it names, read in one walk over the positions the notices span.
func (c *ChatClient) resolveBatchNotices(ctx context.Context, events []wireChatEvent, start int) ([]wireChatEvent, error) {
	needed := map[string]bool{}
	var first, last int64
	for _, event := range events[start:] {
		if !event.Notice {
			continue
		}
		needed[event.EntryID] = true
		if first == 0 || event.Position < first {
			first = event.Position
		}
		last = max(last, event.Position)
	}
	if len(needed) == 0 {
		return events, nil
	}
	resolved, err := c.fetchNoticeEntries(ctx, needed, first, last)
	if err != nil {
		return nil, err
	}
	return c.applyBatchNotices(events, start, resolved)
}

func (c *ChatClient) fetchNoticeEntries(ctx context.Context, needed map[string]bool, minPos, maxPos int64) (map[string]historyEntry, error) {
	matched := make([]historyEntry, 0, len(needed))
	seen := make(map[string]bool, len(needed))
	params := protocol.GetHistoryParams{After: new(minPos - 1), Limit: new(int64(200))}
	for page, err := range pages(func(next *string) (protocol.HistoryPage, *string, error) {
		if next != nil {
			params.After, params.Next = nil, next
		}
		page, err := readHistory(ctx, c.conn, c.agentID, params)
		return page, page.Newer, err
	}) {
		if err != nil {
			return nil, classifyStreamFailure(err)
		}
		entries, err := decodeHistoryEntries(page.Items)
		if err != nil {
			return nil, classifyStreamFailure(err)
		}
		for _, entry := range entries {
			if needed[entry.wire.ID] && !seen[entry.wire.ID] {
				seen[entry.wire.ID] = true
				matched = append(matched, entry)
			}
		}
		if len(seen) == len(needed) || len(page.Items) > 0 && page.Items[len(page.Items)-1].Position > maxPos {
			break
		}
	}
	hydrated, err := hydrateHistory(ctx, c.conn, c.agentID, matched)
	if err != nil {
		return nil, classifyStreamFailure(err)
	}
	byID := make(map[string]historyEntry, len(hydrated))
	for _, entry := range hydrated {
		byID[entry.wire.ID] = entry
	}
	return byID, nil
}

// applyBatchNotices rewrites events[start:] in place, never writing past the
// event it reads.
func (c *ChatClient) applyBatchNotices(events []wireChatEvent, start int, resolved map[string]historyEntry) ([]wireChatEvent, error) {
	out := events[:start]
	for _, event := range events[start:] {
		if !event.Notice {
			out = append(out, event)
			continue
		}
		entry, ok := resolved[event.EntryID]
		if !ok {
			c.ResetStream()
			return nil, streamFailure(StreamTransient, errors.New("history entry unavailable for stream notice"))
		}
		materialized, err := historyEntryEvent(entry)
		if err != nil {
			return nil, streamFailure(StreamProtocol, err)
		}
		if materialized.Type == "" {
			continue
		}
		materialized.Sequence = event.Sequence
		if event.Type == EventTool {
			materialized.ProgressCallID = event.ProgressCallID
			materialized.ToolStatus = event.ToolStatus
			materialized.SessionToolCalls = event.SessionToolCalls
		} else {
			materialized.ReplacesLiveIDs = event.ReplacesLiveIDs
		}
		out = append(out, wireChatEvent{StreamEvent: materialized, CallID: event.CallID})
	}
	return out, nil
}

func decodeResetEnvelope(raw json.RawMessage) (ResetReason, error) {
	decoded, ok, err := decodeChatEvent(raw)
	if err != nil {
		return "", streamFailure(StreamProtocol, err)
	}
	if !ok {
		return "", streamFailure(StreamProtocol, fieldError("reset event"))
	}
	return decoded.Reset, nil
}

func (c *ChatClient) decodeStreamEnvelope(envelope sessionEventEnvelope, raw json.RawMessage) (*wireChatEvent, bool, error) {
	event, keep, err := decodeChatEnvelope(envelope, raw)
	if err == nil {
		return event, keep, nil
	}
	if api, ok := errors.AsType[*APIError](err); ok && api.Code == "history_publication_failed" {
		c.ResetStream()
		return nil, false, streamFailure(StreamTransient, err)
	}
	if _, ok := errors.AsType[*StreamError](err); ok {
		return nil, false, err
	}
	return nil, false, streamFailure(StreamProtocol, err)
}

func deliverBatchEvents(ctx context.Context, stage *activeOutputStage, events []wireChatEvent, reset bool, restoredEvents int, onEvent func(StreamEvent) error) error {
	defer stage.close()
	prefixDelivered := !reset
	for index, event := range events {
		if !prefixDelivered && index == restoredEvents {
			if err := stage.deliver(ctx, onEvent); err != nil {
				return streamFailure(StreamTerminal, err)
			}
			prefixDelivered = true
		}
		event.SnapshotOrigin = reset && index < restoredEvents
		if err := onEvent(event.StreamEvent); err != nil {
			return streamFailure(StreamTerminal, err)
		}
	}
	if !prefixDelivered {
		if err := stage.deliver(ctx, onEvent); err != nil {
			return streamFailure(StreamTerminal, err)
		}
	}
	return nil
}

func (c *ChatClient) nextProgressCallIDs(snapshot []ToolProgress, events []wireChatEvent, reset bool) (map[string]struct{}, error) {
	active, err := c.initialProgressCallIDs(snapshot, reset)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		if event.Replayed {
			continue
		}
		applyProgressEvent(active, event)
		if len(active) > maxActiveToolProgress {
			return nil, errors.New("too many active progress calls")
		}
	}
	if len(active) > maxActiveToolProgress {
		return nil, errors.New("too many active progress calls")
	}
	return active, nil
}

func (c *ChatClient) initialProgressCallIDs(snapshot []ToolProgress, reset bool) (map[string]struct{}, error) {
	active := map[string]struct{}{}
	if reset {
		for _, progress := range snapshot {
			if _, ok := active[progress.CallID]; ok {
				return nil, errors.New("duplicate progress call")
			}
			active[progress.CallID] = struct{}{}
		}
		return active, nil
	}
	c.mu.Lock()
	for id := range c.progressCallIDs {
		active[id] = struct{}{}
	}
	c.mu.Unlock()
	return active, nil
}

func applyProgressEvent(active map[string]struct{}, event wireChatEvent) {
	switch event.Type {
	case EventRetry, EventUser, EventMessage, EventError, EventInterrupted, EventTurnCompleted:
		clear(active)
	case EventToolProgress:
		if event.Progress == nil {
			clear(active)
			return
		}
		active[event.Progress.CallID] = struct{}{}
	case EventTool:
		delete(active, event.ProgressCallID)
	case EventReset, EventText, EventTurnMembership, EventThinking, EventNote, EventCompacted, EventUsage, EventKernel, EventGlances, EventInvalidate, EventCommitted, EventShellCommand, EventSideQuestion:
	}
}

// SkillLoad is the skill a user's slash activation loaded.
type SkillLoad = protocol.SkillLoad

// ToolActivity records display-only execution evidence, not model-facing tool output.
type ToolActivity = protocol.ToolActivity

type FileChange struct {
	OldText *string `json:"old_text,omitempty"`
	NewText *string `json:"new_text,omitempty"`
	Path    string  `json:"path"`
	Kind    string  `json:"kind"` // "diff" | "unavailable"
	Diff    string  `json:"diff,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	Added   int     `json:"added,omitempty"`
	Removed int     `json:"removed,omitempty"`
}

// ToolTrace is a cell's trace with its file changes decoded.
type ToolTrace struct {
	Activities []ToolActivity `json:"activities"`
	Changes    []FileChange   `json:"changes"`
	Truncated  bool           `json:"truncated,omitempty"`
}

// ParseToolTrace validates the display evidence encoded in a history or tool event.
func ParseToolTrace(data json.RawMessage) *ToolTrace {
	if len(data) == 0 {
		return nil
	}

	var trace ToolTrace
	if err := json.Unmarshal(data, &trace); err != nil {
		return nil
	}

	if len(trace.Activities) > 64 || len(trace.Changes) > 16 {
		return nil
	}

	for _, act := range trace.Activities {
		if !validToolActivity(act) {
			return nil
		}
	}

	snapshotBytes := 0
	for _, ch := range trace.Changes {
		if !validFileChange(ch, &snapshotBytes) {
			return nil
		}
	}

	return &trace
}

func validToolActivity(act ToolActivity) bool {
	switch act.Kind {
	case "read", "search", "list", "run", "web", "display", "mcp", "cua":
	case "artifact":
		if act.Artifact == nil || act.Artifact.ID == "" || act.Artifact.Version < 1 {
			return false
		}
	case "skill":
		if act.Skill == nil || act.Target == "" {
			return false
		}
	default:
		return false
	}
	// Python bounds these strings by Unicode characters, not UTF-8 bytes.
	return utf8.RuneCountInString(act.Target) <= 1000 && utf8.RuneCountInString(value(act.Detail)) <= 16000 && (act.Ms == nil || *act.Ms >= 0)
}

func validFileChange(ch FileChange, snapshotBytes *int) bool {
	if ch.OldText != nil {
		if len(*ch.OldText) > 128*1024 {
			return false
		}
		*snapshotBytes += len(*ch.OldText)
	}
	if ch.NewText != nil {
		if len(*ch.NewText) > 128*1024 {
			return false
		}
		*snapshotBytes += len(*ch.NewText)
	}
	if *snapshotBytes > 256*1024 || utf8.RuneCountInString(ch.Path) > 1000 {
		return false
	}
	switch ch.Kind {
	case "unavailable":
		return utf8.RuneCountInString(ch.Reason) <= 1000
	case "diff":
		return utf8.RuneCountInString(ch.Diff) <= 16000 && ch.Added >= 0 && ch.Removed >= 0
	default:
		return false
	}
}

type (
	// ToolCodePreview contains the latest bounded window of decoded source code.
	ToolCodePreview = protocol.ProgressPreview
	ToolProgress    = protocol.ToolProgress
)

const maxActiveToolProgress = 32

type EventType string

const (
	EventReset          EventType = "reset"
	EventRetry          EventType = "retry"
	EventText           EventType = "text"
	EventError          EventType = "error"
	EventInterrupted    EventType = "interrupted"
	EventMessage        EventType = "message"
	EventUser           EventType = "user"
	EventTurnMembership EventType = "turn_membership"
	EventTurnCompleted  EventType = "turn_completed"
	EventThinking       EventType = "thinking"
	EventNote           EventType = "note"
	EventCompacted      EventType = "compacted"
	EventToolProgress   EventType = "tool_progress"
	EventTool           EventType = "tool"
	EventUsage          EventType = "usage"
	// EventKernel carries the kernel's job facts after a change; EventGlances
	// carries the extension sidebars. A watching client needs no status read.
	EventKernel     EventType = "kernel"
	EventGlances    EventType = "glances"
	EventInvalidate EventType = "invalidate"
	// EventCommitted says transcript rows up to Seq now cover what was shown.
	EventCommitted    EventType = "committed"
	EventShellCommand EventType = "shell_command"
	EventSideQuestion EventType = "side_question"
)

// Usage is what a provider reported for one call. ObservedAt is when, and
// CacheFade is how CachedPromptTokens fades once the session goes quiet, in
// time order: from each step's At on, a request would read its CachedTokens
// from the provider's cache, nil when that is no longer known.
//
// CacheMissTokens is how much of the previous call's cache this call read
// uncached, when that was more than the provider's rounding explains.
// CacheDriftTokens is the same loss when albedo caused it: the call did not
// repeat the history the previous call sent. Spent is the total cost of every
// call the session made, added up per statement.
type Usage = protocol.Usage

type StreamEvent struct {
	Invalidation *ResourceInvalidation
	Status       *AgentStatus
	// Kernel is the kernel object a kernel event carried, and Glances the
	// sidebar values a glances event carried.
	Kernel       *protocol.Kernel
	Snapshot     *Session
	ShellCommand *ShellCommand
	SideQuestion *SideQuestion
	Receipt      *InputReceipt
	Usage        *Usage
	ToolTrace    *ToolTrace
	// Skill is the skill a user's slash activation loaded.
	Skill           *SkillLoad
	Timestamp       *int64
	ToolArgs        map[string]any
	Progress        *ToolProgress
	MessageID       string
	EntryID         string
	TurnType        string
	Speaker         string
	MailKind        string
	SenderSessionID string
	// MailAnswer marks a child's answer to its parent.
	MailAnswer  bool
	OperationID string
	TurnID      string
	Type        EventType
	Text        string
	// Source is who submitted a user entry; Origin names what wrote a note.
	Source         InputSource
	Origin         string
	Summary        string
	Strategy       string
	ToolName       string
	ToolResult     string
	ToolStatus     string
	ToolTitle      string
	ProgressCallID string
	// Reset is why a reset replaced the history.
	Reset ResetReason
	// Code is the failure code of an error event.
	Code string
	// Outcome is how a turn ended, for a turn_completed event.
	Outcome         TurnOutcome
	ReplacesLiveIDs []string
	Glances         []PageGlance
	ShellCommands   []ShellCommand
	Images          []ImageMetadata
	SubmissionIDs   []string
	Position        int64
	Evicted         int
	// ElapsedMs is how long a replayed thought took, when the daemon timed it.
	ElapsedMs int64
	// Seq is the newest transcript row an EventCommitted covers.
	Seq      int64
	Sequence int64
	// Before and More describe the history a reset or page carried: Before is
	// its first row (the cursor for the next older page), More whether one exists.
	Before          int64
	ReplacesAllLive bool
	ElapsedObserved bool
	More            bool
	// SessionToolCalls is the session's tool result count a live tool event
	// carried, that result included; nil when the daemon sent none.
	SessionToolCalls *int
	// Replayed marks an event from the transcript snapshot that follows a
	// reset: history, which says nothing about what the session does now.
	Replayed       bool
	SnapshotOrigin bool
	// EndsIdleHistory marks the final history summary of an idle reset snapshot.
	EndsIdleHistory bool
}

// InputSource is who submitted a user entry.
type InputSource string

const (
	SourceChat      InputSource = "chat"
	SourceMail      InputSource = "mail"
	SourceWebhook   InputSource = "webhook"
	SourceEvent     InputSource = "event"
	SourceScheduled InputSource = "scheduled"
	SourceContinue  InputSource = "continue"
)

// FromPerson reports whether a person typed the entry. A local echo the
// daemon has not confirmed yet has no source and is a person's.
func (s InputSource) FromPerson() bool {
	return s == "" || s == SourceChat
}

// ResetReason is why the daemon replaced the history a stream had shown.
type ResetReason string

const (
	ResetInitial           ResetReason = "initial"
	ResetGenerationChanged ResetReason = "generation_changed"
	ResetReplayUnavailable ResetReason = "replay_unavailable"
	ResetRecovery          ResetReason = "recovery"
)

// TurnOutcome is how a turn ended. A turn the daemon abandoned reports
// OutcomeFailed.
type TurnOutcome string

const (
	OutcomeCompleted   TurnOutcome = "completed"
	OutcomeInterrupted TurnOutcome = "interrupted"
	OutcomeFailed      TurnOutcome = "failed"
)

// ResourceInvalidation names a resource to read again, and which kind it is.
type ResourceInvalidation struct{ Kind, URL string }

func checkToolProgress(progress ToolProgress) error {
	if progress.CallID == "" || progress.Name == "" || len(progress.Name) > 100 || (progress.Phase != "generating" && progress.Phase != "running") {
		return fieldError("tool progress")
	}
	if title := value(progress.Title); utf8.RuneCountInString(title) > 160 || len(title) > 400 {
		return fieldError("tool progress title")
	}
	preview := value(progress.Preview)
	if preview.OffsetScalars < 0 || utf8.RuneCountInString(preview.Text) > 512 || len(preview.Text) > 2048 {
		return fieldError("tool progress preview")
	}
	return nil
}

func checkProgress(items []ToolProgress) error {
	for _, item := range items {
		if err := checkToolProgress(item); err != nil {
			return err
		}
	}
	return nil
}

// Cost is the amount a provider reported for one call: Usd, and the statement
// that the amount belongs to. The daemon derives both values, so all clients
// show the same amount for the same reason.
type Cost = protocol.Cost

// The statements an amount can belong to: money charged, a plan allowance
// drawn down, or the list price of a call that cost nothing.
const (
	BasisCharged = "charged"
	BasisCounted = "counted"
	BasisListed  = "listed"
)

// FormatCharge writes an amount in the smallest form that keeps its meaning.
// From one dollar up it shows two decimals, from one cent up three decimals,
// and from a ten-thousandth of a dollar up four. An amount below that shows as
// "<$0.0001", so a small amount never shows as $0.00. The amount is shown in
// the currency ALBEDO_CURRENCY names (albedo-suite), with the same cut-offs.
func FormatCharge(usd float64) string {
	amount, symbol := currency.Convert(usd)
	switch {
	case amount >= 1:
		return fmt.Sprintf("%s%.2f", symbol, amount)
	case amount >= 0.01:
		return fmt.Sprintf("%s%.3f", symbol, amount)
	case amount >= 0.0001:
		return fmt.Sprintf("%s%.4f", symbol, amount)
	case amount > 0:
		return "<" + symbol + "0.0001"
	default:
		return symbol + "0"
	}
}

// readableUsage drops a size this client cannot read, which leaves the counts
// as plain numbers rather than losing the event.
func readableUsage(usage Usage) *Usage {
	if usage.Size != nil && checkSize(*usage.Size) != nil {
		usage.Size = nil
	}
	return &usage
}

type wireChatEvent struct {
	StreamEvent

	CallID string
	// Notice marks a message or tool event that names its history entry by
	// EntryID and Position; the batch decoder replaces it with that entry.
	Notice bool
}

var errIgnoredEvent = errors.New("ignored event")

type sessionEventEnvelope struct {
	Type     string          `json:"type"`
	Sequence *int64          `json:"sequence"`
	Data     json.RawMessage `json:"data"`
}

func decodeChatEvent(raw json.RawMessage) (*wireChatEvent, bool, error) {
	var envelope sessionEventEnvelope
	if err := decodeRequired(raw, &envelope, "type", "data"); err != nil {
		return nil, false, err
	}
	return decodeChatEnvelope(envelope, raw)
}

// chatEventDecoder reads one whole event, whose type and sequence
// decodeChatEnvelope checks and fills in.
type chatEventDecoder func(json.RawMessage) (*wireChatEvent, error)

// eventOf decodes an event as its generated type before convert reads it.
func eventOf[Wire, Event any](convert func(Wire) (*Event, error)) func(json.RawMessage) (*Event, error) {
	return func(raw json.RawMessage) (*Event, error) {
		var event Wire
		if err := decodeRequired(raw, &event); err != nil {
			return nil, err
		}
		return convert(event)
	}
}

var chatEventDecoders = map[string]chatEventDecoder{
	"reset":          eventOf(resetEvent),
	"status":         eventOf(statusEvent),
	"input":          eventOf(inputEvent),
	"text":           eventOf(textEvent),
	"thinking":       eventOf(thinkingEvent),
	"message":        eventOf(messageEvent),
	"note":           eventOf(noteEvent),
	"shell_command":  eventOf(shellCommandEvent),
	"side_question":  eventOf(sideQuestionEvent),
	"tool_progress":  decodeToolProgressEvent,
	"tool":           eventOf(toolEvent),
	"usage":          eventOf(usageEvent),
	"kernel":         eventOf(kernelEvent),
	"glances":        eventOf(glancesEvent),
	"committed":      eventOf(committedEvent),
	"turn_completed": eventOf(turnCompletedEvent),
	"retry":          eventOf(retryEvent),
	"compacted":      eventOf(compactedEvent),
	"error":          eventOf(errorEvent),
	"invalidate":     eventOf(invalidateEvent),
	"failure": func(json.RawMessage) (*wireChatEvent, error) {
		return nil, errors.New("failure must be a terminal batch")
	},
}

func decodeChatEnvelope(envelope sessionEventEnvelope, raw json.RawMessage) (*wireChatEvent, bool, error) {
	if envelope.Type == "" || envelope.Data == nil || string(envelope.Data) == "null" {
		return nil, false, fieldError("event")
	}
	if envelope.Type != "reset" && envelope.Type != "failure" && (envelope.Sequence == nil || *envelope.Sequence < 1) {
		return nil, false, fieldError("event sequence")
	}
	decode, ok := chatEventDecoders[envelope.Type]
	if !ok {
		return nil, false, nil
	}
	result, err := decode(raw)
	if errors.Is(err, errIgnoredEvent) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if result.Type == "" {
		result.Type = EventType(envelope.Type)
	}
	result.Sequence = value(envelope.Sequence)
	return result, true, nil
}

func resetEvent(event protocol.ResetEvent) (*wireChatEvent, error) {
	reason := ResetReason(event.Data.Reason)
	switch reason {
	case ResetInitial, ResetGenerationChanged, ResetReplayUnavailable, ResetRecovery:
		return &wireChatEvent{Reset: reason}, nil
	}
	return nil, fieldError("reset reason")
}

func statusEvent(event protocol.SessionStatusEvent) (*wireChatEvent, error) {
	if err := validateSessionStatus(event.Data); err != nil {
		return nil, err
	}
	return &wireChatEvent{Status: new(statusValue(event.Data, protocol.Kernel{}))}, nil
}

func inputEvent(event protocol.SessionInputEvent) (*wireChatEvent, error) {
	input := event.Data.Input
	if err := validInput(input); err != nil {
		return nil, err
	}
	result := &wireChatEvent{Receipt: new(InputReceipt(input)), OperationID: input.ID}
	if input.Turn != nil {
		result.Type = EventTurnMembership
		result.TurnID = input.Turn.ID
		result.SubmissionIDs = []string{input.ID}
	}
	return result, nil
}

func textEvent(event protocol.SessionTextEvent) (*wireChatEvent, error) {
	return liveTextEvent(event.Data.RunID, event.Data.MessageID, event.Data.Text)
}

func thinkingEvent(event protocol.SessionThinkingEvent) (*wireChatEvent, error) {
	result, err := liveTextEvent(event.Data.RunID, event.Data.MessageID, event.Data.Text)
	if err == nil && event.Data.ElapsedMs != nil {
		result.ElapsedMs, result.ElapsedObserved = *event.Data.ElapsedMs, true
	}
	return result, err
}

func liveTextEvent(runID, messageID, text string) (*wireChatEvent, error) {
	if runID == "" || messageID == "" {
		return nil, fieldError("message identity")
	}
	return &wireChatEvent{Text: text, TurnID: runID, MessageID: messageID}, nil
}

func messageEvent(event protocol.SessionMessageEvent) (*wireChatEvent, error) {
	data := event.Data
	if data.EntryID == "" || data.Position < 1 || data.Kind == "" {
		return nil, fieldError("message event")
	}
	if data.Kind == "continuation" {
		return nil, errIgnoredEvent
	}
	return &wireChatEvent{EntryID: data.EntryID, Position: data.Position, ReplacesLiveIDs: data.ReplacesLiveIDs, Notice: true}, nil
}

func noteEvent(event protocol.SessionNoteEvent) (*wireChatEvent, error) {
	return &wireChatEvent{Text: event.Data.Text, Origin: event.Data.Origin}, nil
}

func shellCommandEvent(event protocol.SessionShellCommandEvent) (*wireChatEvent, error) {
	return &wireChatEvent{ShellCommand: &event.Data.ShellCommand}, validShellCommand(event.Data.ShellCommand)
}

func sideQuestionEvent(event protocol.SessionSideQuestionEvent) (*wireChatEvent, error) {
	return &wireChatEvent{SideQuestion: &event.Data.SideQuestion}, validSideQuestion(event.Data.SideQuestion)
}

// decodeToolProgressEvent bounds the event before decoding it. A null progress
// clears the current live progress.
func decodeToolProgressEvent(raw json.RawMessage) (*wireChatEvent, error) {
	if len(raw) > 8192 {
		return nil, errors.New("tool_progress exceeds 8 KiB")
	}
	return eventOf(func(event protocol.SessionToolProgressEvent) (*wireChatEvent, error) {
		if event.Data.Progress == nil {
			return &wireChatEvent{}, nil
		}
		return &wireChatEvent{Progress: event.Data.Progress}, checkToolProgress(*event.Data.Progress)
	})(raw)
}

func toolEvent(event protocol.SessionToolEvent) (*wireChatEvent, error) {
	data := event.Data
	if data.EntryID == "" || data.Position < 1 || data.ToolCallID == "" || data.ProgressCallID == "" {
		return nil, fieldError("tool identity")
	}
	if data.Status != "completed" && data.Status != "failed" {
		return nil, fieldError("tool status")
	}
	return &wireChatEvent{EntryID: data.EntryID, Position: data.Position, ProgressCallID: data.ProgressCallID, ToolStatus: data.Status, CallID: data.ToolCallID, Notice: true, SessionToolCalls: intPointer(data.SessionToolCalls)}, nil
}

func usageEvent(event protocol.SessionUsageEvent) (*wireChatEvent, error) {
	return &wireChatEvent{Usage: readableUsage(event.Data)}, nil
}

func kernelEvent(event protocol.SessionKernelEvent) (*wireChatEvent, error) {
	return &wireChatEvent{Kernel: &event.Data.Kernel}, nil
}

func glancesEvent(event protocol.SessionGlancesEvent) (*wireChatEvent, error) {
	if len(event.Data.Glances) > 16 {
		return nil, fieldError("glances")
	}
	return &wireChatEvent{Glances: sortedGlances(event.Data.Glances)}, nil
}

func committedEvent(event protocol.SessionCommittedEvent) (*wireChatEvent, error) {
	data := event.Data
	if data.HighWater < 0 {
		return nil, fieldError("history high water")
	}
	if len(data.ReplacesLiveIDs) > 256 || slices.Contains(data.ReplacesLiveIDs, "") {
		return nil, fieldError("live replacement identities")
	}
	return &wireChatEvent{Seq: data.HighWater, ReplacesLiveIDs: data.ReplacesLiveIDs, ReplacesAllLive: data.ReplacesAllLive}, nil
}

func turnCompletedEvent(event protocol.SessionTurnCompletedEvent) (*wireChatEvent, error) {
	data := event.Data
	if data.RunID == "" {
		return nil, fieldError("turn completion")
	}
	outcome := TurnOutcome(data.State)
	switch data.State {
	case "completed", "interrupted", "failed":
	case "abandoned":
		outcome = OutcomeFailed
	default:
		return nil, fieldError("turn state")
	}
	reason := value(data.Outcome)
	return &wireChatEvent{TurnID: data.RunID, SubmissionIDs: data.InputIDs, Outcome: outcome, Code: reason.Code, Text: reason.Detail}, nil
}

func retryEvent(event protocol.SessionRetryEvent) (*wireChatEvent, error) {
	return &wireChatEvent{TurnID: event.Data.RunID, Text: event.Data.Reason.Detail}, nil
}

func compactedEvent(event protocol.SessionCompactedEvent) (*wireChatEvent, error) {
	return &wireChatEvent{Evicted: int(event.Data.EvictedEntries), Summary: event.Data.Summary, Strategy: value(event.Data.Strategy)}, nil
}

func errorEvent(event protocol.SessionErrorEvent) (*wireChatEvent, error) {
	data := event.Data
	if data.Code == "history_publication_failed" {
		return nil, &APIError{StatusCode: 503, Code: data.Code, Message: data.Message}
	}
	return &wireChatEvent{Text: data.Message, TurnID: value(data.RunID), Code: data.Code}, nil
}

func invalidateEvent(event protocol.SessionInvalidateEvent) (*wireChatEvent, error) {
	resources := ResourceInvalidation{Kind: event.Data.Kind, URL: event.Data.URL}
	switch resources.Kind {
	case "session", "settings", "catalog", "context", "extension", "compaction":
	default:
		return nil, fieldError("invalidation kind")
	}
	if !strings.HasPrefix(resources.URL, "/") || strings.HasPrefix(resources.URL, "//") {
		return nil, fieldError("invalidation URL")
	}
	return &wireChatEvent{Invalidation: &resources}, nil
}

func validateActiveOutput(session string, outputs []protocol.ActiveOutput) error {
	if outputs == nil || len(outputs) > 256 {
		return fieldError("active output")
	}
	seen := map[string]bool{}
	var total int64
	inlineBytes := 0
	for _, output := range outputs {
		if seen[output.MessageID] || !validActiveOutputDescriptor(output) {
			return fieldError("active output descriptor")
		}
		seen[output.MessageID] = true
		total += output.Bytes
		if output.Bytes > 64*1024*1024 || total > 64*1024*1024 {
			return fieldError("active output size")
		}
		if output.Text != nil {
			inlineBytes += inlineOutputSize(*output.Text)
			if inlineBytes > 64*1024 {
				return fieldError("active output inline size")
			}
			if !utf8.ValidString(*output.Text) || int64(len(*output.Text)) != output.Bytes {
				return fieldError("active output text")
			}
			continue
		}
		if !validActiveOutputReference(session, output) {
			return fieldError("active output reference")
		}
	}
	return nil
}

func validActiveOutputDescriptor(output protocol.ActiveOutput) bool {
	return output.MessageID != "" && output.RunID != "" && output.Bytes >= 0 &&
		(output.Kind == "text" || output.Kind == "thinking") &&
		(output.Text == nil) != (output.Reference == nil) &&
		value(output.ElapsedMs) >= 0
}

func validActiveOutputReference(session string, output protocol.ActiveOutput) bool {
	parsed, err := url.Parse(output.Reference.URL)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" || parsed.Query().Get("snapshot") == "" {
		return false
	}
	name, ok := strings.CutPrefix(parsed.Path, "/sessions/"+url.PathEscape(session)+"/active-output/")
	return ok && name != "" && !strings.Contains(name, "/") && output.Reference.Field == output.Kind && output.Reference.Bytes == output.Bytes
}

// The daemon budgets the UTF-8 contents of JSON strings, including JSON
// escapes but excluding delimiters. It does not HTML-escape markup.
func inlineOutputSize(text string) int {
	size := len(text)
	for i := range len(text) {
		switch text[i] {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			size++
		default:
			if text[i] < 0x20 {
				size += 5
			}
		}
	}
	return size
}

type stagedActiveOutput struct {
	output protocol.ActiveOutput
	offset int64
}
type activeOutputStage struct {
	file    *os.File
	outputs []stagedActiveOutput
}

func (stage *activeOutputStage) close() {
	if stage != nil && stage.file != nil {
		name := stage.file.Name()
		_ = stage.file.Close()
		_ = os.Remove(name)
	}
}

// Validate and stage complete prefixes before replacing any visible state. Large
// prefixes stay on disk rather than accumulating in the pending event batch.
func stageActiveOutput(ctx context.Context, conn *Connection, outputs []protocol.ActiveOutput) (*activeOutputStage, error) {
	stage := &activeOutputStage{}
	if len(outputs) == 0 {
		return stage, nil
	}
	offset := int64(0)
	for _, output := range outputs {
		stage.outputs = append(stage.outputs, stagedActiveOutput{output: output, offset: offset})
		if output.Reference == nil {
			continue
		}
		if stage.file == nil {
			file, err := os.CreateTemp("", "albedo-active-output-*")
			if err != nil {
				return nil, err
			}
			stage.file = file
		}
		if err := stage.readReference(ctx, conn, output); err != nil {
			stage.close()
			return nil, err
		}
		offset += output.Bytes
	}
	return stage, nil
}

func (stage *activeOutputStage) readReference(ctx context.Context, conn *Connection, output protocol.ActiveOutput) error {
	route, _ := url.Parse(output.Reference.URL)
	reader := &activeOutputReferenceReader{
		stage:     stage,
		contentID: route.Path[strings.LastIndex(route.Path, "/")+1:],
		output:    output,
	}
	query := route.Query()
	for page, err := range pages(func(next *string) (protocol.EntryContentPage, *string, error) {
		if next != nil {
			query.Set("next", *next)
		}
		route.RawQuery = query.Encode()
		page, err := requestJSON[protocol.EntryContentPage](ctx, conn, operation{Name: "read active output", Path: route.String(), Policy: readRecovery})
		return page, page.Next, err
	}) {
		if err != nil {
			return err
		}
		if err := reader.consumePage(page); err != nil {
			return err
		}
	}
	return nil
}

type activeOutputReferenceReader struct {
	stage     *activeOutputStage
	contentID string
	output    protocol.ActiveOutput
	offset    int64
	complete  bool
}

func (reader *activeOutputReferenceReader) consumePage(page protocol.EntryContentPage) error {
	if page.EntryID != reader.contentID || len(page.Parts) == 0 || reader.complete {
		return fieldError("active output content identity")
	}
	for _, part := range page.Parts {
		if err := reader.consumePart(part); err != nil {
			return err
		}
	}
	if page.Next == nil && (!reader.complete || reader.offset != reader.output.Bytes) {
		return fieldError("active output content completeness")
	}
	if page.Next != nil && reader.complete {
		return fieldError("active output content completeness")
	}
	return nil
}

func (reader *activeOutputReferenceReader) consumePart(part protocol.ContentPart) error {
	invalidPart := part.Field != reader.output.Kind ||
		part.Encoding != "utf8" ||
		part.OffsetBytes != reader.offset ||
		!utf8.ValidString(part.Text) ||
		reader.complete ||
		(part.Text == "" && !part.Complete)
	if invalidPart {
		return fieldError("active output content offset")
	}
	reader.offset += int64(len(part.Text))
	if reader.offset > reader.output.Bytes {
		return fieldError("active output content cutoff")
	}
	if _, err := io.WriteString(reader.stage.file, part.Text); err != nil {
		return err
	}
	reader.complete = part.Complete
	return nil
}

func (stage *activeOutputStage) deliver(ctx context.Context, onEvent func(StreamEvent) error) error {
	if stage == nil {
		return nil
	}
	for _, item := range stage.outputs {
		if err := stage.deliverItem(ctx, item, onEvent); err != nil {
			return err
		}
	}
	return nil
}

func (stage *activeOutputStage) deliverItem(ctx context.Context, item stagedActiveOutput, onEvent func(StreamEvent) error) error {
	reader := bufio.NewReader(stage.openItemReader(item))
	var chunk strings.Builder
	for {
		char, size, done, err := readActiveOutputRune(ctx, reader)
		if err != nil {
			return err
		}
		if done {
			break
		}
		if chunk.Len()+size > 64*1024 {
			if err := emitActiveOutputChunk(item.output, &chunk, false, onEvent); err != nil {
				return err
			}
		}
		chunk.WriteRune(char)
	}
	return emitActiveOutputChunk(item.output, &chunk, true, onEvent)
}

func (stage *activeOutputStage) openItemReader(item stagedActiveOutput) io.Reader {
	if item.output.Text != nil {
		return strings.NewReader(*item.output.Text)
	}
	return io.NewSectionReader(stage.file, item.offset, item.output.Bytes)
}

func readActiveOutputRune(ctx context.Context, reader *bufio.Reader) (rune, int, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, false, err
	}
	char, size, err := reader.ReadRune()
	if errors.Is(err, io.EOF) {
		return 0, 0, true, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	if char == utf8.RuneError && size == 1 {
		return 0, 0, false, fieldError("active output UTF-8")
	}
	return char, size, false, nil
}

func emitActiveOutputChunk(output protocol.ActiveOutput, chunk *strings.Builder, final bool, onEvent func(StreamEvent) error) error {
	event := StreamEvent{
		Type:           EventType(output.Kind),
		Text:           chunk.String(),
		MessageID:      output.MessageID,
		TurnID:         output.RunID,
		SnapshotOrigin: true,
	}
	if final && output.ElapsedMs != nil {
		event.ElapsedMs = *output.ElapsedMs
		event.ElapsedObserved = true
	}
	if err := onEvent(event); err != nil {
		return err
	}
	chunk.Reset()
	return nil
}
