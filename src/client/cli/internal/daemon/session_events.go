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
		Type:             EventTool,
		EntryID:          data.EntryID,
		Position:         *data.Position,
		ProgressCallID:   data.ProgressCallID,
		ToolStatus:       data.Status,
		CallID:           data.ToolCallID,
		Notice:           true,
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
