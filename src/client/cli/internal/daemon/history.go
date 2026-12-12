package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"albedo/cli/internal/daemon/protocol"
)

type HistoryPage struct {
	Older  string
	Events []StreamEvent
	Before int64
	More   bool
}

func (c *ChatClient) History(ctx context.Context, before int64, rows int) (*HistoryPage, error) {
	var params protocol.GetHistoryParams
	if before > 0 {
		params.Before = &before
	}
	return c.historyPage(ctx, params, rows)
}

// HistoryWindow follows the server's opaque backwards cursor. A single stored
// position can produce several entries on opposite sides of a page boundary.
func (c *ChatClient) HistoryWindow(ctx context.Context, older string, rows int) (*HistoryPage, error) {
	var params protocol.GetHistoryParams
	if older != "" {
		params.Next = &older
	}
	return c.historyPage(ctx, params, rows)
}

func (c *ChatClient) historyPage(ctx context.Context, params protocol.GetHistoryParams, rows int) (*HistoryPage, error) {
	params.Limit = new(int64(min(200, max(1, rows))))
	wire, err := readHistory(ctx, c.conn, c.agentID, params)
	if err != nil {
		return nil, err
	}
	page := &HistoryPage{More: wire.Older != nil, Older: value(wire.Older)}
	if len(wire.Items) > 0 {
		page.Before = wire.Items[0].Position
	}
	entries, err := decodeHistoryEntries(wire.Items)
	if err != nil {
		return nil, err
	}
	entries, err = hydrateHistory(ctx, c.conn, c.agentID, entries)
	if err != nil {
		return nil, err
	}
	page.Events, err = historyEvents(entries)
	return page, err
}

func readHistory(ctx context.Context, conn *Connection, session string, params protocol.GetHistoryParams) (protocol.HistoryPage, error) {
	var wire protocol.HistoryPage
	err := executeRead(ctx, conn, operation{Name: "read history", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetHistoryRequest(base, session, &params)
	}, Policy: readRecovery}, func(data []byte) error {
		if err := decodeRequired(data, &wire); err != nil {
			return err
		}
		if wire.Items == nil || len(wire.Items) > 200 || wire.HighWater < 0 {
			return fieldError("history")
		}
		return nil
	})
	return wire, err
}

// historyPart is one decoded content part. Decoding once lets reference
// resolution, rewriting and projection share a single walk of the bytes.
type historyPart struct {
	Image     *protocol.ImageMetadata   `json:"image"`
	Reference protocol.ContentReference `json:"reference"`
	Kind      string                    `json:"kind"`
	Text      string                    `json:"text"`
	Field     string                    `json:"field"`
	Value     json.RawMessage           `json:"value"`
	Trace     json.RawMessage           `json:"trace"`
}

// historyEntry is a history entry whose content parts are decoded, so the raw
// encoding of a large field is never held beside the value it produced.
type historyEntry struct {
	wire  protocol.HistoryEntry
	parts []historyPart
}

func decodeHistoryEntries(entries []protocol.HistoryEntry) ([]historyEntry, error) {
	decoded := make([]historyEntry, len(entries))
	for i, entry := range entries {
		parts, err := decodeHistoryParts(entry.Content)
		if err != nil {
			return nil, err
		}
		entry.Content = nil
		decoded[i] = historyEntry{wire: entry, parts: parts}
	}
	return decoded, nil
}

// decodeHistoryParts keeps a nil content list nil: an entry without content is
// a protocol error, while an empty one carries no parts yet is valid.
func decodeHistoryParts(raw []json.RawMessage) ([]historyPart, error) {
	if raw == nil {
		return nil, nil
	}
	parts := make([]historyPart, len(raw))
	for i, value := range raw {
		if err := json.Unmarshal(value, &parts[i]); err != nil {
			return nil, err
		}
	}
	return parts, nil
}

func historyEvents(entries []historyEntry) ([]StreamEvent, error) {
	events := make([]StreamEvent, 0, len(entries))
	for _, entry := range entries {
		if entry.wire.Kind == "tool" && entry.wire.Tool != nil && entry.wire.Tool.Status == "running" {
			continue
		}
		event, err := historyEntryEvent(entry)
		if err != nil {
			return nil, err
		}
		if event.Type != "" {
			event.Replayed = true
			events = append(events, event)
		}
	}
	return events, nil
}

func historyEntryEvent(entry historyEntry) (StreamEvent, error) {
	wire := entry.wire
	if wire.Kind == "continuation" {
		return StreamEvent{}, nil
	}
	if wire.ID == "" || wire.Position < 1 || entry.parts == nil {
		return StreamEvent{}, fieldError("history entry")
	}
	event := StreamEvent{EntryID: wire.ID, Position: wire.Position, TurnType: value(wire.TurnType), Timestamp: timestampMilliseconds(value(wire.CreatedAt)), TurnID: value(wire.TurnID), OperationID: value(wire.InputID)}
	if wire.Kind == "assistant" {
		event.Speaker = "albedo"
	}
	var text strings.Builder
	for _, part := range entry.parts {
		if err := applyHistoryPart(&event, &text, part); err != nil {
			return StreamEvent{}, err
		}
	}
	event.Text = text.String()
	if wire.Mail != nil {
		event.Speaker = wire.Mail.SenderLabel
		event.MailKind = wire.Mail.Kind
		event.SenderSessionID = value(wire.Mail.SenderSessionID)
	}
	keep, err := applyHistoryEntryKind(&event, wire)
	if err != nil || !keep {
		return StreamEvent{}, err
	}
	return event, nil
}

func applyHistoryPart(event *StreamEvent, text *strings.Builder, part historyPart) error {
	switch part.Kind {
	case "text":
		text.WriteString(part.Text)
	case "json":
		return applyHistoryJSONPart(event, part)
	case "image":
		if part.Image != nil {
			event.Images = append(event.Images, ImageMetadata{MimeType: ImageMimeType(part.Image.MimeType), Width: int(part.Image.Width), Height: int(part.Image.Height), Bytes: int(part.Image.OriginalBytes), Reference: part.Image.Reference.URL})
		}
	case "trace":
		event.ToolTrace = ParseToolTrace(part.Trace)
	case "reference":
		if !strings.HasPrefix(part.Reference.Field, "image-") {
			return fieldError("unresolved history content")
		}
	default:
		return fieldError("history content kind")
	}
	return nil
}

func applyHistoryJSONPart(event *StreamEvent, part historyPart) error {
	switch part.Field {
	case "arguments":
		arguments, _ := dynamicValue(part.Value)
		event.ToolArgs, _ = arguments.(map[string]any)
	case "result":
		applyHistoryResultPart(event, part.Value)
	case "elapsed_ms":
		_ = json.Unmarshal(part.Value, &event.ElapsedMs)
	case "origin":
		return unmarshalHistoryString(part.Value, &event.Origin, "history origin")
	case "speaker":
		return unmarshalHistoryString(part.Value, &event.Speaker, "history speaker")
	case "skill":
		applyHistorySkillPart(event, part.Value)
	case "shell_command":
		return applyHistoryShellCommandPart(event, part.Value)
	case "strategy":
		_ = json.Unmarshal(part.Value, &event.Strategy)
	case "evicted_entries":
		_ = json.Unmarshal(part.Value, &event.Evicted)
	}
	return nil
}

func applyHistoryResultPart(event *StreamEvent, raw json.RawMessage) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		event.ToolResult = text
		return
	}
	event.ToolResult = string(raw)
}

func unmarshalHistoryString(raw json.RawMessage, target *string, fieldName string) error {
	if err := json.Unmarshal(raw, target); err != nil {
		return fieldError(fieldName)
	}
	return nil
}

func applyHistorySkillPart(event *StreamEvent, raw json.RawMessage) {
	var load SkillLoad
	if json.Unmarshal(raw, &load) == nil && load.Name != "" {
		event.Skill = &load
	}
}

func applyHistoryShellCommandPart(event *StreamEvent, raw json.RawMessage) error {
	var command ShellCommand
	if err := json.Unmarshal(raw, &command); err != nil {
		return fieldError("history shell command")
	}
	if err := validShellCommand(command); err != nil {
		return err
	}
	event.ShellCommand = &command
	return nil
}

func applyHistoryEntryKind(event *StreamEvent, wire protocol.HistoryEntry) (bool, error) {
	switch wire.Kind {
	case "shell_command":
		if err := applyHistoryShellCommandKind(event, wire.Position); err != nil {
			return false, err
		}
	case "user":
		event.Type = EventUser
		event.Source = historyTurnSource(event.TurnType)
	case "assistant":
		event.Type = EventMessage
	case "thinking":
		applyHistoryThinkingKind(event, wire.ThinkingDurationMs)
	case "tool":
		if wire.Tool != nil && wire.Tool.Status == "running" {
			return false, nil
		}
		if err := applyHistoryToolResultKind(event, wire); err != nil {
			return false, err
		}
	case "note", "image_fit":
		event.Type = EventNote
	case "compaction":
		event.Type = EventCompacted
		event.Summary = event.Text
	default:
		return false, fieldError("history entry kind")
	}
	return true, nil
}

func applyHistoryShellCommandKind(event *StreamEvent, position int64) error {
	if event.ShellCommand == nil || event.ShellCommand.HistorySeq == nil || *event.ShellCommand.HistorySeq != position {
		return fieldError("history shell command identity")
	}
	event.Type = EventShellCommand
	return nil
}

func applyHistoryThinkingKind(event *StreamEvent, durationMs *int64) {
	event.Type = EventThinking
	if durationMs != nil {
		event.ElapsedMs = *durationMs
		event.ElapsedObserved = true
	}
}

func applyHistoryToolResultKind(event *StreamEvent, wire protocol.HistoryEntry) error {
	event.Type = EventTool
	if wire.Tool == nil {
		return fieldError("history tool")
	}
	event.ToolStatus = wire.Tool.Status
	event.ToolName = wire.Tool.Name
	event.ProgressCallID = value(wire.Tool.ProgressCallID)
	if event.ProgressCallID == "" {
		event.ProgressCallID = wire.Tool.ToolCallID
	}
	event.ToolTitle = value(wire.Tool.Title)
	if event.ToolResult == "" {
		event.ToolResult = event.Text
	}
	event.Text = ""
	return nil
}

func historyTurnSource(turnType string) InputSource {
	switch turnType {
	case "agent":
		return SourceMail
	case "webhook":
		return SourceWebhook
	case "event":
		return SourceEvent
	case "scheduled":
		return SourceScheduled
	case "continue":
		return SourceContinue
	default:
		return SourceChat
	}
}

// The batched content route names at most 200 entries of at most 128
// characters each; a history page never comes close.
const (
	contentBatchEntries = 200
	contentEntryIDBytes = 128
)

// readEntryContents reconstructs the stored text fields of several entries,
// walking the batched content route until every field it serves is complete.
func readEntryContents(ctx context.Context, conn *Connection, session string, entries []string) (map[string]map[string][]byte, error) {
	names, requested, err := normalizeContentEntries(entries)
	if err != nil {
		return nil, err
	}
	params := protocol.GetHistoryContentBatchParams{Entries: strings.Join(names, ",")}
	collector := &contentBatchCollector{
		requested: requested,
		fields:    map[string]map[string][]byte{},
		complete:  map[string]map[string]bool{},
	}
	err = walkPages(func(next *string) (protocol.EntryContentBatch, *string, error) {
		params.Next = next
		return fetchContentBatchPage(ctx, conn, session, &params)
	}, collector.consumePage, "repeated content page")
	if err != nil {
		return nil, err
	}
	if err := collector.verifyComplete(); err != nil {
		return nil, err
	}
	return collector.fields, nil
}

func normalizeContentEntries(entries []string) ([]string, map[string]bool, error) {
	if len(entries) > contentBatchEntries {
		return nil, nil, fieldError("content entries")
	}
	seen := make(map[string]bool, len(entries))
	requested := make(map[string]bool, len(entries))
	names := make([]string, 0, len(entries))
	for _, spec := range entries {
		entryID, field, hasField := strings.Cut(spec, ":")
		if entryID == "" || len(entryID) > contentEntryIDBytes || (hasField && (field == "" || len(field) > contentEntryIDBytes)) {
			return nil, nil, fieldError("content entries")
		}
		if seen[spec] {
			continue
		}
		seen[spec] = true
		requested[entryID] = true
		names = append(names, spec)
	}
	return names, requested, nil
}

func fetchContentBatchPage(ctx context.Context, conn *Connection, session string, params *protocol.GetHistoryContentBatchParams) (protocol.EntryContentBatch, *string, error) {
	var page protocol.EntryContentBatch
	err := executeRead(ctx, conn, operation{Name: "read history content", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetHistoryContentBatchRequest(base, session, params)
	}, Policy: readRecovery}, func(data []byte) error {
		return decodeRequired(data, &page)
	})
	return page, page.Next, err
}

type contentBatchCollector struct {
	requested map[string]bool
	fields    map[string]map[string][]byte
	complete  map[string]map[string]bool
	total     int
}

func (collector *contentBatchCollector) consumePage(page protocol.EntryContentBatch) error {
	if page.Parts == nil {
		return fieldError("content parts")
	}
	for _, part := range page.Parts {
		if err := collector.consumePart(part); err != nil {
			return err
		}
	}
	return nil
}

func (collector *contentBatchCollector) consumePart(part protocol.EntryContentBatchPart) error {
	if part.Field == "" || part.Encoding != "utf8" || !collector.requested[part.EntryID] {
		return fieldError("content part")
	}
	if collector.fields[part.EntryID] == nil {
		collector.fields[part.EntryID] = map[string][]byte{}
		collector.complete[part.EntryID] = map[string]bool{}
	}
	entryFields := collector.fields[part.EntryID]
	entryComplete := collector.complete[part.EntryID]
	if entryComplete[part.Field] || part.OffsetBytes != int64(len(entryFields[part.Field])) {
		return fieldError("content byte offset")
	}
	data := []byte(part.Text)
	if !utf8.Valid(data) {
		return fieldError("content UTF-8")
	}
	collector.total += len(data)
	if collector.total > 50*1024*1024 {
		return errors.New("entry content exceeds the client display limit")
	}
	entryFields[part.Field] = append(entryFields[part.Field], data...)
	entryComplete[part.Field] = part.Complete
	return nil
}

func (collector *contentBatchCollector) verifyComplete() error {
	for _, entryComplete := range collector.complete {
		for _, done := range entryComplete {
			if !done {
				return fieldError("incomplete content field")
			}
		}
	}
	return nil
}

// hydrateHistory resolves every content reference of a page in one walk of the
// batch content route and expands it in place of the reference.
func hydrateHistory(ctx context.Context, conn *Connection, session string, entries []historyEntry) ([]historyEntry, error) {
	needed, references := collectHistoryReferences(entries)
	if len(needed) == 0 {
		return entries, nil
	}
	content, err := readEntryContents(ctx, conn, session, needed)
	if err != nil {
		return nil, err
	}
	result := slices.Clone(entries)
	for i, entry := range result {
		names, referenced := references[entry.wire.ID]
		if !referenced {
			continue
		}
		hydrated, err := hydrateHistoryEntry(entry, names, content[entry.wire.ID])
		if err != nil {
			return nil, err
		}
		result[i] = hydrated
	}
	return result, nil
}

func collectHistoryReferences(entries []historyEntry) ([]string, map[string][]string) {
	needed := []string{}
	references := map[string][]string{}
	for _, entry := range entries {
		names := entryReferenceFields(entry.parts)
		if len(names) == 0 {
			continue
		}
		for _, name := range names {
			needed = append(needed, entry.wire.ID+":"+name)
		}
		references[entry.wire.ID] = names
	}
	return needed, references
}

func entryReferenceFields(parts []historyPart) []string {
	var names []string
	for _, part := range parts {
		if isHydratableReference(part) {
			names = append(names, part.Reference.Field)
		}
	}
	return names
}

func isHydratableReference(part historyPart) bool {
	return part.Kind == "reference" && !strings.HasPrefix(part.Reference.Field, "image-")
}

func hydrateHistoryEntry(entry historyEntry, names []string, fields map[string][]byte) (historyEntry, error) {
	for _, name := range names {
		if _, served := fields[name]; !served {
			return historyEntry{}, fieldError("referenced content size")
		}
	}
	parts := slices.Clone(entry.parts)
	for i, part := range parts {
		if !isHydratableReference(part) {
			continue
		}
		expanded, err := expandReference(part, fields)
		if err != nil {
			return historyEntry{}, err
		}
		parts[i] = expanded
	}
	entry.parts = parts
	return entry, nil
}

// expandReference turns a content reference into the part it stands for, with
// the stored bytes as the value rather than another JSON encoding of them.
func expandReference(part historyPart, fields map[string][]byte) (historyPart, error) {
	content, ok := fields[part.Reference.Field]
	if !ok || int64(len(content)) != part.Reference.Bytes {
		return historyPart{}, fieldError("referenced content size")
	}
	switch part.Reference.Field {
	case "text":
		return historyPart{Kind: "text", Text: string(content)}, nil
	case "trace":
		if !json.Valid(content) {
			return historyPart{}, fieldError("referenced JSON")
		}
		return historyPart{Kind: "trace", Trace: content}, nil
	default:
		if !json.Valid(content) {
			return historyPart{}, fieldError("referenced JSON")
		}
		return historyPart{Kind: "json", Field: part.Reference.Field, Value: content}, nil
	}
}
