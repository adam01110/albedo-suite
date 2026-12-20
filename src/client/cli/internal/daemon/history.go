package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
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

type ContextSection struct {
	ID, Label, Kind, Source, Preview string
	ItemCount, ByteCount, Pages      int
}
type CompactionState struct {
	TriggerTokens, InputLimitTokens, ProviderInputTokens, ProviderCachedInputTokens, BeforeItems, AfterItems *int
	Strategy, Source                                                                                         string
	Status                                                                                                   CompactionStatus
	// Size is how big the prepared request is, nil while its strategy has no size for it.
	Size *Size
}

// Size is how many tokens something takes, in the two parts the daemon keeps
// apart: what a provider measured and what was estimated for the rest.
type Size struct {
	Tokens    int
	Measured  *MeasuredSize
	Estimated *EstimatedSize
}

// MeasuredSize is a provider's number: counted for this very request by its
// count endpoint (Counted), or taken from the usage it reported for earlier
// calls.
type MeasuredSize struct {
	Tokens  int
	Counted bool
}

// EstimatedSize is albedo's estimate from lengths, with the correction it
// learned from the route's reported usage, nil when it had none.
type EstimatedSize struct {
	Tokens     int
	Correction *SizeCorrection
}

// SizeCorrection is provider tokens per thousand estimated ones. A
// provisional one rests on Reports reports; a calibrated one is a moving
// average over the route's reports.
type SizeCorrection struct {
	PerMille   int
	Calibrated bool
	Reports    int
}

// CompactionStatus is whether the session's compaction has applied.
type CompactionStatus string

const (
	CompactionNotConfigured CompactionStatus = "not_configured"
	CompactionNotNeeded     CompactionStatus = "not_needed"
	CompactionApplied       CompactionStatus = "compacted"
	CompactionUnknown       CompactionStatus = "unknown"
)

type ContextSnapshot struct {
	SnapshotID                               string
	Compaction                               CompactionState
	CapturedAt                               *int64
	ContextWindowTokens                      *int // the window compaction measures against
	Window                                   CompactAtResult
	State, Reason, Provider, Model, Protocol string
	Sections                                 []ContextSection
}
type ContextPage struct {
	SnapshotID, Section, Content, Omitted string
	Page, Pages                           int
}

func GetContextSnapshot(ctx context.Context, conn *Connection, id string) (ContextSnapshot, error) {
	var result ContextSnapshot
	err := executeRead(ctx, conn, operation{Capability: "context", Name: "read prepared context", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetContextRequest(base, id)
	}, Policy: readRecovery}, func(data []byte) error {
		var w protocol.ContextSummary
		if err := decodeRequired(data, &w); err != nil {
			return err
		}
		if w.State != "ready" && w.State != "pending" {
			return fieldError("context state")
		}
		if w.State == "ready" && value(w.SnapshotID) == "" {
			return fieldError("context snapshot ID")
		}
		c := w.Compaction
		switch CompactionStatus(c.Status) {
		case CompactionNotConfigured, CompactionNotNeeded, CompactionApplied, CompactionUnknown:
		default:
			return fieldError("compaction status")
		}
		result = ContextSnapshot{SnapshotID: value(w.SnapshotID), CapturedAt: timestampMilliseconds(value(w.CapturedAt)), ContextWindowTokens: intPointer(w.Window.EffectiveContextTokens), Window: CompactAtResult{ContextWindow: w.Window.ContextWindow, Message: w.Window.Message}, State: w.State, Provider: value(w.Provider), Model: value(w.Model), Protocol: value(w.Protocol), Compaction: CompactionState{TriggerTokens: intPointer(c.TriggerTokens), InputLimitTokens: intPointer(c.InputLimitTokens), ProviderInputTokens: intPointer(c.ProviderInputTokens), ProviderCachedInputTokens: intPointer(c.ProviderCachedInputTokens), BeforeItems: intPointer(c.BeforeItems), AfterItems: intPointer(c.AfterItems), Strategy: value(c.Strategy), Status: CompactionStatus(c.Status), Source: value(c.Source)}}
		if c.Size != nil {
			size, err := sizeOf(*c.Size)
			if err != nil {
				return err
			}
			result.Compaction.Size = &size
		}
		if w.Reason != nil {
			result.Reason = w.Reason.Detail
		}
		for _, section := range w.Sections {
			result.Sections = append(result.Sections, ContextSection{ID: section.ID, Label: section.Label, Kind: section.Kind, Source: value(section.Source), Preview: section.Preview.Text, ItemCount: int(section.ItemCount), ByteCount: int(section.UTF8Bytes), Pages: int(section.PageCount)})
		}
		return nil
	})
	return result, err
}

// sizeOf reads a size from the wire, refusing a source or correction state it
// does not know rather than showing it as something else.
func sizeOf(w protocol.Size) (Size, error) {
	size := Size{Tokens: int(w.Tokens)}
	if m := w.Measured; m != nil {
		if m.Source != "count_endpoint" && m.Source != "reported_usage" {
			return Size{}, fieldError("size source")
		}
		size.Measured = &MeasuredSize{Tokens: int(m.Tokens), Counted: m.Source == "count_endpoint"}
	}
	if e := w.Estimated; e != nil {
		size.Estimated = &EstimatedSize{Tokens: int(e.Tokens)}
		if c := e.Correction; c != nil {
			if c.State != "provisional" && c.State != "calibrated" {
				return Size{}, fieldError("size correction")
			}
			size.Estimated.Correction = &SizeCorrection{PerMille: int(c.PerMille), Calibrated: c.State == "calibrated", Reports: int(value(c.Reports))}
		}
	}
	return size, nil
}

func GetContextPage(ctx context.Context, conn *Connection, id, snapshotID, section string, page int) (ContextPage, error) {
	if snapshotID == "" {
		return ContextPage{}, fieldError("context snapshot ID")
	}
	params := protocol.GetContextSectionParams{Page: int64(page)}
	var result ContextPage
	err := executeRead(ctx, conn, operation{Capability: "context", Name: "read prepared context section", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetContextSectionRequest(base, id, snapshotID, section, &params)
	}, Policy: readRecovery}, func(data []byte) error {
		var w protocol.ContextSectionPage
		if err := decodeRequired(data, &w); err != nil {
			return err
		}
		if w.SnapshotID != snapshotID || w.SectionID != section || w.Page != int64(page) || len(w.Text) > 32768 || w.PageCount < 1 || w.Page >= w.PageCount {
			return fieldError("context section")
		}
		result = ContextPage{SnapshotID: w.SnapshotID, Section: w.SectionID, Content: w.Text, Omitted: value(w.Omitted), Page: int(w.Page), Pages: int(w.PageCount)}
		return nil
	})
	return result, err
}

func (c *ChatClient) ContextWindow(ctx context.Context) (*int, error) {
	snapshot, err := GetContextSnapshot(ctx, c.conn, c.agentID)
	return snapshot.ContextWindowTokens, err
}

type (
	CachePolicyPage  = protocol.CachePolicyPage
	CachePolicyQuery struct {
		Extension, Host, Model, Next string
		Limit                        int
	}
)

type (
	RequestRecordPage = protocol.RequestRecordPage
	QuotaPage         = protocol.QuotaPage
	QuotaObservation  = protocol.QuotaObservation
)

func GetCachePolicy(ctx context.Context, conn *Connection, query CachePolicyQuery) (CachePolicyPage, error) {
	params := protocol.ListModelsParams{View: new("cache-policy"), Limit: new(int64(min(200, max(1, query.Limit))))}
	if query.Extension != "" {
		params.Extension = &query.Extension
	}
	if query.Host != "" {
		params.Host = &query.Host
	}
	if query.Model != "" {
		params.Model = &query.Model
	}
	if query.Next != "" {
		params.Next = &query.Next
	}
	var result protocol.CachePolicyPage
	err := executeRead(ctx, conn, operation{Name: "inspect cache policy", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewListModelsRequest(base, &params)
	}, Policy: readRecovery}, func(data []byte) error { return decodeRequired(data, &result) })
	return result, err
}

func GetRequestRecords(ctx context.Context, conn *Connection, session, next string, limit int) (RequestRecordPage, error) {
	params := protocol.GetSessionRequestsParams{Limit: new(int64(min(200, max(1, limit))))}
	if next != "" {
		params.Next = &next
	}
	var result protocol.RequestRecordPage
	err := executeRead(ctx, conn, operation{Capability: "context", Name: "inspect provider requests", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetSessionRequestsRequest(base, session, &params)
	}, Policy: readRecovery}, func(data []byte) error { return decodeRequired(data, &result) })
	return result, err
}

// GetLatestQuota is the newest reading of every limit of every account.
func GetLatestQuota(ctx context.Context, conn *Connection) ([]QuotaObservation, error) {
	var result protocol.QuotaLatest
	err := executeRead(ctx, conn, operation{Name: "read latest quota", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetQuotaRequest(base)
	}, Policy: readRecovery}, func(data []byte) error { return decodeRequired(data, &result) })
	return result.Items, err
}

// QuotaTrailQuery names one limit of one account, and optionally how far back to read.
type QuotaTrailQuery struct {
	Provider string
	Account  string
	Limit    string
	Since    time.Time
}

// GetQuotaTrail is a limit's readings, oldest first. It reads at most five
// pages of 200, newest first, so a limit with more than that since the bound
// comes back without its oldest readings: a trail is for drawing, not for audit.
func GetQuotaTrail(ctx context.Context, conn *Connection, q QuotaTrailQuery) ([]QuotaObservation, error) {
	observations := []QuotaObservation{}
	next := ""
	seen := map[string]bool{}
	for range 5 {
		params := protocol.GetQuotaHistoryParams{
			Limit:         new(int64(200)),
			QuotaProvider: &q.Provider,
			QuotaAccount:  &q.Account,
			QuotaLimit:    &q.Limit,
		}
		if !q.Since.IsZero() {
			formatted := q.Since.UTC().Format(time.RFC3339Nano)
			params.QuotaSince = &formatted
		}
		if next != "" {
			params.Next = &next
		}
		var result protocol.QuotaPage
		err := executeRead(ctx, conn, operation{Name: "inspect quota trail", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
			return protocol.NewGetQuotaHistoryRequest(base, &params)
		}, Policy: readRecovery}, func(data []byte) error { return decodeRequired(data, &result) })
		if err != nil {
			return nil, err
		}
		observations = append(observations, result.Items...)
		next = value(result.Next)
		if next == "" {
			break
		}
		if seen[next] {
			return nil, fieldError("quota trail page cursor")
		}
		seen[next] = true
	}
	slices.Reverse(observations)
	return observations, nil
}

// Platform inspectors are rendered locally from typed facts. Their domain APIs
// remain usable by clients that do not display terminal pages.
func loadPlatformInspector(ctx context.Context, conn *Connection, snapshot Session, command string) (*PageDocument, error) {
	doc := &PageDocument{Title: strings.TrimPrefix(command, "/"), Rows: []PageRow{}, Actions: []PageAction{}, Session: &snapshot}
	var err error
	switch command {
	case "/ttl":
		err = loadCachePolicyInspector(ctx, conn, doc)
	case "/requests":
		err = loadRequestRecordsInspector(ctx, conn, snapshot, doc)
	default:
		return nil, fmt.Errorf("unknown platform inspector %s", command)
	}
	if err != nil {
		return nil, err
	}
	doc.Summary = strings.TrimSpace(doc.Summary)
	doc.Empty = "No observations yet."
	return doc, nil
}

func loadCachePolicyInspector(ctx context.Context, conn *Connection, doc *PageDocument) error {
	next := ""
	seen := map[string]bool{}
	for {
		page, err := GetCachePolicy(ctx, conn, CachePolicyQuery{Limit: 200, Next: next})
		if err != nil {
			return err
		}
		if next == "" {
			doc.Summary += formatCachePolicyLayers(page.Layers)
		}
		for _, entry := range page.Entries {
			if err := appendInspectorRow(doc, entry.ID, entry.ID, entry.Policy, entry); err != nil {
				return err
			}
		}
		next = value(page.Next)
		if next == "" {
			return nil
		}
		if seen[next] {
			return fieldError("inspector page cursor")
		}
		seen[next] = true
	}
}

func formatCachePolicyLayers(layers []protocol.CachePolicyLayer) string {
	var summary strings.Builder
	for _, layer := range layers {
		state := "loaded"
		if !layer.Loaded {
			state = "not loaded"
		}
		if layer.Error != nil {
			state = layer.Error.Detail
		}
		fmt.Fprintf(&summary, "%s: %s · %s\n", layer.Name, state, layer.Path)
	}
	return summary.String()
}

func loadRequestRecordsInspector(ctx context.Context, conn *Connection, snapshot Session, doc *PageDocument) error {
	next := ""
	seen := map[string]bool{}
	var calls int
	for {
		page, err := GetRequestRecords(ctx, conn, snapshot.ID, next, 200)
		if err != nil {
			return err
		}
		for _, entry := range page.Items {
			calls++
			if err := appendInspectorRow(doc, strconv.FormatInt(entry.Sequence, 10), entry.ProviderProfile+" · "+entry.Model, entry.Outcome, entry); err != nil {
				return err
			}
		}
		doc.Summary = formatRequestRecordsSummary(calls, snapshot.wire.Usage.Spent)
		next = value(page.Next)
		if next == "" {
			return nil
		}
		if seen[next] {
			return fieldError("inspector page cursor")
		}
		seen[next] = true
	}
}

func formatRequestRecordsSummary(calls int, spent *protocol.Cost) string {
	summary := fmt.Sprintf("%d calls", calls)
	if spent != nil {
		summary += " · spent " + spent.Basis + " " + FormatCharge(spent.Usd)
	}
	return summary
}

func appendInspectorRow(doc *PageDocument, id, text, badge string, details any) error {
	encoded, err := json.MarshalIndent(details, "", "  ")
	if err != nil {
		return err
	}
	doc.Rows = append(doc.Rows, PageRow{ID: id, Text: text, Badge: badge, Detail: string(encoded), Tone: TonePlain})
	return nil
}

// The window `GET /usage` counts, and the clock it accepts: a day is the
// client's own, so its offset is bounded to the offsets real clocks keep.
const (
	usageDefaultDays      = 7
	usageMaxDays          = 371
	usageMinOffsetMinutes = -12 * 60
	usageMaxOffsetMinutes = 14 * 60
)

// UsageTotals are what the provider calls used, as the providers reported
// them. CachedInputTokens is part of InputTokens, so the two are never summed.
type UsageTotals struct {
	Calls               int64
	Errors              int64
	InputTokens         int64
	CachedInputTokens   int64
	CacheCreationTokens int64
	OutputTokens        int64
	ReasoningTokens     int64
}

// UsageDay is one day of the client's, beginning at Start.
type UsageDay struct {
	UsageTotals

	Start time.Time
}

// UsageLine is what one profile, account and model used over the whole window.
// Account is empty for a provider without an account pool.
type UsageLine struct {
	UsageTotals

	Profile  string
	Provider string
	Account  string
	Model    string
}

// UsageScope is one provider and account the window's calls were made under,
// named as the lines name them. Account is empty for a provider without an
// account pool.
type UsageScope struct {
	Provider string
	Account  string
}

type UsageSummary struct {
	GeneratedAt time.Time
	// Days has one entry for each day asked for, oldest first.
	Days []UsageDay
	// Lines are the most used first, the busiest hundred of what matched.
	Lines []UsageLine
	// Scopes are every provider and account with use in the window, before the
	// query narrowed the days and lines: what a screen can offer to show.
	Scopes []UsageScope
	// UTCOffsetMinutes is the clock those days were counted on: how far ahead
	// of UTC the client's own clock ran.
	UTCOffsetMinutes int
	// LinesTruncated says more lines matched than Lines lists.
	LinesTruncated bool
	// ScopesTruncated says more scopes used the window than Scopes lists.
	ScopesTruncated bool
	// Profile is every call ever recorded, whatever the query narrowed; nil
	// when the daemon does not report one.
	Profile *UsageProfile
}

// UsageQuery is what a usage read counts: the window, the clock that decides
// where its days begin, and optionally one provider and account of it.
type UsageQuery struct {
	// Account counts only this account of Provider, matched exactly. Nil
	// counts every account, and the empty string the rows of a provider that
	// had no account. An account needs its provider, because two providers can
	// label accounts the same way.
	Account *string
	// Provider counts only this provider's rows, named as the lines name it;
	// empty counts every provider.
	Provider string
	// Days is how many days the window covers, the current one included: 1 to
	// 90, and 7 when zero.
	Days int
	// UTCOffsetMinutes is how far ahead of UTC the clock that decides where
	// the days begin runs.
	UTCOffsetMinutes int
}

// GetUsage reads what the provider calls used over the query's days, the
// current one included.
func GetUsage(ctx context.Context, conn *Connection, query UsageQuery) (UsageSummary, error) {
	if query.Account != nil && query.Provider == "" {
		return UsageSummary{}, errors.New("a usage account filter needs its provider")
	}
	days := query.Days
	if days == 0 {
		days = usageDefaultDays
	}
	days = min(usageMaxDays, max(1, days))
	offset := min(usageMaxOffsetMinutes, max(usageMinOffsetMinutes, query.UTCOffsetMinutes))
	params := protocol.GetUsageParams{Days: new(int64(days)), UtcOffsetMinutes: new(int64(offset))}
	if query.Provider != "" {
		params.Provider = &query.Provider
	}
	if query.Account != nil {
		account := *query.Account
		params.Account = &account
	}
	var w protocol.UsageSummary
	err := executeRead(ctx, conn, operation{Capability: "usage_summary", Name: "read usage", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetUsageRequest(base, &params)
	}, Policy: readRecovery}, func(data []byte) error {
		return decodeRequired(data, &w)
	})
	if err != nil {
		return UsageSummary{}, err
	}
	summary, err := usageSummary(w)
	if err != nil {
		return UsageSummary{}, err
	}
	return summary, nil
}

// usageSummary is the wire summary with its stamps read: the days and the lines
// the screen draws.
func usageSummary(w protocol.UsageSummary) (UsageSummary, error) {
	generated, err := time.Parse(time.RFC3339, w.GeneratedAt)
	if err != nil {
		return UsageSummary{}, err
	}
	summary := UsageSummary{
		GeneratedAt:      generated,
		UTCOffsetMinutes: int(w.UtcOffsetMinutes),
		Days:             make([]UsageDay, 0, len(w.Days)),
		Lines:            make([]UsageLine, 0, len(w.Lines)),
		Scopes:           make([]UsageScope, 0, len(w.Scopes)),
		LinesTruncated:   w.LinesTruncated,
		ScopesTruncated:  w.ScopesTruncated,
	}
	for _, day := range w.Days {
		start, err := time.Parse(time.RFC3339, day.Start)
		if err != nil {
			return UsageSummary{}, err
		}
		summary.Days = append(summary.Days, UsageDay{Start: start, UsageTotals: UsageTotals{day.Calls, day.Errors, day.InputTokens, day.CachedInputTokens, day.CacheCreationTokens, day.OutputTokens, day.ReasoningTokens}})
	}
	for _, line := range w.Lines {
		account := ""
		if line.Account != nil {
			account = *line.Account
		}
		summary.Lines = append(summary.Lines, UsageLine{Profile: line.Profile, Provider: line.Provider, Account: account, Model: line.Model, UsageTotals: UsageTotals{line.Calls, line.Errors, line.InputTokens, line.CachedInputTokens, line.CacheCreationTokens, line.OutputTokens, line.ReasoningTokens}})
	}
	for _, scope := range w.Scopes {
		account := ""
		if scope.Account != nil {
			account = *scope.Account
		}
		summary.Scopes = append(summary.Scopes, UsageScope{Provider: scope.Provider, Account: account})
	}
	if err := decodeUsageProfile(w.Profile, &summary); err != nil {
		return UsageSummary{}, err
	}
	return summary, nil
}

// GetArtifact reads an artifact and its version history for opening a page.
func GetArtifact(ctx context.Context, conn *Connection, id string) (protocol.ArtifactDetail, error) {
	var result protocol.ArtifactDetail
	err := executeRead(ctx, conn, operation{Name: "read artifact", BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewGetArtifactRequest(base, id)
	}, Policy: readRecovery}, func(data []byte) error {
		return decodeRequired(data, &result)
	})
	return result, err
}

type ImageMimeType string

const (
	ImagePNG  ImageMimeType = "image/png"
	ImageJPEG ImageMimeType = "image/jpeg"
	ImageWEBP ImageMimeType = "image/webp"
)

type ImageMetadata struct {
	MimeType ImageMimeType `json:"mime_type"`
	Width    int           `json:"width"`
	Height   int           `json:"height"`
	Bytes    int           `json:"bytes"`

	// Reference is the history resource holding the image (albedo-suite).
	Reference string `json:"-"`
}

type ImageAttachment struct {
	ImageMetadata

	Data string `json:"data"`
}

type StorageFile struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

type StorageSession struct {
	ID    string `json:"id"`
	Bytes int64  `json:"bytes"`
}

type StorageDatabase struct {
	Sessions  []StorageSession `json:"sessions"`
	Images    int64            `json:"images"`
	FreePages int64            `json:"free_pages"`
	PageSize  int64            `json:"page_size"`
}

type StorageReport struct {
	OldKernels        []StorageFile   `json:"old_kernels"`
	OldBackups        []StorageFile   `json:"old_backups"`
	DB                StorageDatabase `json:"db"`
	Database          int64           `json:"database"`
	WAL               int64           `json:"wal"`
	Kernels           int64           `json:"kernels"`
	Backups           int64           `json:"backups"`
	Other             int64           `json:"other"`
	ShellOutput       int64           `json:"shell_output"`
	RecentBackups     int64           `json:"recent_backups"`
	RecentBackupCount int             `json:"recent_backup_count"`
}

func GetStorageReport(ctx context.Context, conn *Connection) (StorageReport, error) {
	result := StorageReport{OldKernels: []StorageFile{}, OldBackups: []StorageFile{}, DB: StorageDatabase{Sessions: []StorageSession{}}}
	params := protocol.GetStorageParams{Limit: new(int64(200))}
	seenSessions, seenFiles := map[string]bool{}, map[string]bool{}
	seenTokens := map[[2]string]bool{}
	for {
		page, err := fetchStorageReportPage(ctx, conn, &params)
		if err != nil {
			return result, err
		}
		mergeStorageReportPage(&result, page, seenSessions, seenFiles)
		hasMore, err := advanceStorageCursor(&params, page, seenTokens)
		if err != nil {
			return result, err
		}
		if !hasMore {
			return result, nil
		}
	}
}

func fetchStorageReportPage(ctx context.Context, conn *Connection, params *protocol.GetStorageParams) (protocol.StorageReport, error) {
	var page protocol.StorageReport
	err := executeRead(ctx, conn, operation{Capability: "storage_report", Name: "read storage", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetStorageRequest(base, params)
	}, Policy: readRecovery}, func(data []byte) error {
		return decodeRequired(data, &page)
	})
	return page, err
}

func mergeStorageReportPage(result *StorageReport, page protocol.StorageReport, seenSessions, seenFiles map[string]bool) {
	result.Database = page.Database.MainFileBytes
	result.WAL = page.Database.WalBytes
	result.DB.Images = page.Images.Bytes
	result.DB.FreePages = page.Database.FreePageCount
	result.DB.PageSize = page.Database.PageSizeBytes
	result.Kernels = page.Files.Totals.KernelBytes
	result.Backups = page.Files.Totals.BackupBytes
	result.Other = page.Files.Totals.OtherBytes
	result.ShellOutput = page.Files.Totals.ShellOutputBytes
	result.RecentBackups = page.Files.Totals.RecentBackupBytes
	result.RecentBackupCount = int(page.Files.Totals.RecentBackupCount)
	for _, row := range page.Sessions.Items {
		if seenSessions[row.ID] {
			continue
		}
		seenSessions[row.ID] = true
		result.DB.Sessions = append(result.DB.Sessions, StorageSession{ID: row.ID, Bytes: row.EstimatedContentBytes})
	}
	mergeStorageFiles(result, page.Files, seenFiles)
}

func mergeStorageFiles(result *StorageReport, page protocol.StorageFilePage, seenFiles map[string]bool) {
	for _, row := range page.Items {
		if seenFiles[row.Path] {
			continue
		}
		seenFiles[row.Path] = true
		if !row.CleanupCandidate {
			continue
		}
		file := StorageFile{Path: row.Path, Bytes: row.Bytes}
		switch row.Category {
		case "kernel":
			result.OldKernels = append(result.OldKernels, file)
		case "backup":
			result.OldBackups = append(result.OldBackups, file)
		}
	}
}

func advanceStorageCursor(params *protocol.GetStorageParams, page protocol.StorageReport, seenTokens map[[2]string]bool) (bool, error) {
	if page.Sessions.Next == nil && page.Files.Next == nil {
		return false, nil
	}
	if page.Sessions.Next != nil {
		params.SessionsNext = page.Sessions.Next
	}
	if page.Files.Next != nil {
		params.FilesNext = page.Files.Next
	}
	key := [2]string{value(params.SessionsNext), value(params.FilesNext)}
	if seenTokens[key] {
		return false, fieldError("storage page cursor")
	}
	seenTokens[key] = true
	return true, nil
}

// The stats report as the daemon sends it: facts only, which each screen puts
// in its own words.
type (
	StatsReport         = protocol.StatsReport
	StatsTotals         = protocol.StatsTotals
	StatsDay            = protocol.StatsDay
	StatsModel          = protocol.StatsModel
	StatsWorkspace      = protocol.StatsWorkspace
	StatsTool           = protocol.StatsTool
	StatsSession        = protocol.StatsSession
	StatsExtensionFact  = protocol.StatsExtensionFact
	WrappedState        = protocol.WrappedState
	WrappedKaomoji      = protocol.WrappedKaomoji
	WrappedKaomojiTally = protocol.WrappedKaomojiTally
	WrappedProgress     = protocol.WrappedProgress
)

// The states a year's wrapped can be in.
const (
	WrappedReady     = "ready"
	WrappedComputing = "computing"
	WrappedFailed    = "failed"
)

// What the daemon is still doing before the numbers are whole: filling the
// hourly counts from older history, or counting the year's kaomoji.
const (
	ProgressGathering = "gathering"
	ProgressCounting  = "counting"
)

// StatsDateLayout is how a StatsDay names its day.
const StatsDateLayout = time.DateOnly

// StatsSupported reports whether the attached daemon keeps stats and wrapped.
// A daemon without them has neither screen, which is not an error.
func StatsSupported(conn *Connection) bool {
	return conn != nil && conn.binding().capability("stats") >= 1
}

// GetStats reads what the daemon remembers for one calendar year of the
// client's clock, or for all time when year is zero. offset is how far ahead
// of UTC that clock runs, in minutes.
func GetStats(ctx context.Context, conn *Connection, year, offset int) (StatsReport, error) {
	params := protocol.GetStatsParams{UtcOffsetMinutes: new(clampOffset(offset))}
	if year != 0 {
		params.Year = new(int64(year))
	}
	var report StatsReport
	err := executeRead(ctx, conn, operation{Capability: "stats", Name: "read stats", BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewGetStatsRequest(base, &params)
	}, Policy: readRecovery}, func(data []byte) error {
		if err := decodeRequired(data, &report); err != nil {
			return err
		}
		return checkStatsReport(report)
	})
	return report, err
}

// GetWrapped reads a year's wrapped and whether it was shown. A first read, or
// one under another offset, starts the daemon counting and answers computing;
// the caller reads again until it is ready.
func GetWrapped(ctx context.Context, conn *Connection, year, offset int) (WrappedState, error) {
	params := protocol.GetWrappedParams{Year: new(int64(year)), UtcOffsetMinutes: new(clampOffset(offset))}
	var state WrappedState
	err := executeRead(ctx, conn, operation{Capability: "stats", Name: "read wrapped", BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewGetWrappedRequest(base, &params)
	}, Policy: readRecovery}, func(data []byte) error {
		if err := decodeRequired(data, &state); err != nil {
			return err
		}
		return checkWrappedState(state)
	})
	return state, err
}

// MarkWrappedSeen records that a year's wrapped was shown, so no client offers
// it unprompted again. Repeating it changes nothing.
func MarkWrappedSeen(ctx context.Context, conn *Connection, year int) error {
	return executeMutation(ctx, conn, operation{Capability: "stats", Name: "mark wrapped seen", BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewMarkWrappedSeenRequest(base, int64(year))
	}, Policy: authRecovery}, []int{http.StatusNoContent}, func([]byte, int) error { return nil })
}

// ClearWrappedSeen forgets that a year's wrapped was shown, so it is offered
// again. Repeating it changes nothing.
func ClearWrappedSeen(ctx context.Context, conn *Connection, year int) error {
	return executeMutation(ctx, conn, operation{Capability: "stats", Name: "clear wrapped seen", BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewClearWrappedSeenRequest(base, int64(year))
	}, Policy: authRecovery}, []int{http.StatusNoContent}, func([]byte, int) error { return nil })
}

func clampOffset(offset int) int64 {
	return int64(min(usageMaxOffsetMinutes, max(usageMinOffsetMinutes, offset)))
}

// checkStatsReport refuses a report a screen could not draw: an hour or a
// weekday missing, or a day or time it cannot read.
func checkStatsReport(r StatsReport) error {
	if len(r.Hours) != 24 {
		return fieldError("hours")
	}
	if len(r.Punchcard) != 7 {
		return fieldError("punchcard")
	}
	for _, day := range r.Punchcard {
		if len(day) != 24 {
			return fieldError("punchcard")
		}
	}
	if _, err := time.Parse(time.RFC3339, r.GeneratedAt); err != nil {
		return fmtField("generated_at", err)
	}
	if r.FirstActivityAt != nil {
		if _, err := time.Parse(time.RFC3339, *r.FirstActivityAt); err != nil {
			return fmtField("first_activity_at", err)
		}
	}
	dates := make([]string, 0, len(r.Days)+3)
	for _, day := range r.Days {
		dates = append(dates, day.Date)
	}
	if r.BusiestDay != nil {
		dates = append(dates, r.BusiestDay.Date)
	}
	if r.LongestStreak != nil {
		dates = append(dates, r.LongestStreak.Start, r.LongestStreak.End)
	}
	for _, date := range dates {
		if _, err := time.Parse(StatsDateLayout, date); err != nil {
			return fmtField("days", err)
		}
	}
	return nil
}

// checkWrappedState refuses a status this client does not know, and a report
// it could not draw.
func checkWrappedState(s WrappedState) error {
	switch s.Status {
	case WrappedReady, WrappedComputing, WrappedFailed:
	default:
		return fmtField("status", errors.New("unknown status "+s.Status))
	}
	if s.Report != nil {
		if err := checkStatsReport(*s.Report); err != nil {
			return fmtField("report", err)
		}
	}
	return nil
}
