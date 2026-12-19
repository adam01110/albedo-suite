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
	events = append(events, wireChatEvent{Type: EventUsage, Usage: usageValue(snapshot.wire.Usage), Replayed: true, EndsIdleHistory: snapshot.Status.Idle})
	current, progressEvents, err := decodeSnapshotProgress(snapshot.wire.CurrentProgress)
	if err != nil {
		return 0, nil, nil, nil, err
	}
	events = append(events, progressEvents...)
	return snapshot.wire.Cursor.Sequence, events, current, snapshot.wire.ActiveOutput, nil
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

func decodeSnapshotProgress(items []protocol.ToolProgress) ([]ToolProgress, []wireChatEvent, error) {
	var current []ToolProgress
	var events []wireChatEvent
	for _, progress := range items {
		parsed, err := validateToolProgress(progress)
		if err != nil || parsed == nil {
			return nil, nil, streamFailure(StreamProtocol, fieldError("current progress"))
		}
		current = append(current, *parsed)
		events = append(events, wireChatEvent{Type: EventToolProgress, Progress: parsed})
	}
	return current, events, nil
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
		event, keep, err := c.decodeStreamEnvelope(envelope, len(raw))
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
	err := walkPages(func(next *string) (protocol.HistoryPage, *string, error) {
		if len(seen) == len(needed) {
			return protocol.HistoryPage{}, nil, nil
		}
		if next != nil {
			params = protocol.GetHistoryParams{Next: next, Limit: new(int64(200))}
		}
		page, err := readHistory(ctx, c.conn, c.agentID, params)
		if err != nil {
			return page, nil, err
		}
		if len(page.Items) > 0 && page.Items[len(page.Items)-1].Position > maxPos {
			return page, nil, nil
		}
		return page, page.Newer, nil
	}, func(page protocol.HistoryPage) error {
		entries, err := decodeHistoryEntries(page.Items)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if needed[entry.wire.ID] && !seen[entry.wire.ID] {
				seen[entry.wire.ID] = true
				matched = append(matched, entry)
			}
		}
		return nil
	}, "repeated history page")
	if err != nil {
		return nil, classifyStreamFailure(err)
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

func (c *ChatClient) decodeStreamEnvelope(envelope sessionEventEnvelope, rawLen int) (*wireChatEvent, bool, error) {
	event, keep, err := decodeChatEnvelope(envelope, rawLen)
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

// ArtifactActivity identifies an artifact version shown by a tool.
type ArtifactActivity struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

// SkillActivity is where the skill a "skill" activity loaded was found.
type SkillActivity struct {
	Scope  string `json:"scope"` // "workspace" | "user" | "built-in"
	Source string `json:"source"`
}

// SkillLoad is the skill a user's slash activation loaded.
type SkillLoad struct {
	Name   string `json:"name"`
	Scope  string `json:"scope"`
	Source string `json:"source"`
}

// ToolActivity records display-only execution evidence, not model-facing tool output.
type ToolActivity struct {
	Artifact *ArtifactActivity `json:"artifact,omitempty"`
	Skill    *SkillActivity    `json:"skill,omitempty"`
	// MS and OK are how long the call took and whether it worked, when it
	// ended before its cell did; nil otherwise.
	MS     *int64 `json:"ms,omitempty"`
	OK     *bool  `json:"ok,omitempty"`
	Kind   string `json:"kind"` // "read" | "search" | "list" | "run" | "web" | "display" | "mcp" | "cua" | "artifact" | "skill"
	Target string `json:"target"`
	// Title and Description are the display() metadata; they are separate from content.
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// Detail is the markdown a web search answered with or display() showed; empty otherwise.
	Detail string `json:"detail,omitempty"`
}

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
	return utf8.RuneCountInString(act.Target) <= 1000 && utf8.RuneCountInString(act.Detail) <= 16000 && (act.MS == nil || *act.MS >= 0)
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

// ToolCodePreview contains the latest bounded window of decoded source code.
type ToolCodePreview struct {
	Text   string `json:"text"`
	Offset int    `json:"offset"`
}

type ToolProgress struct {
	Code       *ToolCodePreview `json:"code,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	CallID     string           `json:"call_id"`
	Name       string           `json:"name"`
	Phase      string           `json:"phase"` // "generating" | "running"
	Title      string           `json:"title,omitempty"`
}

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

type Usage struct {
	SessionCostUSD     *float64 `json:"sessionCostUSD,omitempty"`
	RecordedAt         *int64   `json:"recordedAt,omitempty"`
	PromptTokens       *int     `json:"promptTokens,omitempty"`
	CachedPromptTokens *int     `json:"cachedPromptTokens,omitempty"`
	CacheWriteTokens   *int     `json:"cacheWriteTokens,omitempty"`
	CompletionTokens   *int     `json:"completionTokens,omitempty"`
	TotalTokens        *int     `json:"totalTokens,omitempty"`
	ElapsedMs          *float64 `json:"elapsedMs,omitempty"`
	TokensPerSecond    *float64 `json:"tokensPerSecond,omitempty"`
	// CacheMissTokens is how much of the previous call's cache this call read
	// uncached, when that was more than the provider's rounding explains.
	CacheMissTokens *int `json:"cacheMissTokens,omitempty"`
	// CacheDriftTokens is the same loss when albedo caused it: the call did not
	// repeat the history the previous call sent.
	CacheDriftTokens *int `json:"cacheDriftTokens,omitempty"`
	// Spent is the total cost of every call the session made, added up per
	// statement. The figure for one call stays in the request ledger.
	Spent *Cost `json:"spent,omitempty"`
	// Size is set when the token counts are a strategy's size for a request no
	// call has measured yet, as after a compaction, and not one call's own
	// report. It says how much of them was measured and how much estimated.
	Size  *Size  `json:"size,omitempty"`
	Model string `json:"model,omitempty"`
	// CacheFade is how CachedPromptTokens fades once the session goes quiet,
	// in time order.
	CacheFade []CacheStep `json:"cacheFade,omitempty"`
}

// CacheStep says that from At (unix ms) on, a request would read Cached
// tokens from the provider's cache; nil when that is no longer known.
type CacheStep struct {
	Cached *int  `json:"cached,omitempty"`
	At     int64 `json:"at"`
}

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
	OperationID     string
	TurnID          string
	Type            EventType
	Text            string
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

type ResourceInvalidation struct {
	URL                                                        string
	Session, Settings, Catalog, Context, Extension, Compaction bool
}

// decodeToolProgress validates the normalized progress object before delivery.
// A null value clears the current live progress and reports ok == false.
func decodeToolProgress(raw json.RawMessage) (*ToolProgress, bool, error) {
	if string(raw) == "null" {
		return nil, false, nil
	}
	if len(raw) > 8192 {
		return nil, false, errors.New("tool progress exceeds 8 KiB")
	}
	var wire protocol.ToolProgress
	if err := decodeRequired(raw, &wire); err != nil {
		return nil, false, err
	}
	progress, err := validateToolProgress(wire)
	if err != nil {
		return nil, false, err
	}
	return progress, true, nil
}

func validateToolProgress(wire protocol.ToolProgress) (*ToolProgress, error) {
	if wire.CallID == "" || wire.Name == "" || len(wire.Name) > 100 || (wire.Phase != "generating" && wire.Phase != "running") {
		return nil, fieldError("tool progress")
	}
	if wire.Title != nil && (utf8.RuneCountInString(*wire.Title) > 160 || len(*wire.Title) > 400) {
		return nil, fieldError("tool progress title")
	}
	preview := value(wire.Preview)
	if preview.OffsetScalars < 0 || utf8.RuneCountInString(preview.Text) > 512 || len(preview.Text) > 2048 {
		return nil, fieldError("tool progress preview")
	}
	return progressValue(wire), nil
}

func progressValue(wire protocol.ToolProgress) *ToolProgress {
	progress := &ToolProgress{CallID: wire.CallID, ToolCallID: value(wire.ToolCallID), Name: wire.Name, Phase: wire.Phase, Title: value(wire.Title)}
	preview := value(wire.Preview)
	if preview.Text != "" || preview.OffsetScalars > 0 {
		progress.Code = &ToolCodePreview{Text: preview.Text, Offset: int(preview.OffsetScalars)}
	}
	return progress
}

// Cost is the amount a provider reported for one call: Usd, and the statement
// that the amount belongs to. The daemon derives both values, so all clients
// show the same amount for the same reason.
type Cost struct {
	Basis string  `json:"basis"`
	Usd   float64 `json:"usd"`
}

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

func costValue(wire *protocol.Cost) *Cost {
	if wire == nil {
		return nil
	}
	return &Cost{Usd: wire.Usd, Basis: wire.Basis}
}

func usageValue(wire protocol.Usage) *Usage {
	usage := &Usage{SessionCostUSD: wire.SessionCostUsd, Model: value(wire.Model), PromptTokens: intPointer(wire.PromptTokens), CachedPromptTokens: intPointer(wire.CachedPromptTokens), CacheWriteTokens: intPointer(wire.CacheWriteTokens), CompletionTokens: intPointer(wire.CompletionTokens), TotalTokens: intPointer(wire.TotalTokens), ElapsedMs: wire.ElapsedMs, TokensPerSecond: wire.TokensPerSecond, CacheMissTokens: intPointer(wire.CacheMissTokens), CacheDriftTokens: intPointer(wire.CacheDriftTokens), Spent: costValue(wire.Spent)}
	if wire.ObservedAt != nil {
		usage.RecordedAt = timestampMilliseconds(*wire.ObservedAt)
	}
	if wire.Size != nil {
		// A size this client cannot read leaves the counts as plain numbers,
		// as before the daemon reported one, rather than losing the event.
		if size, err := sizeOf(*wire.Size); err == nil {
			usage.Size = &size
		}
	}
	for _, step := range wire.CacheFade {
		if at := timestampMilliseconds(step.At); at != nil {
			usage.CacheFade = append(usage.CacheFade, CacheStep{At: *at, Cached: intPointer(step.CachedTokens)})
		}
	}
	return usage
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
	return decodeChatEnvelope(envelope, len(raw))
}

type chatEventDecoder func(sessionEventEnvelope, int) (*wireChatEvent, error)

var chatEventDecoders = map[string]chatEventDecoder{
	"reset":          decodeResetEvent,
	"status":         decodeStatusEvent,
	"input":          decodeInputEvent,
	"text":           decodeLiveTextEvent,
	"thinking":       decodeLiveTextEvent,
	"message":        decodeMessageEvent,
	"note":           decodeNoteEvent,
	"shell_command":  decodeShellCommandEvent,
	"side_question":  decodeSideQuestionEvent,
	"tool_progress":  decodeToolProgressEvent,
	"tool":           decodeToolEvent,
	"usage":          decodeUsageEvent,
	"kernel":         decodeKernelEvent,
	"glances":        decodeGlancesEvent,
	"committed":      decodeCommittedEvent,
	"turn_completed": decodeTurnCompletedEvent,
	"retry":          decodeRetryEvent,
	"compacted":      decodeCompactedEvent,
	"error":          decodeErrorEvent,
	"invalidate":     decodeInvalidateEvent,
	"failure": func(sessionEventEnvelope, int) (*wireChatEvent, error) {
		return nil, errors.New("failure must be a terminal batch")
	},
}

func decodeChatEnvelope(envelope sessionEventEnvelope, wireBytes int) (*wireChatEvent, bool, error) {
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
	result, err := decode(envelope, wireBytes)
	if errors.Is(err, errIgnoredEvent) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	result.Sequence = value(envelope.Sequence)
	return result, true, nil
}

func decodeResetEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		Reason ResetReason `json:"reason"`
	}
	if err := decodeRequired(envelope.Data, &data, "reason"); err != nil {
		return nil, err
	}
	switch data.Reason {
	case ResetInitial, ResetGenerationChanged, ResetReplayUnavailable, ResetRecovery:
		return &wireChatEvent{Type: EventType(envelope.Type), Reset: data.Reason}, nil
	default:
		return nil, fieldError("reset reason")
	}
}

func decodeStatusEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data protocol.SessionStatus
	if err := decodeRequired(envelope.Data, &data); err != nil {
		return nil, err
	}
	if err := validateSessionStatus(data); err != nil {
		return nil, err
	}
	status := statusValue(data, protocol.Kernel{})
	return &wireChatEvent{Type: EventType(envelope.Type), Status: &status}, nil
}

func decodeInputEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		Input protocol.Input `json:"input"`
	}
	if err := decodeRequired(envelope.Data, &data, "input"); err != nil {
		return nil, err
	}
	if err := validInput(data.Input); err != nil {
		return nil, err
	}
	receipt := InputReceipt(data.Input)
	event := StreamEvent{Type: EventType(envelope.Type), Receipt: &receipt, OperationID: data.Input.ID}
	if data.Input.Turn != nil {
		event.Type = EventTurnMembership
		event.TurnID = data.Input.Turn.ID
		event.SubmissionIDs = []string{data.Input.ID}
	}
	return &wireChatEvent{StreamEvent: event}, nil
}

func decodeLiveTextEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		RunID     string `json:"run_id"`
		MessageID string `json:"message_id"`
		ElapsedMs *int64 `json:"elapsed_ms"`
		Text      string `json:"text"`
	}
	if err := decodeRequired(envelope.Data, &data, "run_id", "message_id", "text"); err != nil {
		return nil, err
	}
	if data.RunID == "" || data.MessageID == "" {
		return nil, fieldError("message identity")
	}
	event := StreamEvent{Type: EventType(envelope.Type), Text: data.Text, TurnID: data.RunID, MessageID: data.MessageID}
	if data.ElapsedMs != nil {
		event.ElapsedMs = *data.ElapsedMs
		event.ElapsedObserved = true
	}
	return &wireChatEvent{StreamEvent: event}, nil
}

func decodeMessageEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		EntryID         string   `json:"entry_id"`
		Position        *int64   `json:"position"`
		Kind            string   `json:"kind"`
		ReplacesLiveIDs []string `json:"replaces_live_ids"`
	}
	if err := decodeRequired(envelope.Data, &data, "entry_id", "position", "kind", "replaces_live_ids"); err != nil {
		return nil, err
	}
	if data.EntryID == "" || data.Position == nil || *data.Position < 1 || data.Kind == "" || data.ReplacesLiveIDs == nil {
		return nil, fieldError("message event")
	}
	if data.Kind == "continuation" {
		return nil, errIgnoredEvent
	}
	return &wireChatEvent{
		Type:            EventMessage,
		EntryID:         data.EntryID,
		Position:        *data.Position,
		ReplacesLiveIDs: data.ReplacesLiveIDs,
		Notice:          true,
	}, nil
}

func decodeNoteEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		Text   string `json:"text"`
		Origin string `json:"origin"`
	}
	if err := decodeRequired(envelope.Data, &data, "origin", "text"); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Text: data.Text, Origin: data.Origin}, nil
}

func decodeShellCommandEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		ShellCommand ShellCommand `json:"shell_command"`
	}
	if err := decodeRequired(envelope.Data, &data, "shell_command"); err != nil {
		return nil, err
	}
	if err := validShellCommand(data.ShellCommand); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventShellCommand, ShellCommand: &data.ShellCommand}, nil
}

func decodeSideQuestionEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		SideQuestion SideQuestion `json:"side_question"`
	}
	if err := decodeRequired(envelope.Data, &data, "side_question"); err != nil {
		return nil, err
	}
	if err := validSideQuestion(data.SideQuestion); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventSideQuestion, SideQuestion: &data.SideQuestion}, nil
}

func decodeToolProgressEvent(envelope sessionEventEnvelope, wireBytes int) (*wireChatEvent, error) {
	if wireBytes > 8192 {
		return nil, errors.New("tool_progress exceeds 8 KiB")
	}
	var data struct {
		Progress json.RawMessage `json:"progress"`
	}
	if err := decodeRequired(envelope.Data, &data, "progress"); err != nil {
		return nil, err
	}
	progress, _, err := decodeToolProgress(data.Progress)
	if err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Progress: progress}, nil
}

func decodeToolEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		EntryID        string `json:"entry_id"`
		Position       *int64 `json:"position"`
		ToolCallID     string `json:"tool_call_id"`
		ProgressCallID string `json:"progress_call_id"`
		Status         string `json:"status"`
		// SessionToolCalls is the suite's session tool result count.
		SessionToolCalls *int64 `json:"session_tool_calls"`
	}
	if err := decodeRequired(envelope.Data, &data, "entry_id", "position", "tool_call_id", "progress_call_id", "status"); err != nil {
		return nil, err
	}
	if data.EntryID == "" || data.Position == nil || *data.Position < 1 || data.ToolCallID == "" || data.ProgressCallID == "" {
		return nil, fieldError("tool identity")
	}
	if data.Status != "completed" && data.Status != "failed" {
		return nil, fieldError("tool status")
	}
	return &wireChatEvent{
		Type:           EventTool,
		EntryID:        data.EntryID,
		Position:       *data.Position,
		ProgressCallID: data.ProgressCallID,
		ToolStatus:     data.Status,
		CallID:         data.ToolCallID,
		Notice:         true,

		SessionToolCalls: intPointer(data.SessionToolCalls),
	}, nil
}

func decodeUsageEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data protocol.Usage
	if err := decodeRequired(envelope.Data, &data); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Usage: usageValue(data)}, nil
}

func decodeKernelEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		Kernel protocol.Kernel `json:"kernel"`
	}
	if err := decodeRequired(envelope.Data, &data, "kernel"); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Kernel: &data.Kernel}, nil
}

func decodeGlancesEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		Glances []protocol.Glance `json:"glances"`
	}
	if err := decodeRequired(envelope.Data, &data, "glances"); err != nil {
		return nil, err
	}
	if len(data.Glances) > 16 {
		return nil, fieldError("glances")
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Glances: glancesValue(data.Glances)}, nil
}

func decodeCommittedEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		HighWater       int64    `json:"high_water"`
		ReplacesLiveIDs []string `json:"replaces_live_ids"`
		ReplacesAllLive bool     `json:"replaces_all_live"`
	}
	if err := decodeRequired(envelope.Data, &data, "high_water", "replaces_live_ids", "replaces_all_live"); err != nil {
		return nil, err
	}
	if data.HighWater < 0 {
		return nil, fieldError("history high water")
	}
	if data.ReplacesLiveIDs == nil || len(data.ReplacesLiveIDs) > 256 {
		return nil, fieldError("live replacement identities")
	}
	if slices.Contains(data.ReplacesLiveIDs, "") {
		return nil, fieldError("live replacement identity")
	}
	return &wireChatEvent{
		Type:            EventType(envelope.Type),
		Seq:             data.HighWater,
		ReplacesLiveIDs: data.ReplacesLiveIDs,
		ReplacesAllLive: data.ReplacesAllLive,
	}, nil
}

func decodeTurnCompletedEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		RunID      string               `json:"run_id"`
		State      string               `json:"state"`
		InputIDs   []string             `json:"input_ids"`
		InputCount int64                `json:"input_count"`
		Truncated  bool                 `json:"truncated"`
		Outcome    *protocol.SafeReason `json:"outcome"`
	}
	if err := decodeRequired(envelope.Data, &data, "run_id", "state", "input_ids", "input_count", "truncated"); err != nil {
		return nil, err
	}
	if data.RunID == "" || data.InputIDs == nil {
		return nil, fieldError("turn completion")
	}
	event := StreamEvent{Type: EventType(envelope.Type), TurnID: data.RunID, SubmissionIDs: data.InputIDs}
	if data.Outcome != nil {
		event.Code = data.Outcome.Code
		event.Text = data.Outcome.Detail
	}
	switch data.State {
	case "completed":
		event.Outcome = OutcomeCompleted
	case "interrupted":
		event.Outcome = OutcomeInterrupted
	case "failed", "abandoned":
		event.Outcome = OutcomeFailed
	default:
		return nil, fieldError("turn state")
	}
	return &wireChatEvent{StreamEvent: event}, nil
}

func decodeRetryEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		RunID  string              `json:"run_id"`
		Reason protocol.SafeReason `json:"reason"`
	}
	if err := decodeRequired(envelope.Data, &data, "run_id", "attempt", "reason", "delay_ms"); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), TurnID: data.RunID, Text: data.Reason.Detail}, nil
}

func decodeCompactedEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data protocol.CompactionObservation
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return nil, err
	}
	return &wireChatEvent{
		Type:     EventType(envelope.Type),
		Evicted:  int(data.EvictedEntries),
		Summary:  data.Summary,
		Strategy: value(data.Strategy),
	}, nil
}

func decodeErrorEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		RunID   *string `json:"run_id"`
		Code    string  `json:"code"`
		Message string  `json:"message"`
	}
	if err := decodeRequired(envelope.Data, &data, "run_id", "code", "message"); err != nil {
		return nil, err
	}
	if data.Code == "history_publication_failed" {
		return nil, &APIError{StatusCode: 503, Code: data.Code, Message: data.Message}
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Text: data.Message, TurnID: value(data.RunID), Code: data.Code}, nil
}

func decodeInvalidateEvent(envelope sessionEventEnvelope, _ int) (*wireChatEvent, error) {
	var data struct {
		Kind string `json:"kind"`
		URL  string `json:"url"`
	}
	if err := decodeRequired(envelope.Data, &data, "kind", "url"); err != nil {
		return nil, err
	}
	resources := ResourceInvalidation{URL: data.URL}
	switch data.Kind {
	case "session":
		resources.Session = true
	case "settings":
		resources.Settings = true
	case "catalog":
		resources.Catalog = true
	case "context":
		resources.Context = true
	case "extension":
		resources.Extension = true
	case "compaction":
		resources.Compaction = true
	default:
		return nil, fieldError("invalidation kind")
	}
	if !strings.HasPrefix(data.URL, "/") || strings.HasPrefix(data.URL, "//") {
		return nil, fieldError("invalidation URL")
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Invalidation: &resources}, nil
}

func validateActiveOutput(session string, outputs []protocol.ActiveOutput) error {
	if outputs == nil || len(outputs) > 256 {
		return fieldError("active output")
	}
	seen := map[string]bool{}
	var total int64
	inlineBytes := 0
	for _, output := range outputs {
		if err := validateActiveOutputDescriptor(output, seen); err != nil {
			return err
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
		if err := validateActiveOutputReference(session, output); err != nil {
			return err
		}
	}
	return nil
}

func validateActiveOutputDescriptor(output protocol.ActiveOutput, seen map[string]bool) error {
	if output.MessageID == "" || output.RunID == "" || seen[output.MessageID] || output.Bytes < 0 {
		return fieldError("active output descriptor")
	}
	if output.Kind != "text" && output.Kind != "thinking" {
		return fieldError("active output descriptor")
	}
	if (output.Text == nil) == (output.Reference == nil) {
		return fieldError("active output descriptor")
	}
	if output.ElapsedMs != nil && *output.ElapsedMs < 0 {
		return fieldError("active output descriptor")
	}
	return nil
}

func validateActiveOutputReference(session string, output protocol.ActiveOutput) error {
	reference := output.Reference
	parsed, err := url.Parse(reference.URL)
	prefix := "/sessions/" + url.PathEscape(session) + "/active-output/"
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" {
		return fieldError("active output reference")
	}
	if !strings.HasPrefix(parsed.Path, prefix) {
		return fieldError("active output reference")
	}
	suffix := strings.TrimPrefix(parsed.Path, prefix)
	if suffix == "" || strings.Contains(suffix, "/") || parsed.Query().Get("snapshot") == "" {
		return fieldError("active output reference")
	}
	if reference.Field != output.Kind || reference.Bytes != output.Bytes {
		return fieldError("active output reference")
	}
	return nil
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
	return walkPages(func(next *string) (protocol.EntryContentPage, *string, error) {
		return fetchActiveOutputPage(ctx, conn, route, next)
	}, reader.consumePage, "repeated active output page")
}

func fetchActiveOutputPage(ctx context.Context, conn *Connection, route *url.URL, next *string) (protocol.EntryContentPage, *string, error) {
	query := route.Query()
	if next != nil {
		query.Set("next", *next)
	}
	route.RawQuery = query.Encode()
	var page protocol.EntryContentPage
	err := executeRead(ctx, conn, operation{Name: "read active output", Path: route.String(), Policy: readRecovery}, func(data []byte) error {
		return decodeRequired(data, &page)
	})
	return page, page.Next, err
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
