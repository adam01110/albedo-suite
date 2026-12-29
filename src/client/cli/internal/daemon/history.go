package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/platform/archive"
)

type PreviewItem struct {
	Type    string
	Preview string
}
type SessionPreview struct {
	Items   []PreviewItem
	Session *Session
}

func GetSessionPreview(ctx context.Context, conn *Connection, id string, limit int) (SessionPreview, error) {
	params := protocol.GetSessionParams{Tail: new(int64(min(200, max(0, limit))))}
	session, err := requestSession(ctx, conn, id, operation{Name: "read session preview", BuildRequest: protocol.NewGetSessionRequest(id, &params), Policy: readRecovery})
	if err != nil {
		return SessionPreview{}, err
	}
	items, err := previewItems(ctx, conn, id, session.wire.History.Items)
	return SessionPreview{Items: items, Session: &session}, err
}

func previewItems(ctx context.Context, conn *Connection, id string, entries []protocol.HistoryEntry) ([]PreviewItem, error) {
	// Long tool results arrive as references, read in full like the chat's.
	events, err := readHistoryEvents(ctx, conn, id, entries)
	if err != nil {
		return nil, err
	}
	items := []PreviewItem{}
	for _, event := range events {
		text := event.Text
		if event.Type == EventTool {
			text = event.ToolName + ": " + event.ToolResult
		}
		items = append(items, PreviewItem{Type: string(event.Type), Preview: text})
	}
	return items, nil
}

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
	page.Events, err = readHistoryEvents(ctx, c.conn, c.agentID, wire.Items)
	return page, err
}

// readHistoryEvents turns stored entries into events, reading the content they
// only refer to.
func readHistoryEvents(ctx context.Context, conn *Connection, session string, entries []protocol.HistoryEntry) ([]StreamEvent, error) {
	decoded, err := decodeHistoryEntries(entries)
	if err != nil {
		return nil, err
	}
	hydrated, err := hydrateHistory(ctx, conn, session, decoded)
	if err != nil {
		return nil, err
	}
	return historyEvents(hydrated)
}

func readHistory(ctx context.Context, conn *Connection, session string, params protocol.GetHistoryParams) (protocol.HistoryPage, error) {
	return requestJSON(ctx, conn, operation{Name: "read history", BuildRequest: protocol.NewGetHistoryRequest(session, &params), Policy: readRecovery},
		expect("history", func(wire protocol.HistoryPage) bool { return len(wire.Items) <= 200 && wire.HighWater >= 0 }))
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
		event.MailAnswer = wire.Mail.Answer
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
			event.Images = append(event.Images, ImageMetadata{MimeType: part.Image.MimeType, Width: int(part.Image.Width), Height: int(part.Image.Height), Bytes: int(part.Image.OriginalBytes), Reference: part.Image.Reference.URL})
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
		return unmarshalHistoryField(part.Value, &event.ElapsedMs, "history "+part.Field)
	case "origin":
		return unmarshalHistoryField(part.Value, &event.Origin, "history origin")
	case "speaker":
		return unmarshalHistoryField(part.Value, &event.Speaker, "history speaker")
	case "skill":
		return applyHistorySkillPart(event, part.Value)
	case "shell_command":
		return applyHistoryShellCommandPart(event, part.Value)
	case "strategy":
		return unmarshalHistoryField(part.Value, &event.Strategy, "history "+part.Field)
	case "evicted_entries":
		return unmarshalHistoryField(part.Value, &event.Evicted, "history "+part.Field)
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

func unmarshalHistoryField(raw json.RawMessage, target any, fieldName string) error {
	if err := json.Unmarshal(raw, target); err != nil {
		return fieldError(fieldName)
	}
	return nil
}

func applyHistorySkillPart(event *StreamEvent, raw json.RawMessage) error {
	var load SkillLoad
	if err := json.Unmarshal(raw, &load); err != nil {
		return fieldError("history skill")
	}
	if load.Name != "" {
		event.Skill = &load
	}
	return nil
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
	op := operation{Name: "read history content", BuildRequest: protocol.NewGetHistoryContentBatchRequest(session, &params), Policy: readRecovery}
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.EntryContentBatch) *string { return page.Next }) {
		if err != nil {
			return nil, err
		}
		for _, part := range page.Parts {
			if err := collector.consumePart(part); err != nil {
				return nil, err
			}
		}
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

type contentBatchCollector struct {
	requested map[string]bool
	fields    map[string]map[string][]byte
	complete  map[string]map[string]bool
	total     int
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

type (
	ContextSection = protocol.ContextSection
	ContextPage    = protocol.ContextSectionPage
)

type CompactionState struct {
	TriggerTokens, InputLimitTokens, ProviderInputTokens, ProviderCachedInputTokens, BeforeItems, AfterItems *int
	Strategy, Source                                                                                         string
	Status                                                                                                   CompactionStatus
	// Size is how big the prepared request is, nil while its strategy has no size for it.
	Size *Size
}

// Size is how many tokens something takes, in the two parts the daemon keeps
// apart: what a provider measured and what was estimated for the rest.
type (
	Size = protocol.Size
	// MeasuredSize is a provider's number: counted for this very request by its
	// count endpoint (SizeCounted), or taken from the usage it reported for
	// earlier calls.
	MeasuredSize = protocol.SizeMeasured
	// EstimatedSize is albedo's estimate from lengths, with the correction it
	// learned from the route's reported usage, nil when it had none.
	EstimatedSize = protocol.SizeEstimated
	// SizeCorrection is provider tokens per thousand estimated ones. A
	// provisional one rests on Reports reports; a SizeCalibrated one is a moving
	// average over the route's reports.
	SizeCorrection = protocol.SizeCorrection
)

const (
	// SizeCounted and SizeReported are the sources of a MeasuredSize.
	SizeCounted  = "count_endpoint"
	SizeReported = "reported_usage"
	// SizeProvisional and SizeCalibrated are the states of a SizeCorrection.
	SizeProvisional = "provisional"
	SizeCalibrated  = "calibrated"
)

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

func GetContextSnapshot(ctx context.Context, conn *Connection, id string) (ContextSnapshot, error) {
	return requestAs(ctx, conn, operation{Capability: "context", Name: "read prepared context", BuildRequest: protocol.NewGetContextRequest(id), Policy: readRecovery}, contextSnapshotValue)
}

func contextSnapshotValue(w protocol.ContextSummary) (ContextSnapshot, error) {
	if w.State != "ready" && w.State != "pending" {
		return ContextSnapshot{}, fieldError("context state")
	}
	if w.State == "ready" && value(w.SnapshotID) == "" {
		return ContextSnapshot{}, fieldError("context snapshot ID")
	}
	c := w.Compaction
	switch CompactionStatus(c.Status) {
	case CompactionNotConfigured, CompactionNotNeeded, CompactionApplied, CompactionUnknown:
	default:
		return ContextSnapshot{}, fieldError("compaction status")
	}
	compaction := CompactionState{TriggerTokens: intPointer(c.TriggerTokens), InputLimitTokens: intPointer(c.InputLimitTokens), ProviderInputTokens: intPointer(c.ProviderInputTokens), ProviderCachedInputTokens: intPointer(c.ProviderCachedInputTokens), BeforeItems: intPointer(c.BeforeItems), AfterItems: intPointer(c.AfterItems), Strategy: value(c.Strategy), Status: CompactionStatus(c.Status), Source: value(c.Source), Size: c.Size}
	if c.Size != nil {
		if err := checkSize(*c.Size); err != nil {
			return ContextSnapshot{}, err
		}
	}
	return ContextSnapshot{SnapshotID: value(w.SnapshotID), CapturedAt: timestampMilliseconds(value(w.CapturedAt)), ContextWindowTokens: intPointer(w.Window.EffectiveContextTokens), Window: CompactAtResult{ContextWindow: w.Window.ContextWindow, Message: w.Window.Message}, State: w.State, Reason: value(w.Reason).Detail, Provider: value(w.Provider), Model: value(w.Model), Protocol: value(w.Protocol), Compaction: compaction, Sections: w.Sections}, nil
}

// checkSize refuses a source or correction state this client does not know
// rather than showing it as something else.
func checkSize(size Size) error {
	if m := size.Measured; m != nil && m.Source != SizeCounted && m.Source != SizeReported {
		return fieldError("size source")
	}
	if e := size.Estimated; e != nil && e.Correction != nil && e.Correction.State != SizeProvisional && e.Correction.State != SizeCalibrated {
		return fieldError("size correction")
	}
	return nil
}

func GetContextPage(ctx context.Context, conn *Connection, id, snapshotID, section string, page int64) (ContextPage, error) {
	if snapshotID == "" {
		return ContextPage{}, fieldError("context snapshot ID")
	}
	params := protocol.GetContextSectionParams{Page: page}
	return requestJSON(ctx, conn, operation{Capability: "context", Name: "read prepared context section", BuildRequest: protocol.NewGetContextSectionRequest(id, snapshotID, section, &params), Policy: readRecovery},
		expect("context section", func(w ContextPage) bool {
			return w.SnapshotID == snapshotID && w.SectionID == section && w.Page == page && len(w.Text) <= 32768 && w.PageCount >= 1 && w.Page < w.PageCount
		}))
}

func (c *ChatClient) ContextWindow(ctx context.Context) (*int, error) {
	snapshot, err := GetContextSnapshot(ctx, c.conn, c.agentID)
	return snapshot.ContextWindowTokens, err
}

type QuotaObservation = protocol.QuotaObservation

// GetLatestQuota is the newest reading of every limit of every account.
func GetLatestQuota(ctx context.Context, conn *Connection) ([]QuotaObservation, error) {
	result, err := requestJSON[protocol.QuotaLatest](ctx, conn, operation{Name: "read latest quota", BuildRequest: protocol.NewGetQuotaRequest(), Policy: readRecovery})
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
	params := protocol.GetQuotaHistoryParams{Limit: new(int64(200)), QuotaProvider: &q.Provider, QuotaAccount: &q.Account, QuotaLimit: &q.Limit}
	if !q.Since.IsZero() {
		params.QuotaSince = new(q.Since.UTC().Format(time.RFC3339Nano))
	}
	op := operation{Name: "inspect quota trail", BuildRequest: protocol.NewGetQuotaHistoryRequest(&params), Policy: readRecovery}
	read := 0
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.QuotaPage) *string { return page.Next }) {
		if err != nil {
			return nil, err
		}
		observations = append(observations, page.Items...)
		if read++; read == 5 {
			break
		}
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
	params := protocol.ListModelsParams{View: new("cache-policy"), Limit: new(int64(200))}
	op := operation{Name: "inspect cache policy", BuildRequest: protocol.NewListModelsRequest(&params), Policy: readRecovery}
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.CachePolicyPage) *string { return page.Next }) {
		if err != nil {
			return err
		}
		if params.Next == nil {
			doc.Summary += formatCachePolicyLayers(page.Layers)
		}
		for _, entry := range page.Entries {
			if err := appendInspectorRow(doc, entry.ID, entry.ID, entry.Policy, entry); err != nil {
				return err
			}
		}
	}
	return nil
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
	params := protocol.GetSessionRequestsParams{Limit: new(int64(200))}
	op := operation{Capability: "context", Name: "inspect provider requests", BuildRequest: protocol.NewGetSessionRequestsRequest(snapshot.ID, &params), Policy: readRecovery}
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.RequestRecordPage) *string { return page.Next }) {
		if err != nil {
			return err
		}
		for _, entry := range page.Items {
			if err := appendInspectorRow(doc, strconv.FormatInt(entry.Sequence, 10), entry.ProviderProfile+" · "+entry.Model, entry.Outcome, entry); err != nil {
				return err
			}
		}
	}
	doc.Summary = formatRequestRecordsSummary(len(doc.Rows), snapshot.wire.Usage.Spent)
	return nil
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
	doc.Rows = append(doc.Rows, PageRow{ID: id, Text: text, Badge: &badge, Detail: new(string(encoded)), Tone: TonePlain})
	return nil
}

// The window `GET /usage` counts, and the clock it accepts: a day is the
// client's own, so its offset is bounded to the offsets real clocks keep.
const (
	usageDefaultDays      = 7
	usageMaxDays          = 90
	usageMinOffsetMinutes = -12 * 60
	usageMaxOffsetMinutes = 14 * 60
)

type (
	UsageDay = protocol.UsageDay
	// UsageLine is what one profile, account and model used over the whole
	// window. CachedInputTokens is part of InputTokens, so the two are never
	// summed.
	UsageLine    = protocol.UsageLine
	UsageScope   = protocol.UsageScope
	UsageSummary = protocol.UsageSummary
)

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
	params := protocol.GetUsageParams{Days: new(int64(days)), UtcOffsetMinutes: new(clampOffset(query.UTCOffsetMinutes)), Provider: optionalText(query.Provider), Account: query.Account}
	return requestJSON(ctx, conn, operation{Capability: "usage_summary", Name: "read usage", BuildRequest: protocol.NewGetUsageRequest(&params), Policy: readRecovery}, checkUsageSummary)
}

// checkUsageSummary refuses a summary whose times a screen could not read.
func checkUsageSummary(summary UsageSummary) error {
	if _, err := time.Parse(time.RFC3339, summary.GeneratedAt); err != nil {
		return err
	}
	for _, day := range summary.Days {
		if _, err := time.Parse(time.RFC3339, day.Start); err != nil {
			return err
		}
	}
	return nil
}

// GetArtifact reads an artifact and its version history for opening a page.
func GetArtifact(ctx context.Context, conn *Connection, id string) (protocol.ArtifactDetail, error) {
	return requestJSON[protocol.ArtifactDetail](ctx, conn, operation{Name: "read artifact", BuildRequest: protocol.NewGetArtifactRequest(id), Policy: readRecovery})
}

const (
	ImagePNG  = "image/png"
	ImageJPEG = "image/jpeg"
	ImageWEBP = "image/webp"
)

// ImageMetadata describes an image in a transcript. Its keys are what
// "albedo sessions read --json" prints, so they do not follow the wire's.
type ImageMetadata struct {
	MimeType string `json:"mime_type"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Bytes    int    `json:"bytes"`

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
	op := operation{Capability: "storage_report", Name: "read storage", BuildRequest: protocol.NewGetStorageRequest(&params), Policy: readRecovery}
	for {
		page, err := requestJSON[protocol.StorageReport](ctx, conn, op)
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
	return requestJSON(ctx, conn, operation{Capability: "stats", Name: "read stats", BuildRequest: protocol.NewGetStatsRequest(&params), Policy: readRecovery}, checkStatsReport)
}

// GetWrapped reads a year's wrapped and whether it was shown. A first read, or
// one under another offset, starts the daemon counting and answers computing;
// the caller reads again until it is ready.
func GetWrapped(ctx context.Context, conn *Connection, year, offset int) (WrappedState, error) {
	params := protocol.GetWrappedParams{Year: new(int64(year)), UtcOffsetMinutes: new(clampOffset(offset))}
	return requestJSON(ctx, conn, operation{Capability: "stats", Name: "read wrapped", BuildRequest: protocol.NewGetWrappedRequest(&params), Policy: readRecovery}, checkWrappedState)
}

// MarkWrappedSeen records that a year's wrapped was shown, so no client offers
// it unprompted again. Repeating it changes nothing.
func MarkWrappedSeen(ctx context.Context, conn *Connection, year int) error {
	return requestDone(ctx, conn, operation{Capability: "stats", Name: "mark wrapped seen", BuildRequest: protocol.NewMarkWrappedSeenRequest(int64(year)), Policy: authRecovery})
}

// ClearWrappedSeen forgets that a year's wrapped was shown, so it is offered
// again. Repeating it changes nothing.
func ClearWrappedSeen(ctx context.Context, conn *Connection, year int) error {
	return requestDone(ctx, conn, operation{Capability: "stats", Name: "clear wrapped seen", BuildRequest: protocol.NewClearWrappedSeenRequest(int64(year)), Policy: authRecovery})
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

// StartedSession is a session another one started, and what it is doing.
type StartedSession struct {
	Session

	// Doing is its newest progress in a line, or "".
	Doing string
}

// Working reports whether the session has a turn in hand and nothing blocks it.
func (s StartedSession) Working() bool {
	return s.Status.Running && s.Status.BlockingReason == "" && !s.Closed
}

// ClosedOut reports whether the session is done with: closed, or archived with
// no turn in hand.
func (s StartedSession) ClosedOut() bool { return s.Closed || s.Archived && !s.Status.Running }

// CreatedAtMs is when the session was created in Unix milliseconds, or 0.
func (s StartedSession) CreatedAtMs() int64 { return value(s.CreatedAt) }

// ListStartedSessions lists the sessions id started: its direct children and
// the sessions of their own it started, by an agent's call or a click alike.
func ListStartedSessions(ctx context.Context, conn *Connection, id string) ([]StartedSession, error) {
	result := []StartedSession{}
	query := protocol.ListSessionsParams{StartedBy: &id, Limit: new(int64(200))}
	for page, err := range sessionPages(ctx, conn, &query) {
		if err != nil {
			return nil, err
		}
		for _, row := range page.Items {
			result = append(result, StartedSession{Doing: summaryDoing(row), Session: summaryValue(row)})
		}
	}
	return result, nil
}

// summaryDoing is what a listed session is doing: the title of its newest
// call, else its latest progress, else the last line it wrote.
func summaryDoing(row protocol.SessionSummary) string {
	if n := len(row.CurrentProgress); n > 0 && value(row.CurrentProgress[n-1].Title) != "" {
		return value(row.CurrentProgress[n-1].Title)
	}
	if latest := value(row.Activity.LatestProgress); latest != "" {
		return latest
	}
	for _, line := range slices.Backward(row.Activity.Lines) {
		if text := strings.TrimSpace(line.Text); text != "" {
			return text
		}
	}
	return ""
}

// ExportModel is what the daemon's machine has of the small model that finds
// secrets. Creating an export downloads what is missing.
type ExportModel = protocol.ExportModel

// TraceExport is one redacted copy of a session's trace. State is running,
// review, ready, failed or cancelled; only a ready export downloads, and
// only ApproveTraceExport makes one ready.
type TraceExport struct {
	CreatedAt                   time.Time
	ID, SessionID, Scope, State string
	// Phase is checking, downloading, collecting, scanning or packaging while
	// State is running.
	Phase            string
	ErrorCode, Error string
	// BytesNeeded and BytesFree say how full the disk is when ErrorCode is
	// disk_full.
	BytesNeeded, BytesFree int64
	// ETag is the validator ApproveTraceExport has to send; only reads of
	// the single export carry it.
	ETag string
	// ArchiveSHA256 and ArchiveBytes describe the archive from review on.
	ArchiveSHA256 string
	Categories    []protocol.ExportCategoryCount
	Omissions     []protocol.ExportOmissionCount
	// Done and Total count the phase: bytes while downloading, characters
	// while scanning.
	Done, Total int64
	Findings    int64
	// Lines counts the redacted trace's rows from review on.
	Lines        int64
	ArchiveBytes int64
}

// ExportPreviewLine is one row of the redacted trace.jsonl, numbered from 1
// as the archive orders it, or a piece of a long row: Offset is the piece's
// UTF-8 byte offset in the row and Complete marks the row's last piece.
type ExportPreviewLine = protocol.ExportPreviewLine

// ExportPreview is one page of the redacted copy; Next is empty on the last.
type ExportPreview struct {
	Next  string
	Lines []ExportPreviewLine
}

// ArchiveDownload is where an export's archive was written, and its size.
type ArchiveDownload struct {
	Path  string
	Bytes int64
}

// archiveLimit bounds one downloaded archive.
var archiveLimit int64 = 2 << 30

var (
	exportModelStates = []string{"absent", "partial", "ready"}
	exportStates      = []string{"running", "review", "ready", "failed", "cancelled"}
	exportScopes      = []string{"session", "turn"}
)

// checkExport refuses a job this client cannot show or act on.
func checkExport(w protocol.ExportJob) error {
	switch {
	case w.ID == "" || w.SessionID == "" || !slices.Contains(exportStates, w.State) || !slices.Contains(exportScopes, w.Scope):
		return fieldError("export")
	case w.Progress.Done < 0 || w.Progress.Total < 0 || w.Findings < 0 || w.Lines < 0:
		return fieldError("progress")
	case w.Archive == nil && w.State == "ready":
		return fieldError("archive")
	case w.Archive != nil && (w.Archive.Bytes < 0 || len(w.Archive.Sha256) != sha256.Size*2):
		return fieldError("archive")
	}
	return nil
}

func exportValue(w protocol.ExportJob) (TraceExport, error) {
	if err := checkExport(w); err != nil {
		return TraceExport{}, err
	}
	created, err := time.Parse(time.RFC3339Nano, w.CreatedAt)
	if err != nil {
		return TraceExport{}, fieldError("created_at")
	}
	if _, err := time.Parse(time.RFC3339Nano, w.UpdatedAt); err != nil {
		return TraceExport{}, fieldError("updated_at")
	}
	e := TraceExport{ID: w.ID, SessionID: w.SessionID, Scope: w.Scope, State: w.State, Phase: value(w.Phase), CreatedAt: created, Categories: w.Categories, Omissions: w.Omissions, Done: w.Progress.Done, Total: w.Progress.Total, Findings: w.Findings, Lines: w.Lines}
	if w.Archive != nil {
		e.ArchiveBytes, e.ArchiveSHA256 = w.Archive.Bytes, strings.ToLower(w.Archive.Sha256)
	}
	if w.Error != nil {
		e.ErrorCode, e.Error = w.Error.Code, w.Error.Detail
		e.BytesNeeded, e.BytesFree = value(w.Error.BytesNeeded), value(w.Error.BytesFree)
	}
	return e, nil
}

// GetExportModel reads what the daemon's machine has of the model.
func GetExportModel(ctx context.Context, conn *Connection) (ExportModel, error) {
	return exportModel(ctx, conn, operation{Name: "read local model", BuildRequest: protocol.NewGetExportModelRequest(), Policy: readRecovery})
}

// RemoveExportModel removes albedo's own copy of the model; one in the
// Hugging Face cache stays.
func RemoveExportModel(ctx context.Context, conn *Connection) (ExportModel, error) {
	return exportModel(ctx, conn, operation{Name: "remove local model", BuildRequest: protocol.NewDeleteExportModelRequest(), Policy: authRecovery})
}

func exportModel(ctx context.Context, conn *Connection, op operation) (ExportModel, error) {
	return requestJSON(ctx, conn, op, expect("model state", func(model ExportModel) bool {
		return slices.Contains(exportModelStates, model.State) && model.BytesMissing >= 0 && model.BytesTotal >= model.BytesMissing
	}))
}

// exportRequest runs one route that answers with an export, checking it is
// the one asked about.
func exportRequest(ctx context.Context, conn *Connection, op operation, id string) (TraceExport, error) {
	return requestAs(ctx, conn, op, func(w protocol.ExportJob) (TraceExport, error) {
		if w.ID != id {
			return TraceExport{}, fieldError("export id")
		}
		return exportValue(w)
	})
}

// CreateTraceExport starts making a redacted copy of session's trace:
// scope is session for all of it or turn for the latest turn. A lost reply
// is asked once more with the same id, which the daemon answers with the
// export that id already started.
func CreateTraceExport(ctx context.Context, conn *Connection, sessionID, id, scope string) (TraceExport, error) {
	if id == "" || !slices.Contains(exportScopes, scope) {
		return TraceExport{}, errors.New("an export needs an id and a scope of session or turn")
	}
	op := operation{Name: "start export", BuildRequest: protocol.NewCreateExportRequest(sessionID), Body: protocol.ExportCreate{ID: id, Scope: scope}, Policy: noRecovery, Statuses: []int{200, 202}}
	export, err := exportRequest(ctx, conn, op, id)
	if _, uncertain := errors.AsType[*UncertainOutcomeError](err); uncertain && ctx.Err() == nil {
		export, err = exportRequest(ctx, conn, op, id)
	}
	if err == nil && export.SessionID != sessionID {
		return TraceExport{}, &ProtocolError{Code: "invalid_response", Operation: op.Name, Field: "session_id", Cause: errors.New("the export belongs to another session")}
	}
	return export, err
}

// ListTraceExports lists session's exports, newest first as the daemon
// orders them.
func ListTraceExports(ctx context.Context, conn *Connection, sessionID string) ([]TraceExport, error) {
	var exports []TraceExport
	params := protocol.ListExportsParams{}
	op := operation{Name: "list exports", BuildRequest: protocol.NewListExportsRequest(sessionID, &params), Policy: readRecovery}
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.ExportJobPage) *string { return page.Next }) {
		if err != nil {
			return nil, err
		}
		for _, w := range page.Items {
			export, err := exportValue(w)
			if err != nil {
				return nil, invalidResponse(op, "items", err)
			}
			if export.SessionID != sessionID {
				return nil, invalidResponse(op, "session_id", errors.New("an export of another session was listed"))
			}
			exports = append(exports, export)
		}
	}
	return exports, nil
}

// GetTraceExport reads one export with the validator approving it needs.
func GetTraceExport(ctx context.Context, conn *Connection, id string) (TraceExport, error) {
	etag := ""
	export, err := exportRequest(ctx, conn, operation{Name: "read export", BuildRequest: protocol.NewGetExportRequest(id), Policy: readRecovery, Validator: &etag}, id)
	export.ETag = etag
	return export, err
}

// GetTraceExportPreview reads one page of the redacted copy, which is the
// exact trace.jsonl the archive will hold. next is empty for the first page.
func GetTraceExportPreview(ctx context.Context, conn *Connection, id, next string) (ExportPreview, error) {
	params := protocol.PreviewExportParams{Next: optionalText(next)}
	return requestAs(ctx, conn, operation{Name: "read export preview", BuildRequest: protocol.NewPreviewExportRequest(id, &params), Policy: readRecovery}, func(w protocol.ExportPreviewPage) (ExportPreview, error) {
		if w.Next != nil && (*w.Next == "" || *w.Next == next) {
			return ExportPreview{}, fieldError("next")
		}
		for _, item := range w.Items {
			if item.Line < 1 || item.Offset < 0 {
				return ExportPreview{}, fieldError("items")
			}
		}
		return ExportPreview{Next: value(w.Next), Lines: w.Items}, nil
	})
}

// ApproveTraceExport records that the person reviewed the redacted copy at
// the revision etag names, which makes it downloadable. A copy that changed
// since is refused.
func ApproveTraceExport(ctx context.Context, conn *Connection, id, etag string) (TraceExport, error) {
	if etag == "" {
		return TraceExport{}, errors.New("approving an export requires the revision you reviewed; refresh it first")
	}
	return exportRequest(ctx, conn, operation{Name: "approve export", BuildRequest: protocol.NewApproveExportRequest(id, &protocol.ApproveExportParams{IfMatch: etag}), Body: protocol.ExportApprove{Reviewed: true}, Policy: noRecovery}, id)
}

// CancelTraceExport stops a running export; nothing of it can be downloaded after.
func CancelTraceExport(ctx context.Context, conn *Connection, id string) (TraceExport, error) {
	return exportRequest(ctx, conn, operation{Name: "cancel export", BuildRequest: protocol.NewCancelExportRequest(id), Policy: noRecovery, Statuses: []int{200, 202}}, id)
}

// DeleteTraceExport removes the redacted copy; the session is untouched.
func DeleteTraceExport(ctx context.Context, conn *Connection, id string) error {
	return requestDone(ctx, conn, operation{Name: "delete export", BuildRequest: protocol.NewDeleteExportRequest(id), Policy: noRecovery, Statuses: []int{200, 204}})
}

// checkDownload refuses a download that could not end well.
func checkDownload(conn *Connection, export TraceExport, path string) error {
	switch {
	case conn == nil:
		return errors.New("not connected to Albedo")
	case export.State != "ready" || export.ArchiveSHA256 == "":
		return errors.New("only an approved export can be downloaded")
	case export.ArchiveBytes > archiveLimit:
		return fmt.Errorf("the archive is %d bytes, more than this client's limit of %d", export.ArchiveBytes, archiveLimit)
	case !filepath.IsAbs(path):
		return errors.New("the archive path must be absolute")
	}
	return nil
}

// DownloadTraceExport streams a ready export's archive to path, which
// archive.Path resolved. The bytes go to a private temporary file beside it;
// a cut-off transfer resumes with a range request against the same archive.
// The file must have the export's size and sha256 and hold the archive's
// three entries and nothing else before it takes the path. A file already
// there is replaced only when replace says the person agreed. A failure or
// cancel leaves nothing behind. progress, when given, hears the bytes
// written and the archive's size.
func DownloadTraceExport(ctx context.Context, conn *Connection, export TraceExport, path string, replace bool, progress func(done, total int64)) (ArchiveDownload, error) {
	if err := checkDownload(conn, export, path); err != nil {
		return ArchiveDownload{}, err
	}
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.partial")
	if err != nil {
		return ArchiveDownload{}, err
	}
	d := &archiveDownload{file: file, sum: sha256.New(), total: export.ArchiveBytes, report: progress, id: export.ID, etag: `"sha256-` + export.ArchiveSHA256 + `"`}
	err = d.receive(ctx, conn, export.ArchiveSHA256)
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = archive.Place(file.Name(), path, replace)
	}
	if err != nil {
		_ = os.Remove(file.Name())
		return ArchiveDownload{}, err
	}
	return ArchiveDownload{Path: path, Bytes: d.written}, nil
}

// archiveDownload is one archive arriving in a private file, possibly over
// several requests.
type archiveDownload struct {
	file   *os.File
	sum    hash.Hash
	report func(done, total int64)
	// failed is the local file's write failure, which no retry mends.
	failed  error
	id      string
	etag    string
	written int64
	total   int64
}

// resumableError is a transfer that broke off and may continue from the
// bytes already written.
type resumableError struct{ cause error }

func (e *resumableError) Error() string { return e.cause.Error() }
func (e *resumableError) Unwrap() error { return e.cause }

// receive writes the whole archive, resuming a transfer that breaks off, and
// checks it is the one approved.
func (d *archiveDownload) receive(ctx context.Context, conn *Connection, digest string) error {
	op := operation{Name: "download export", Policy: readRecovery}
	var err error
	for range 3 {
		err = d.fetch(ctx, conn, op)
		resumable := &resumableError{}
		if err == nil || !errors.As(err, &resumable) || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return errors.Join(err, ctx.Err())
	}
	if hex.EncodeToString(d.sum.Sum(nil)) != digest {
		return errors.New("the archive does not match the sha256 the daemon reported")
	}
	if err := archive.Check(d.file, d.written); err != nil {
		return err
	}
	return d.file.Sync()
}

// fetch asks for the rest of the archive and appends it. A daemon that
// answers a range request with the whole archive starts the file again.
func (d *archiveDownload) fetch(ctx context.Context, conn *Connection, op operation) error {
	params := protocol.DownloadExportParams{}
	if d.written > 0 {
		params.Range, params.IfRange = new(fmt.Sprintf("bytes=%d-", d.written)), &d.etag
	}
	op.BuildRequest = protocol.NewDownloadExportRequest(d.id, &params)
	snapshot, err := conn.binding().operationEndpoint(op)
	if err != nil {
		return err
	}
	req, err := operationRequest(ctx, snapshot, op, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/zip")
	// Identity keeps Content-Length, which tells a cut-off body apart.
	req.Header.Set("Accept-Encoding", "identity")
	res, err := conn.HTTPClient().Do(req)
	if err == nil && res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		err = readHTTPError(res)
		_ = res.Body.Close()
	}
	if err != nil {
		recovered, recoveryErr := conn.binding().recoverOperation(ctx, op, snapshot, err, 0)
		if recoveryErr != nil {
			return recoveryErr
		}
		if recovered {
			return &resumableError{err}
		}
		return err
	}
	defer func() { _ = res.Body.Close() }()
	return d.accept(res, op)
}

// accept appends the body of an answer that carries this archive.
func (d *archiveDownload) accept(res *http.Response, op operation) error {
	if media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); media != "application/zip" {
		return &ProtocolError{Code: "invalid_response", Operation: op.Name, Field: "content type", Cause: fmt.Errorf("expected application/zip, got %q", res.Header.Get("Content-Type"))}
	}
	if etag := res.Header.Get("ETag"); etag != "" && etag != d.etag {
		return errors.New("the daemon is serving a different archive than the one approved")
	}
	if res.StatusCode == http.StatusPartialContent {
		var from int64
		if _, scanErr := fmt.Sscanf(res.Header.Get("Content-Range"), "bytes %d-", &from); scanErr != nil || from != d.written {
			return &ProtocolError{Code: "invalid_response", Operation: op.Name, Field: "content range", Cause: fmt.Errorf("asked from byte %d, got %q", d.written, res.Header.Get("Content-Range"))}
		}
	} else if d.written > 0 {
		if err := d.restart(); err != nil {
			return err
		}
	}
	_, err := io.Copy(d, io.LimitReader(res.Body, d.total-d.written+1))
	switch {
	case d.failed != nil:
		return d.failed
	case d.written > d.total:
		return fmt.Errorf("the archive is longer than the %d bytes the daemon reported", d.total)
	case err != nil:
		return &resumableError{fmt.Errorf("the archive download stopped after %d of %d bytes: %w", d.written, d.total, err)}
	case d.written < d.total:
		return &resumableError{fmt.Errorf("the archive download stopped after %d of %d bytes", d.written, d.total)}
	}
	return nil
}

// restart empties the file for an archive sent again from its start.
func (d *archiveDownload) restart() error {
	if _, err := d.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := d.file.Truncate(0); err != nil {
		return err
	}
	d.sum.Reset()
	d.written = 0
	return nil
}

func (d *archiveDownload) Write(p []byte) (int, error) {
	n, err := d.file.Write(p)
	if err != nil {
		d.failed = err
	}
	d.sum.Write(p[:n])
	d.written += int64(n)
	if d.report != nil {
		d.report(d.written, d.total)
	}
	return n, err
}
