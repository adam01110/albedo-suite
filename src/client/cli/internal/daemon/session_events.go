package daemon

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"albedo/cli/internal/daemon/protocol"
)

type wireChatEvent struct {
	StreamEvent

	CallID string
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
	return decodeChatEnvelope(envelope, len(raw), nil)
}

type chatEventDecoder func(sessionEventEnvelope, int, *eventContentReader) (*wireChatEvent, error)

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
	"failure": func(sessionEventEnvelope, int, *eventContentReader) (*wireChatEvent, error) {
		return nil, errors.New("failure must be a terminal batch")
	},
}

func decodeChatEnvelope(envelope sessionEventEnvelope, wireBytes int, content *eventContentReader) (*wireChatEvent, bool, error) {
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
	result, err := decode(envelope, wireBytes, content)
	if errors.Is(err, errIgnoredEvent) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	result.Sequence = value(envelope.Sequence)
	return result, true, nil
}

func decodeResetEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeStatusEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeInputEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeLiveTextEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeMessageEvent(envelope sessionEventEnvelope, _ int, content *eventContentReader) (*wireChatEvent, error) {
	var data struct {
		Entry           protocol.HistoryEntry `json:"entry"`
		ReplacesLiveIDs []string              `json:"replaces_live_ids"`
	}
	if err := decodeRequired(envelope.Data, &data, "entry"); err != nil {
		return nil, err
	}
	decoded, err := decodeHistoryEntries([]protocol.HistoryEntry{data.Entry})
	if err != nil {
		return nil, err
	}
	if content != nil {
		decoded, err = hydrateHistory(content.ctx, content.conn, content.session, decoded)
		if err != nil {
			return nil, classifyStreamFailure(err)
		}
	}
	entry, err := historyEntryEvent(decoded[0])
	if err != nil {
		return nil, err
	}
	if entry.Type == "" {
		return nil, errIgnoredEvent
	}
	entry.ReplacesLiveIDs = data.ReplacesLiveIDs
	return &wireChatEvent{StreamEvent: entry}, nil
}

func decodeNoteEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
	var data struct {
		Text    string                 `json:"text"`
		EntryID string                 `json:"entry_id"`
		Origin  string                 `json:"origin"`
		Mail    *protocol.MailMetadata `json:"mail"`
	}
	if err := decodeRequired(envelope.Data, &data, "entry_id", "origin", "text", "mail"); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Text: data.Text, Origin: data.Origin}, nil
}

func decodeShellCommandEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeSideQuestionEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeToolProgressEvent(envelope sessionEventEnvelope, wireBytes int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeToolEvent(envelope sessionEventEnvelope, _ int, content *eventContentReader) (*wireChatEvent, error) {
	var data toolEventData
	if err := decodeRequired(envelope.Data, &data, "tool_call_id", "progress_call_id", "name", "arguments", "result", "trace", "content_complete", "reference"); err != nil {
		return nil, err
	}
	if data.ToolCallID == "" || data.ProgressCallID == "" || data.Name == "" {
		return nil, fieldError("tool identity")
	}
	if content != nil {
		if err := content.hydrateTool(&data); err != nil {
			return nil, classifyStreamFailure(err)
		}
	}
	event := StreamEvent{
		Type:             EventType(envelope.Type),
		ToolName:         data.Name,
		ProgressCallID:   data.ProgressCallID,
		ToolStatus:       data.Status,
		ToolTitle:        value(data.Title),
		ToolTrace:        ParseToolTrace(data.Trace),
		EntryID:          data.EntryID,
		SessionToolCalls: intPointer(data.SessionToolCalls),
	}
	for _, image := range data.Images {
		event.Images = append(event.Images, ImageMetadata{MimeType: ImageMimeType(image.MimeType), Width: int(image.Width), Height: int(image.Height), Bytes: int(image.OriginalBytes), Reference: image.Reference.URL})
	}
	arguments, _ := dynamicValue(data.Arguments)
	event.ToolArgs, _ = arguments.(map[string]any)
	if json.Unmarshal(data.Result, &event.ToolResult) != nil {
		event.ToolResult = string(data.Result)
	}
	return &wireChatEvent{CallID: data.ToolCallID, StreamEvent: event}, nil
}

func decodeUsageEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
	var data protocol.Usage
	if err := decodeRequired(envelope.Data, &data); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Usage: usageValue(data)}, nil
}

func decodeKernelEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
	var data struct {
		Kernel protocol.Kernel `json:"kernel"`
	}
	if err := decodeRequired(envelope.Data, &data, "kernel"); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Kernel: &data.Kernel}, nil
}

func decodeGlancesEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeCommittedEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeTurnCompletedEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
	var data struct {
		RunID      string   `json:"run_id"`
		State      string   `json:"state"`
		InputIDs   []string `json:"input_ids"`
		InputCount int64    `json:"input_count"`
		Truncated  bool     `json:"truncated"`
	}
	if err := decodeRequired(envelope.Data, &data, "run_id", "state", "input_ids", "input_count", "truncated"); err != nil {
		return nil, err
	}
	if data.RunID == "" || data.InputIDs == nil {
		return nil, fieldError("turn completion")
	}
	event := StreamEvent{Type: EventType(envelope.Type), TurnID: data.RunID, SubmissionIDs: data.InputIDs}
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

func decodeRetryEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
	var data struct {
		RunID  string              `json:"run_id"`
		Reason protocol.SafeReason `json:"reason"`
	}
	if err := decodeRequired(envelope.Data, &data, "run_id", "attempt", "reason", "delay_ms"); err != nil {
		return nil, err
	}
	return &wireChatEvent{Type: EventType(envelope.Type), TurnID: data.RunID, Text: data.Reason.Detail}, nil
}

func decodeCompactedEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeErrorEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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

func decodeInvalidateEvent(envelope sessionEventEnvelope, _ int, _ *eventContentReader) (*wireChatEvent, error) {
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
	default:
		return nil, fieldError("invalidation kind")
	}
	if !strings.HasPrefix(data.URL, "/") || strings.HasPrefix(data.URL, "//") {
		return nil, fieldError("invalidation URL")
	}
	return &wireChatEvent{Type: EventType(envelope.Type), Invalidation: &resources}, nil
}

type toolEventData struct {
	EntryID          string                     `json:"entry_id"`
	Images           []protocol.ImageMetadata   `json:"images"`
	Status           string                     `json:"status"`
	Reference        *protocol.ContentReference `json:"reference"`
	ToolCallID       string                     `json:"tool_call_id"`
	ProgressCallID   string                     `json:"progress_call_id"`
	Name             string                     `json:"name"`
	Title            *string                    `json:"title,omitempty"`
	Arguments        json.RawMessage            `json:"arguments"`
	Result           json.RawMessage            `json:"result"`
	Trace            json.RawMessage            `json:"trace"`
	ContentComplete  bool                       `json:"content_complete"`
	SessionToolCalls *int64                     `json:"session_tool_calls"`
}
