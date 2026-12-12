package tui

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/daemon"
)

// transcriptState buffers streamed entries and tracks the turn in progress.
type transcriptState struct {
	// Live thoughts are timed here; replayed thoughts carry daemon elapsed time.
	thinkingSince time.Time
	// Summarized thinking arrives after it is written, so its start is the last
	// live event other than thinking rather than its first received delta.
	lastEvent time.Time
	turn      *openTurn
	// Only the current update path appends to activeBuffer. Retained model
	// copies read activeText, whose bytes stay unchanged after each append.
	activeBuffer     *strings.Builder
	liveIDs          map[string]bool
	pendingCanonical *BoundedHistory
	activeKind       ActiveStreamKind
	activeText       string
	activeMessageID  string
	thoughtMs        int64
}

func newTranscriptState() transcriptState {
	return transcriptState{}
}

func (t *transcriptState) resetStream() {
	t.activeKind, t.activeText = StreamKindNone, ""
	t.activeBuffer = nil
	t.activeMessageID = ""
	t.liveIDs = nil
	t.pendingCanonical = nil
}

func (t *transcriptState) activeEntryKind() EntryKind {
	if t.activeKind == StreamKindThinking {
		return EntryThinking
	}
	return EntryAssistant
}

func (t *transcriptState) settle(agentName string) []HistoryEntry {
	var entries []HistoryEntry
	if t.activeKind != StreamKindNone && t.activeText != "" {
		entry := HistoryEntry{
			MessageID: t.activeMessageID,
			Kind:      t.activeEntryKind(),
			Speaker:   agentName,
			Text:      strings.Clone(t.activeText),
			Timestamp: time.Now().UnixMilli(),
		}
		if entry.Kind == EntryThinking {
			entry.ElapsedMs = t.thoughtMs
			if !t.thinkingSince.IsZero() {
				entry.ElapsedMs = time.Since(t.thinkingSince).Milliseconds()
			}
		}
		entries = append(entries, entry)
	}
	t.activeKind, t.activeText = StreamKindNone, ""
	t.activeBuffer = nil
	t.activeMessageID = ""
	t.thinkingSince, t.thoughtMs = time.Time{}, 0
	return entries
}

func (t *transcriptState) streamDelta(kind ActiveStreamKind, text, agentName, messageID string) []HistoryEntry {
	if text == "" {
		return nil
	}
	t.turnIsLive()
	t.turn.answered = true
	var entries []HistoryEntry
	if t.activeKind != kind || t.activeMessageID != messageID {
		entries = t.settle(agentName)
		t.activeKind = kind
		t.activeMessageID = messageID
	}
	if t.activeBuffer == nil {
		t.activeBuffer = new(strings.Builder)
	}
	if messageID != "" {
		if t.liveIDs == nil {
			t.liveIDs = map[string]bool{}
		}
		t.liveIDs[messageID] = true
	}
	t.activeBuffer.WriteString(text)
	t.activeText = t.activeBuffer.String()
	if len(t.activeText) > MaxLiveStreamBytes {
		// One long thought splits into entries, each timed from its own start.
		watched := !t.thinkingSince.IsZero()
		entries = append(entries, t.settle(agentName)...)
		t.activeKind = kind
		t.activeMessageID = messageID
		if watched {
			t.thinkingSince = time.Now()
		}
	}
	return entries
}

// apply returns newly settled entries. The history owner stamps committed rows.
func (t *transcriptState) apply(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	if shouldSkipStreamEvent(evt) || t.bufferPendingCanonical(evt, agentName) {
		return nil
	}
	thoughtStart := t.markEventTime(evt)
	if entries, handled := t.applyStreamControlEvent(evt, agentName); handled {
		return entries
	}
	return t.applyStreamContentEvent(evt, agentName, thoughtStart)
}

func (t *transcriptState) applyStreamControlEvent(evt daemon.StreamEvent, agentName string) ([]HistoryEntry, bool) {
	switch evt.Type {
	case daemon.EventReset:
		t.resetStream()
		t.thinkingSince, t.thoughtMs = time.Time{}, 0
		t.turn = nil
		return nil, true
	case daemon.EventRetry:
		t.resetStream()
		return nil, true
	case daemon.EventCommitted:
		return t.applyCommitted(evt), true
	case daemon.EventUsage:
		return t.applyUsage(evt, agentName), true
	case daemon.EventTurnCompleted:
		return t.applyTurnCompleted(evt, agentName), true
	case daemon.EventInterrupted:
		return t.applyInterrupted(agentName), true
	case daemon.EventUser, daemon.EventText, daemon.EventThinking, daemon.EventToolProgress,
		daemon.EventTool, daemon.EventMessage, daemon.EventNote, daemon.EventError,
		daemon.EventCompacted, daemon.EventTurnMembership, daemon.EventKernel,
		daemon.EventGlances, daemon.EventInvalidate, daemon.EventShellCommand,
		daemon.EventSideQuestion:
		return nil, false
	}
	return nil, false
}

func (t *transcriptState) applyStreamContentEvent(evt daemon.StreamEvent, agentName string, thoughtStart time.Time) []HistoryEntry {
	switch evt.Type {
	case daemon.EventUser:
		return t.applyUser(evt, agentName)
	case daemon.EventText:
		return t.streamDelta(StreamKindText, evt.Text, agentName, evt.MessageID)
	case daemon.EventThinking:
		return t.applyThinking(evt, agentName, thoughtStart)
	case daemon.EventToolProgress:
		return t.applyToolProgress(evt, agentName)
	case daemon.EventTool:
		return t.applyTool(evt, agentName)
	case daemon.EventMessage:
		return t.applyMessage(evt, agentName)
	case daemon.EventNote:
		return t.applyNote(evt, agentName)
	case daemon.EventError:
		return t.applyError(evt, agentName)
	case daemon.EventCompacted:
		return t.applyCompacted(evt, agentName)
	case daemon.EventReset, daemon.EventRetry, daemon.EventCommitted, daemon.EventUsage,
		daemon.EventTurnCompleted, daemon.EventInterrupted, daemon.EventTurnMembership,
		daemon.EventKernel, daemon.EventGlances, daemon.EventInvalidate,
		daemon.EventShellCommand, daemon.EventSideQuestion:
		return nil
	}
	return nil
}

func shouldSkipStreamEvent(evt daemon.StreamEvent) bool {
	// Empty provider records and agent progress are observations, not replies.
	return evt.Type == daemon.EventMessage && evt.Text == "" || evt.Type == daemon.EventNote && evt.Origin == "agent"
}

func (t *transcriptState) markEventTime(evt daemon.StreamEvent) time.Time {
	thoughtStart := cmp.Or(t.lastEvent, time.Now())
	if !evt.Replayed && evt.Type != daemon.EventThinking {
		t.lastEvent = time.Now()
	}
	return thoughtStart
}

func (t *transcriptState) applyToolProgress(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	if !evt.Replayed {
		t.turnIsLive()
		if evt.Progress != nil {
			return t.settle(agentName)
		}
	}
	return nil
}

func (t *transcriptState) applyUsage(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	entries := t.settle(agentName)
	if t.turn != nil {
		t.turn.measure(evt.Usage)
	}
	return entries
}

func (t *transcriptState) bufferPendingCanonical(evt daemon.StreamEvent, agentName string) bool {
	if evt.EntryID == "" || evt.Replayed || len(t.liveIDs) == 0 {
		return false
	}
	entry := HistoryEntry{ID: evt.EntryID, Seq: evt.Position, Kind: EntryAssistant, Speaker: cmp.Or(evt.Speaker, agentName), Text: evt.Text, ElapsedMs: evt.ElapsedMs}
	switch evt.Type {
	case daemon.EventMessage:
	case daemon.EventThinking:
		entry.Kind = EntryThinking
	case daemon.EventNote:
		// A stopped response commits its note with its text.
		entry.Kind, entry.Speaker, entry.NoteOrigin = EntryNote, "", evt.Origin
	case daemon.EventReset, daemon.EventRetry, daemon.EventText, daemon.EventError,
		daemon.EventInterrupted, daemon.EventUser, daemon.EventTurnMembership,
		daemon.EventTurnCompleted, daemon.EventCompacted, daemon.EventToolProgress,
		daemon.EventTool, daemon.EventUsage, daemon.EventKernel, daemon.EventGlances,
		daemon.EventInvalidate, daemon.EventCommitted, daemon.EventShellCommand,
		daemon.EventSideQuestion:
		return false
	default:
		return false
	}
	if t.pendingCanonical == nil {
		t.pendingCanonical = NewBoundedHistory(500, 2*1024*1024)
	}
	if evt.Timestamp != nil {
		entry.Timestamp = *evt.Timestamp
	}
	if !t.pendingCanonical.Replace(entry) {
		t.pendingCanonical.Append(entry)
	}
	return true
}

func (t *transcriptState) applyCommitted(evt daemon.StreamEvent) []HistoryEntry {
	if evt.ReplacesAllLive || slices.Contains(evt.ReplacesLiveIDs, t.activeMessageID) {
		t.activeKind = StreamKindNone
		t.activeText = ""
		t.activeBuffer = nil
		t.activeMessageID = ""
		t.thinkingSince = time.Time{}
	}
	if evt.ReplacesAllLive {
		t.liveIDs = nil
	}
	for _, id := range evt.ReplacesLiveIDs {
		delete(t.liveIDs, id)
	}
	if t.pendingCanonical == nil {
		return nil
	}
	entries := t.pendingCanonical.Entries()
	t.pendingCanonical = nil
	return entries
}

func (t *transcriptState) applyUser(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	entries := t.settle(agentName)
	speaker := inputSpeaker(evt)
	var ts int64
	if evt.Timestamp != nil && *evt.Timestamp > 0 {
		ts = *evt.Timestamp
	}
	// Your message closes the previous turn. Other sources open a turn
	// only when none is in flight.
	opens := t.turn == nil || evt.Source.FromPerson()
	if opens {
		entries = append(entries, t.closeTurn(false)...)
	}
	entries = append(entries, HistoryEntry{
		Kind: EntryUser, ID: evt.EntryID, Seq: evt.Position, Source: evt.Source, MailKind: evt.MailKind, SenderSessionID: evt.SenderSessionID, Speaker: speaker, Text: evt.Text, Images: evt.Images,
		Skill: evt.Skill, Timestamp: ts,
	})
	if opens {
		t.turn = newOpenTurn(ts)
	}
	return entries
}

func (t *transcriptState) applyThinking(evt daemon.StreamEvent, agentName string, thoughtStart time.Time) []HistoryEntry {
	if evt.EntryID != "" {
		entries := t.settle(agentName)
		return append(entries, HistoryEntry{ID: evt.EntryID, Seq: evt.Position, Kind: EntryThinking, Speaker: agentName, Text: evt.Text, ElapsedMs: evt.ElapsedMs})
	}
	var entries []HistoryEntry
	if t.activeKind != StreamKindThinking || t.activeMessageID != evt.MessageID {
		entries = t.settle(agentName)
		t.activeKind = StreamKindThinking
		t.activeMessageID = evt.MessageID
		if !evt.Replayed {
			t.thinkingSince = thoughtStart
		}
	}
	if evt.ElapsedObserved && !evt.Replayed {
		t.thinkingSince = time.Time{}
		t.thoughtMs = evt.ElapsedMs
	} else {
		t.thoughtMs += evt.ElapsedMs
	}
	return append(entries, t.streamDelta(StreamKindThinking, evt.Text, agentName, evt.MessageID)...)
}

func (t *transcriptState) applyTool(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	stamp := eventTime(evt)
	entries := t.settle(agentName)
	entries = append(entries, HistoryEntry{
		Kind: EntryTool, ID: evt.EntryID, Seq: evt.Position, ToolName: evt.ToolName, ToolArgs: evt.ToolArgs,
		ToolResult: evt.ToolResult, ToolStatus: evt.ToolStatus, ToolTrace: evt.ToolTrace, ToolTitle: evt.ToolTitle, Images: evt.Images,
		Timestamp: stamp,
	})
	if t.turn == nil {
		t.turn = newOpenTurn(stamp)
	}
	t.turn.tools++
	t.turn.touch(evt.Timestamp)
	return entries
}

func (t *transcriptState) applyMessage(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	entries := t.settle(agentName)
	var ts int64
	if evt.Timestamp != nil && *evt.Timestamp > 0 {
		ts = *evt.Timestamp
	}
	entries = append(entries, HistoryEntry{Kind: EntryAssistant, ID: evt.EntryID, Seq: evt.Position, Speaker: cmp.Or(evt.Speaker, agentName), Text: evt.Text, Timestamp: ts})
	if t.turn == nil {
		t.turn = newOpenTurn(ts)
	}
	t.turn.answered = true
	t.turn.touch(evt.Timestamp)
	return entries
}

func (t *transcriptState) applyNote(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	entries := t.settle(agentName)
	stamp := eventTime(evt)
	entries = append(entries, HistoryEntry{Kind: EntryNote, NoteOrigin: evt.Origin, ID: evt.EntryID, Seq: evt.Position, Text: evt.Text, Timestamp: stamp})
	// Salvaged history records the outcome in a daemon note. Live turns
	// receive a separate completion event after the note is committed.
	if evt.Replayed && evt.Origin == "note" {
		suffix, matched := strings.CutPrefix(evt.Text, "The user stopped this response here.")
		stopped := matched && (suffix == "" || strings.HasPrefix(suffix, " A call to ") || strings.HasPrefix(suffix, " Calls to "))
		failed := strings.HasPrefix(evt.Text, "This response stopped here: ")
		if stopped || failed {
			if t.turn == nil {
				t.turn = newOpenTurn(stamp)
			}
			t.turn.touch(&stamp)
			t.turn.failed = failed
			entries = append(entries, t.closeTurn(stopped)...)
		}
	}
	return entries
}

func (t *transcriptState) applyError(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	entries := t.settle(agentName)
	entries = append(entries, HistoryEntry{Kind: EntryError, Text: evt.Text, Timestamp: time.Now().UnixMilli()})
	if t.turn != nil {
		t.turn.failed = true
		entries = append(entries, t.closeTurn(false)...)
	}
	return entries
}

func (t *transcriptState) applyCompacted(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	entries := t.settle(agentName)
	return append(entries, HistoryEntry{
		Kind: EntryCompacted, ID: evt.EntryID, Seq: evt.Position, Text: evt.Summary, Evicted: evt.Evicted,
		Strategy: evt.Strategy, Timestamp: time.Now().UnixMilli(),
	})
}

func (t *transcriptState) applyTurnCompleted(evt daemon.StreamEvent, agentName string) []HistoryEntry {
	entries := t.settle(agentName)
	if t.turn != nil {
		t.turn.failed = t.turn.failed || evt.Outcome == daemon.OutcomeFailed
		entries = append(entries, t.closeTurn(evt.Outcome == daemon.OutcomeInterrupted)...)
	}
	return entries
}

func (t *transcriptState) applyInterrupted(agentName string) []HistoryEntry {
	entries := t.settle(agentName)
	if t.turn != nil {
		return append(entries, t.closeTurn(true)...)
	}
	return append(entries, HistoryEntry{Kind: EntryNote, Text: "stopped by you", Timestamp: time.Now().UnixMilli()})
}

func eventTime(evt daemon.StreamEvent) int64 {
	if evt.Timestamp != nil && *evt.Timestamp > 0 {
		return *evt.Timestamp
	}
	return time.Now().UnixMilli()
}

// A page boundary settles buffered text but does not finish the turn.
// History retention is applied by the caller.
func replayTranscript(events []daemon.StreamEvent, agentName string) ([]HistoryEntry, *openTurn) {
	state := newTranscriptState()
	var entries []HistoryEntry
	for _, evt := range events {
		entries = append(entries, state.apply(evt, agentName)...)
		if evt.Type == daemon.EventReset {
			entries = nil
		}
		if evt.Replayed && evt.Position > 0 {
			stampTrailingEntries(entries, evt.Position)
		}
	}
	return append(entries, state.settle(agentName)...), state.turn
}

// openTurn follows the turn in flight until its signoff.
type openTurn struct {
	// cacheLosses is what each call of the turn lost from its cache, by the
	// call's record time, so a usage record that arrives again counts once.
	cacheLosses map[int64]cacheLoss
	// Unix timestamps in milliseconds.
	start, last int64
	tools       int
	// tokensPerSecond is the rate of the latest call that reported its timing.
	// A usage record can arrive again, so it replaces the rate, never adds to it.
	tokensPerSecond float64
	// A live turn ends now, rather than at its last replayed event.
	live   bool
	failed bool
	// answered is whether the agent wrote anything; a turn opened by a note
	// it never answered has nothing to sign off.
	answered bool
}

// cacheLoss is what a call read uncached that the call before it left cached:
// Miss when the provider let it go, Drift when albedo's own prefix changed.
type cacheLoss struct{ Miss, Drift int }

func newOpenTurn(ts int64) *openTurn {
	if ts == 0 {
		ts = time.Now().UnixMilli()
	}
	return &openTurn{start: ts, last: ts}
}

func (t *openTurn) touch(ts *int64) {
	if ts != nil && *ts > t.last {
		t.last = *ts
	}
}

// measure takes the rate and the cache miss of a usage record that carries them.
func (t *openTurn) measure(usage *daemon.Usage) {
	if usage == nil {
		return
	}
	if usage.TokensPerSecond != nil && *usage.TokensPerSecond > 0 {
		t.tokensPerSecond = *usage.TokensPerSecond
	}
	loss := cacheLoss{reportedTokens(usage.CacheMissTokens), reportedTokens(usage.CacheDriftTokens)}
	if loss != (cacheLoss{}) && usage.RecordedAt != nil {
		if t.cacheLosses == nil {
			t.cacheLosses = map[int64]cacheLoss{}
		}
		t.cacheLosses[*usage.RecordedAt] = loss
	}
}

func (t *openTurn) cacheLoss() cacheLoss {
	var total cacheLoss
	for _, loss := range t.cacheLosses {
		total.Miss += loss.Miss
		total.Drift += loss.Drift
	}
	return total
}

// reportedTokens is a usage count, 0 when the record has none.
func reportedTokens(count *int) int {
	if count == nil || *count < 0 {
		return 0
	}
	return *count
}

// An idle status racing the first event must not sign a turn off early.
func (t *openTurn) begun() bool {
	return t.live || t.tools > 0 || t.last > t.start
}

func (t *transcriptState) turnIsLive() {
	if t.turn == nil {
		t.turn = newOpenTurn(0)
	}
	t.turn.live = true
}

func (t *transcriptState) closeTurn(stopped bool) []HistoryEntry {
	turn := t.turn
	if turn == nil {
		return nil
	}
	t.turn, t.lastEvent = nil, time.Time{}
	if !turn.answered && turn.tools == 0 && !turn.failed && !stopped {
		return nil
	}
	end := turn.last
	if turn.live {
		end = max(end, time.Now().UnixMilli())
	}
	elapsed := end - turn.start
	loss := turn.cacheLoss()
	return []HistoryEntry{{
		Kind: EntryTurnEnd, Mood: outcome(turn.failed, stopped, elapsed),
		ElapsedMs: elapsed, Tools: turn.tools, Timestamp: end,
		TokensPerSecond: turn.tokensPerSecond, CacheMissTokens: loss.Miss, CacheDriftTokens: loss.Drift,
	}}
}

func inputSpeaker(evt daemon.StreamEvent) string {
	switch evt.Source {
	case daemon.SourceMail:
		return cmp.Or(evt.Speaker, "Agent")
	case daemon.SourceEvent:
		// Named by its producer, such as discord.
		return cmp.Or(evt.Speaker, "event")
	case daemon.SourceChat, daemon.SourceWebhook, daemon.SourceScheduled, daemon.SourceContinue:
	}
	if evt.Source.FromPerson() {
		return "You"
	}
	return string(evt.Source)
}
