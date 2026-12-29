package transcript

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/daemon"
)

// State buffers streamed entries and tracks the turn in progress.
type State struct {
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
	activeKind       activeStreamKind
	activeText       string
	activeMessageID  string
	thoughtMs        int64
}

// mergeOlderTurn incorporates a historical partial turn into the active one.
// An idle transcript without an active turn needs a historical signoff instead.
func (t *State) mergeOlderTurn(older *openTurn, tools int, idle bool) bool {
	if t.turn != nil {
		t.turn.mergeOlder(older, tools)
		return false
	}
	if idle {
		return true
	}
	t.turn = older
	return false
}

func (t *State) ResetStream() {
	t.activeKind, t.activeText = streamKindNone, ""
	t.activeBuffer = nil
	t.activeMessageID = ""
	t.liveIDs = nil
	t.pendingCanonical = nil
}

func (t *State) activeEntryKind() EntryKind {
	if t.activeKind == streamKindThinking {
		return EntryThinking
	}
	return EntryAssistant
}

func (t *State) Settle(agentName string) []Entry {
	var entries []Entry
	if t.activeKind != streamKindNone && t.activeText != "" {
		at := time.Now().UnixMilli()
		elapsed := int64(0)
		if t.activeKind == streamKindThinking {
			elapsed = t.thoughtMs
			if t.TimingThought() {
				elapsed = time.Since(t.thinkingSince).Milliseconds()
			}
		}
		entry := Entry{
			MessageID: t.activeMessageID,
			Kind:      t.activeEntryKind(),
			Speaker:   agentName,
			Text:      strings.Clone(t.activeText),
			Timestamp: at,
			ElapsedMs: elapsed,
		}
		entries = append(entries, entry)
	}
	t.activeKind, t.activeText = streamKindNone, ""
	t.activeBuffer = nil
	t.activeMessageID = ""
	t.thinkingSince, t.thoughtMs = time.Time{}, 0
	return entries
}

func (t *State) streamDelta(kind activeStreamKind, text, agentName, messageID string) []Entry {
	if text == "" {
		return nil
	}
	t.turn = t.turn.resumeLive()
	t.turn.recordAnswer(nil)
	var entries []Entry
	if t.activeKind != kind || t.activeMessageID != messageID {
		entries = t.Settle(agentName)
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
	if len(t.activeText) > maxLiveStreamBytes {
		// One long thought splits into entries, each timed from its own start.
		watched := t.TimingThought()
		entries = append(entries, t.Settle(agentName)...)
		t.activeKind = kind
		t.activeMessageID = messageID
		if watched {
			t.thinkingSince = time.Now()
		}
	}
	return entries
}

// Apply returns newly settled entries. The history owner stamps committed rows.
func (t *State) Apply(evt daemon.StreamEvent, agentName string) []Entry {
	if shouldSkipStreamEvent(evt) || t.bufferPendingCanonical(evt, agentName) {
		return nil
	}
	thoughtStart := t.markEventTime(evt)
	if entries, handled := t.applyStreamControlEvent(evt, agentName); handled {
		return entries
	}
	return t.applyStreamContentEvent(evt, agentName, thoughtStart)
}

func (t *State) applyStreamControlEvent(evt daemon.StreamEvent, agentName string) ([]Entry, bool) {
	switch evt.Type {
	case daemon.EventReset:
		t.ResetStream()
		t.thinkingSince, t.thoughtMs = time.Time{}, 0
		t.turn = nil
		return nil, true
	case daemon.EventRetry:
		t.ResetStream()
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

func (t *State) applyStreamContentEvent(evt daemon.StreamEvent, agentName string, thoughtStart time.Time) []Entry {
	switch evt.Type {
	case daemon.EventUser:
		return t.applyUser(evt, agentName)
	case daemon.EventText:
		return t.streamDelta(streamKindText, evt.Text, agentName, evt.MessageID)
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

func (t *State) markEventTime(evt daemon.StreamEvent) time.Time {
	thoughtStart := cmp.Or(t.lastEvent, time.Now())
	if !evt.Replayed && evt.Type != daemon.EventThinking {
		t.lastEvent = time.Now()
	}
	return thoughtStart
}

func (t *State) applyToolProgress(evt daemon.StreamEvent, agentName string) []Entry {
	if !evt.Replayed {
		t.turn = t.turn.resumeLive()
		if evt.Progress != nil {
			return t.Settle(agentName)
		}
	}
	return nil
}

func (t *State) applyUsage(evt daemon.StreamEvent, agentName string) []Entry {
	entries := t.Settle(agentName)
	if t.turn != nil {
		t.turn.measure(evt.Usage)
	}
	return entries
}

func (t *State) bufferPendingCanonical(evt daemon.StreamEvent, agentName string) bool {
	if evt.EntryID == "" || evt.Replayed || len(t.liveIDs) == 0 {
		return false
	}
	kind, speaker, origin := EntryAssistant, cmp.Or(evt.Speaker, agentName), ""
	switch evt.Type {
	case daemon.EventMessage:
	case daemon.EventThinking:
		kind = EntryThinking
	case daemon.EventNote:
		// A stopped response commits its note with its text.
		kind, speaker, origin = EntryNote, "", evt.Origin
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
	var at int64
	if evt.Timestamp != nil {
		at = *evt.Timestamp
	}
	entry := Entry{
		ID: evt.EntryID, Seq: evt.Position, Kind: kind, Speaker: speaker,
		Text: evt.Text, ElapsedMs: evt.ElapsedMs, NoteOrigin: origin, Timestamp: at,
	}
	if !t.pendingCanonical.Replace(entry) {
		t.pendingCanonical.Append(entry)
	}
	return true
}

func (t *State) applyCommitted(evt daemon.StreamEvent) []Entry {
	if evt.ReplacesAllLive || slices.Contains(evt.ReplacesLiveIDs, t.activeMessageID) {
		t.activeKind = streamKindNone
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

func (t *State) applyUser(evt daemon.StreamEvent, agentName string) []Entry {
	entries := t.Settle(agentName)
	speaker := inputSpeaker(evt)
	var ts int64
	if evt.Timestamp != nil && *evt.Timestamp > 0 {
		ts = *evt.Timestamp
	}
	// Your message closes the previous turn. Other sources open a turn
	// only when none is in flight.
	opens := t.turn == nil || evt.Source.FromPerson()
	if opens {
		entries = append(entries, t.CloseTurn(false)...)
	}
	entries = append(entries, Entry{
		Kind: EntryUser, ID: evt.EntryID, Seq: evt.Position, Source: evt.Source, MailKind: evt.MailKind, SenderSessionID: evt.SenderSessionID, MailAnswer: evt.MailAnswer, Speaker: speaker, Text: evt.Text,
		Images: evt.Images,
		Skill:  evt.Skill, Timestamp: ts,
	})
	if opens {
		t.turn = newOpenTurn(ts)
	}
	return entries
}

func (t *State) applyThinking(evt daemon.StreamEvent, agentName string, thoughtStart time.Time) []Entry {
	if evt.EntryID != "" {
		entries := t.Settle(agentName)
		return append(entries, Entry{ID: evt.EntryID, Seq: evt.Position, Kind: EntryThinking, Speaker: agentName, Text: evt.Text, ElapsedMs: evt.ElapsedMs})
	}
	var entries []Entry
	if t.activeKind != streamKindThinking || t.activeMessageID != evt.MessageID {
		entries = t.Settle(agentName)
		t.activeKind = streamKindThinking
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
	return append(entries, t.streamDelta(streamKindThinking, evt.Text, agentName, evt.MessageID)...)
}

func (t *State) applyTool(evt daemon.StreamEvent, agentName string) []Entry {
	stamp := eventTime(evt)
	entries := t.Settle(agentName)
	entries = append(entries, Entry{
		Kind: EntryTool, ID: evt.EntryID, Seq: evt.Position, ToolName: evt.ToolName, ToolArgs: evt.ToolArgs,
		ToolResult: evt.ToolResult, ToolStatus: evt.ToolStatus, ToolTrace: evt.ToolTrace, ToolTitle: evt.ToolTitle, Images: evt.Images,
		Timestamp: stamp,
	})
	if t.turn == nil {
		t.turn = newOpenTurn(stamp)
	}
	t.turn.recordTool(evt.Timestamp)
	return entries
}

func (t *State) applyMessage(evt daemon.StreamEvent, agentName string) []Entry {
	entries := t.Settle(agentName)
	var ts int64
	if evt.Timestamp != nil && *evt.Timestamp > 0 {
		ts = *evt.Timestamp
	}
	entries = append(entries, Entry{Kind: EntryAssistant, ID: evt.EntryID, Seq: evt.Position, Speaker: cmp.Or(evt.Speaker, agentName), Text: evt.Text, Timestamp: ts})
	if t.turn == nil {
		t.turn = newOpenTurn(ts)
	}
	t.turn.recordAnswer(evt.Timestamp)
	return entries
}

func (t *State) applyNote(evt daemon.StreamEvent, agentName string) []Entry {
	entries := t.Settle(agentName)
	stamp := eventTime(evt)
	entries = append(entries, Entry{Kind: EntryNote, NoteOrigin: evt.Origin, ID: evt.EntryID, Seq: evt.Position, Text: evt.Text, Timestamp: stamp})
	// Salvaged history records the Outcome in a daemon note. Live turns
	// receive a separate completion event after the note is committed.
	if evt.Replayed && evt.Origin == "note" {
		suffix, matched := strings.CutPrefix(evt.Text, "The user stopped this response here.")
		stopped := matched && (suffix == "" || strings.HasPrefix(suffix, " A call to ") || strings.HasPrefix(suffix, " Calls to "))
		failed := strings.HasPrefix(evt.Text, "This response stopped here: ")
		if stopped || failed {
			if t.turn == nil {
				t.turn = newOpenTurn(stamp)
			}
			t.turn.recordRecoveredOutcome(failed, stamp)
			entries = append(entries, t.CloseTurn(stopped)...)
		}
	}
	return entries
}

func (t *State) applyError(evt daemon.StreamEvent, agentName string) []Entry {
	entries := t.Settle(agentName)
	entries = append(entries, Entry{Kind: EntryError, Text: evt.Text, Timestamp: time.Now().UnixMilli()})
	if t.turn != nil {
		t.turn.recordOutcome(true, nil)
		entries = append(entries, t.CloseTurn(false)...)
	}
	return entries
}

func (t *State) applyCompacted(evt daemon.StreamEvent, agentName string) []Entry {
	entries := t.Settle(agentName)
	return append(entries, Entry{
		Kind: EntryCompacted, ID: evt.EntryID, Seq: evt.Position, Text: evt.Summary, Evicted: evt.Evicted,
		Strategy: evt.Strategy, Timestamp: time.Now().UnixMilli(),
	})
}

func (t *State) applyTurnCompleted(evt daemon.StreamEvent, agentName string) []Entry {
	entries := t.Settle(agentName)
	if t.turn != nil {
		t.turn.recordOutcome(evt.Outcome == daemon.OutcomeFailed, nil)
		entries = append(entries, t.CloseTurn(evt.Outcome == daemon.OutcomeInterrupted)...)
	}
	return entries
}

func (t *State) applyInterrupted(agentName string) []Entry {
	entries := t.Settle(agentName)
	if t.turn != nil {
		return append(entries, t.CloseTurn(true)...)
	}
	return append(entries, Entry{Kind: EntryNote, Text: "stopped by you", Timestamp: time.Now().UnixMilli()})
}

func eventTime(evt daemon.StreamEvent) int64 {
	if evt.Timestamp != nil && *evt.Timestamp > 0 {
		return *evt.Timestamp
	}
	return time.Now().UnixMilli()
}

// ReplayTranscript settles buffered text at the page boundary and returns the
// partial turn. The caller applies history retention.
func ReplayTranscript(events []daemon.StreamEvent, agentName string) ([]Entry, *openTurn) {
	var state State
	var entries []Entry
	for _, evt := range events {
		entries = append(entries, state.Apply(evt, agentName)...)
		if evt.Type == daemon.EventReset {
			entries = nil
		}
		if evt.Replayed && evt.Position > 0 {
			stampTrailingEntries(entries, evt.Position)
		}
	}
	return append(entries, state.Settle(agentName)...), state.turn
}

// openTurn follows the turn in flight until its signoff.
type openTurn struct {
	// cacheLosses is what each call of the turn lost from its cache, by the
	// call's record time, so a usage record that arrives again counts once.
	cacheLosses map[string]cacheLoss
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

func (t *openTurn) mergeOlder(older *openTurn, tools int) {
	t.start = min(older.start, t.start)
	t.last = max(older.last, t.last)
	t.answered = t.answered || older.answered
	t.tools = max(t.tools, tools)
}

func (t *openTurn) recordTool(ts *int64) {
	t.tools++
	t.touch(ts)
}

func (t *openTurn) recordAnswer(ts *int64) {
	t.answered = true
	t.touch(ts)
}

func (t *openTurn) recordRecoveredOutcome(failed bool, ts int64) {
	t.failed = failed
	t.touch(&ts)
}

func (t *openTurn) recordOutcome(failed bool, ts *int64) {
	t.failed = t.failed || failed
	t.touch(ts)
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
	if loss != (cacheLoss{}) && usage.ObservedAt != nil {
		if t.cacheLosses == nil {
			t.cacheLosses = map[string]cacheLoss{}
		}
		t.cacheLosses[*usage.ObservedAt] = loss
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
func reportedTokens(count *int64) int {
	if count == nil || *count < 0 {
		return 0
	}
	return int(*count)
}

// An idle status racing the first event must not sign a turn off early.
func (t *openTurn) begun() bool {
	return t.live || t.tools > 0 || t.last > t.start
}

func (t *openTurn) resumeLive() *openTurn {
	if t == nil {
		t = newOpenTurn(0)
	}
	t.live = true
	return t
}

func (t *State) TimingThought() bool {
	return !t.thinkingSince.IsZero()
}

func (t *State) HasLiveOutput() bool {
	return t.activeKind != streamKindNone || t.turn != nil && t.turn.begun()
}

func (t *State) CloseIdleTurn() []Entry {
	if t.turn == nil || !t.turn.begun() {
		return nil
	}
	return t.CloseTurn(false)
}

func (t *State) CloseTurn(stopped bool) []Entry {
	turn := t.turn
	if turn == nil {
		return nil
	}
	t.turn, t.lastEvent = nil, time.Time{}
	return turn.signoff(stopped)
}

func (t *openTurn) signoff(stopped bool) []Entry {
	if !t.answered && t.tools == 0 && !t.failed && !stopped {
		return nil
	}
	end := t.last
	if t.live {
		end = max(end, time.Now().UnixMilli())
	}
	elapsed := end - t.start
	loss := t.cacheLoss()
	return []Entry{{
		Kind: EntryTurnEnd, Mood: Outcome(t.failed, stopped, elapsed),
		ElapsedMs: elapsed, Tools: t.tools, Timestamp: end,
		TokensPerSecond: t.tokensPerSecond, CacheMissTokens: loss.Miss, CacheDriftTokens: loss.Drift,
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

type activeStreamKind string

const (
	streamKindNone     activeStreamKind = ""
	streamKindText     activeStreamKind = "text"
	streamKindThinking activeStreamKind = "thinking"
)

const maxLiveStreamBytes = 64 * 1024

// JoinOlderTurn merges the turn spanning the fetched and retained pages.
// Subsequent live timings and copy targets stay intact.
func (t *State) JoinOlderTurn(history *BoundedHistory, older *openTurn, idle bool) int {
	boundary, tools := history.joinOlderTurn(older)
	if boundary < 0 {
		return -1
	}
	if boundary < history.Len() {
		return history.insertOlderSignoff(boundary, older)
	}
	if t.mergeOlderTurn(older, tools, idle) {
		return history.insertOlderSignoff(history.Len(), older)
	}
	return -1
}

func (h *BoundedHistory) insertOlderSignoff(at int, turn *openTurn) int {
	state := State{turn: turn}
	for _, end := range state.CloseTurn(false) {
		h.insert(at, end)
		return at
	}
	return -1
}

// RecoveredSignoff closes a replayed turn when its session is already idle.
func (t *openTurn) RecoveredSignoff() []Entry {
	return t.signoff(false)
}

func (t *State) GrewFrom(before State) bool {
	return before.activeText != "" && len(t.activeText) > len(before.activeText) &&
		t.activeKind == before.activeKind && t.activeMessageID == before.activeMessageID
}

func (t *State) ActiveEntry(agentName string) (Entry, bool) {
	if t.activeKind == streamKindNone || t.activeText == "" {
		return Entry{}, false
	}
	return Entry{Kind: t.activeEntryKind(), Speaker: agentName, Text: t.activeText, Live: true}, true
}

func (t *State) TurnElapsed(at int64) (int64, bool) {
	if t.turn == nil {
		return 0, false
	}
	return max(0, at-t.turn.start), true
}

func (t *State) Streaming() bool   { return t.activeKind != streamKindNone }
func (t *State) Replying() bool    { return t.activeKind == streamKindText }
func (t *State) HasLiveText() bool { return t.activeText != "" }
func (t *State) HiddenThought(flags DisplayFlags) bool {
	return t.activeKind == streamKindThinking && t.HasLiveText() && !flags.Thinking
}
func (t *State) ThoughtSummary() string { return ThinkingLine(t.activeText) }
