package tui

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/tui/chat/transcript"
	"albedo/cli/internal/tui/screens/pickers/folder"
)

// animating is whether the person is waiting on something: their message is
// on its way, a turn is running, a tool is working, or a host is being
// reached. The face animates through all of it, which is what makes the wait
// readable.
//
// Background work is not a wait. An idle session with jobs running keeps the
// static marker the status line already draws, and the resting poll is what
// notices a job ending, so nothing redraws for as long as the work lasts.
func (m *ChatModel) animating() bool {
	return m.isSending || m.pendingSendCount() > 0 || m.Stopping || m.latestProgress() != nil || m.Status.Running && !m.Status.Idle || m.reaching() != ""
}

func (m *ChatModel) startAnimation() tea.Cmd {
	// a blurred terminal shows nothing anyone reads, so the face waits for focus
	if m.streamStopped || m.blurred || m.animationActive || !m.animating() {
		return nil
	}
	m.animationActive = true
	return m.progressTickCmd()
}

func (m *ChatModel) progressTickCmd() tea.Cmd {
	id, generation := m.SessionID, m.Generation
	return tea.Tick(chrome.FaceInterval, func(at time.Time) tea.Msg { return ChatProgressTickMsg{SessionID: id, Generation: generation, At: at} })
}

// onlyGrew is whether an event did nothing but lengthen the reply streaming
// in, given the stream state and history length from before it.
func (m *ChatModel) onlyGrew(before transcript.State, entries int) bool {
	after := m.transcript
	return after.GrewFrom(before) &&
		m.History.Len() == entries
}

// liveTime is the time on the clock a growing reply's draws are paced by.
func (m *ChatModel) liveTime() time.Time {
	if m.liveNow != nil {
		return m.liveNow()
	}
	return time.Now()
}

// drawLiveLater redraws the growing reply once its interval has passed.
func (m *ChatModel) drawLiveLater() tea.Cmd {
	if m.liveDue {
		return nil
	}
	m.liveDue = true
	id, generation := m.SessionID, m.Generation
	return tea.Tick(m.liveDrawn.Add(m.liveInterval).Sub(m.liveTime()), func(time.Time) tea.Msg {
		return ChatLiveDrawMsg{SessionID: id, Generation: generation}
	})
}

func (m *ChatModel) waitForNextEvent() tea.Cmd {
	sessID, gen, ch, ctx := m.SessionID, m.Generation, m.eventChan, m.streamCtx
	return func() tea.Msg {
		select {
		case evt, ok := <-ch:
			if !ok {
				return ChatStreamClosedMsg{SessionID: sessID, Generation: gen}
			}
			if evt.Event != nil {
				return ChatStreamEventMsg{SessionID: sessID, Generation: gen, Event: *evt.Event}
			}
			return ChatStreamResultMsg{SessionID: sessID, Generation: gen, Err: evt.Err, Recovering: evt.Recovering}
		case <-ctx.Done():
			return ChatStreamClosedMsg{SessionID: sessID, Generation: gen}
		}
	}
}

func (m *ChatModel) startStreamSubscription() tea.Cmd {
	go runStreamSubscription(m.streamCtx, m.client, m.eventChan)
	return m.waitForNextEvent()
}

func runStreamSubscription(ctx context.Context, client *daemon.ChatClient, ch chan<- streamDelivery) {
	defer close(ch)
	defer client.ResetStream()
	recovered := false
	delay := 500 * time.Millisecond
	for ctx.Err() == nil {
		err := client.StreamWithProgress(ctx, olderPageRows, func(evt daemon.StreamEvent) error {
			if !deliverStreamValue(ctx, ch, streamDelivery{Event: &evt}) {
				return ctx.Err()
			}
			return nil
		}, func() { delay = 500 * time.Millisecond })
		if ctx.Err() != nil {
			return
		}
		if handleStreamFailure(ctx, client, ch, err, &recovered) {
			return
		}
		if !waitStreamBackoff(ctx, delay) {
			return
		}
		delay = min(delay*2, 5*time.Second)
	}
}

func deliverStreamValue(ctx context.Context, ch chan<- streamDelivery, value streamDelivery) bool {
	select {
	case ch <- value:
		return true
	case <-ctx.Done():
		return false
	}
}

func handleStreamFailure(ctx context.Context, client *daemon.ChatClient, ch chan<- streamDelivery, err error, recovered *bool) bool {
	failure, ok := errors.AsType[*daemon.StreamError](err)
	if !ok {
		return false
	}
	switch failure.Kind {
	case daemon.StreamProtocol:
		if *recovered {
			deliverStreamValue(ctx, ch, streamDelivery{Err: err})
			return true
		}
		*recovered = true
		if !deliverStreamValue(ctx, ch, streamDelivery{Err: err, Recovering: true}) {
			return true
		}
		client.ResetStream()
	case daemon.StreamTerminal:
		deliverStreamValue(ctx, ch, streamDelivery{Err: err})
		return true
	case daemon.StreamTransient:
	}
	return false
}

func waitStreamBackoff(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-timer.C:
		return true
	}
}

func (m *ChatModel) clearCopyStatusCmd() tea.Cmd {
	id, generation, revision := m.SessionID, m.Generation, m.copyStatusRevision
	return tea.Tick(3*time.Second, func(time.Time) tea.Msg {
		return ChatClearCopyStatusMsg{SessionID: id, Generation: generation, Revision: revision}
	})
}

// statusCmd reads nothing before any session is open: the app then holds a
// zero chat with no client.
func (m *ChatModel) statusCmd() tea.Cmd {
	if m.client == nil {
		return nil
	}
	client, ctx, id, generation, revision := m.client, m.streamCtx, m.SessionID, m.Generation, m.statusRevision
	return func() tea.Msg {
		status, glances, err := client.GetSessionStatus(ctx)
		return ChatStatusMsg{SessionID: id, Generation: generation, Revision: revision, Status: &status, Glances: glances, Err: err}
	}
}

// windowCmd reads the context window when usage names a model whose window
// has not been read yet. Only a usage event asks, so a failed read is tried
// again at the next one rather than on every event.
func (m *ChatModel) windowCmd() tea.Cmd {
	if m.Usage == nil || m.windowModel != nil && *m.windowModel == chrome.Text(m.Usage.Model) {
		return nil
	}
	client, ctx, id, generation, model := m.client, m.streamCtx, m.SessionID, m.Generation, chrome.Text(m.Usage.Model)
	return func() tea.Msg {
		tokens, err := client.ContextWindow(ctx)
		return ChatWindowMsg{SessionID: id, Generation: generation, Model: model, Tokens: tokens, Err: err}
	}
}

// cacheFadeCmd wakes the footer when the cached count reaches its next step.
func (m *ChatModel) cacheFadeCmd() tea.Cmd {
	if m.Usage == nil {
		return nil
	}
	now := time.Now()
	for _, step := range m.Usage.CacheFade {
		if at, err := time.Parse(time.RFC3339, step.At); err == nil && at.After(now) {
			id, generation, usage := m.SessionID, m.Generation, m.Usage
			return tea.Tick(at.Sub(now), func(time.Time) tea.Msg {
				return ChatCacheFadeMsg{SessionID: id, Generation: generation, Usage: usage}
			})
		}
	}
	return nil
}

// hostHomeCmd asks a remote workspace's host where its home is, once per
// workspace, after the kernel attached: the probe has answered by then.
func (m *ChatModel) hostHomeCmd() tea.Cmd {
	host, _ := daemon.SplitLocation(m.Workspace)
	if host == "" || m.hostAsked == m.Workspace || m.Status.KernelLink != "attached" {
		return nil
	}
	m.hostAsked = m.Workspace
	client, ctx, id, generation, workspace := m.client, m.streamCtx, m.SessionID, m.Generation, m.Workspace
	return func() tea.Msg {
		status, err := client.Host(ctx, host)
		return ChatHostMsg{SessionID: id, Generation: generation, Workspace: workspace, Status: status, Err: err}
	}
}

func (m *ChatModel) Init() tea.Cmd {
	commands := []tea.Cmd{m.startStreamSubscription(), m.statusCmd(), m.startedCmd(), m.modelNameCmd(), m.listQuestionsCmd(0, false)}
	for _, pending := range m.pendingUsers {
		if pending.Handle != nil && !pending.Expired {
			commands = append(commands, m.queryOperationCmd(pending.Handle))
		}
	}
	for _, pending := range m.pendingContinuations {
		if !pending.Expired {
			commands = append(commands, m.queryOperationCmd(pending.Handle))
		}
	}
	return tea.Batch(commands...)
}

func (m *ChatModel) modelNameCmd() tea.Cmd {
	client, ctx, id, generation, profile, model := m.client, m.streamCtx, m.SessionID, m.Generation, m.Provider, m.Model
	if model == "" || profile == "" {
		return nil
	}
	return func() tea.Msg {
		metadata, err := client.ModelMetadata(ctx, profile, model)
		return chatModelNameMsg{SessionID: id, Generation: generation, Profile: profile, Model: model, Label: metadata.Model.Label, DefaultEffort: metadata.Model.DefaultEffort, DefaultEffortSource: metadata.Model.DefaultEffortSource, ProfileEffort: metadata.ProfileEffort, Err: err}
	}
}

func (m *ChatModel) displayModelName() string {
	model := daemon.Model{ID: m.Model}
	if m.modelNameID == m.Model && m.modelNameProfile == m.Provider {
		model.Label = m.modelName
	}
	return currentModelNameStyle().ModelLabel(model)
}

// clearAction drops the live action row; the next action starts a new one.
func (m *ChatModel) clearAction() {
	m.settledToolLabel = ""
	m.progressByCallID = nil
	m.progressOrder = nil
	m.ThoughtProgressText = ""
}

func (m *ChatModel) latestProgress() *daemon.ToolProgress {
	if len(m.progressOrder) == 0 {
		return nil
	}
	return m.progressByCallID[m.progressOrder[len(m.progressOrder)-1]]
}

// Prose and thoughts occupy the action slot without discarding live calls.
func (m *ChatModel) toolLabel() string {
	if m.transcript.Streaming() || m.ThoughtProgressText != "" {
		return ""
	}
	if progress := m.latestProgress(); progress != nil {
		return m.liveActionLabel(progress)
	}
	return m.settledToolLabel
}

func (m *ChatModel) liveActionLabel(progress *daemon.ToolProgress) string {
	if progress.Name == "python" && progress.Phase == "running" {
		switch commands := m.runningJobCommands(); len(commands) {
		case 0:
		case 1:
			return "running " + commands[0]
		default:
			return fmt.Sprintf("running %d jobs: %s", len(commands), strings.Join(commands, ", "))
		}
	}
	return actionLabel(progress, nil)
}

// runningJobCommands is every live command job's command, oldest first. It
// names jobs inside their grace too, because the action row shows the work a
// running cell is doing, not background work.
func (m *ChatModel) runningJobCommands() []string {
	var commands []string
	for _, job := range startOrder(m.Status.RunningJobs) {
		if job.Kind == "cell" {
			continue
		}
		if command := transcript.OneLine(job.Command); command != "" {
			commands = append(commands, command)
		}
	}
	return commands
}

// agedJobCommands is the idle status line's list: the top-level jobs past
// their grace, oldest first, matching the count it sits beside.
func (m *ChatModel) agedJobCommands() []string {
	aged := m.agedJobs()
	var commands []string
	for _, job := range aged {
		if isTopLevelJob(job, aged) {
			if command := transcript.OneLine(job.Command); command != "" {
				commands = append(commands, command)
			}
		}
	}
	return commands
}

func (m *ChatModel) rememberProgress(progress *daemon.ToolProgress) {
	if m.progressByCallID == nil {
		m.progressByCallID = make(map[string]*daemon.ToolProgress)
	}
	if _, exists := m.progressByCallID[progress.CallID]; exists {
		m.progressOrder = slices.DeleteFunc(m.progressOrder, func(callID string) bool { return callID == progress.CallID })
	}
	m.progressByCallID[progress.CallID] = progress
	m.progressOrder = append(m.progressOrder, progress.CallID)
	m.settledToolLabel = ""
}

func (m *ChatModel) forgetProgress(callID string) *daemon.ToolProgress {
	progress := m.progressByCallID[callID]
	delete(m.progressByCallID, callID)
	m.progressOrder = slices.DeleteFunc(m.progressOrder, func(candidate string) bool { return candidate == callID })
	return progress
}

func (m *ChatModel) handleStreamEvent(evt daemon.StreamEvent) {
	defer m.reseedMood()
	if evt.Replayed && evt.Position > 0 {
		defer m.History.Stamp(evt.Position)
	}
	defer m.relayoutForSidebar()
	if m.updateExistingHistoryEntry(evt) {
		return
	}
	opensTurn := m.opensTurn(evt)
	m.observeActivity(evt)
	anchor, retired := m.retireLiveForEvent(evt)
	if evt.Type == daemon.EventShellCommand {
		if evt.ShellCommand != nil {
			m.upsertShellCommand(*evt.ShellCommand)
		}
		return
	}
	if evt.Type == daemon.EventSideQuestion {
		if evt.SideQuestion != nil {
			m.setSideQuestion(*evt.SideQuestion)
		}
		return
	}
	if evt.Replayed {
		// Replayed events do not describe current activity; preserve live status.
		defer m.liveStatus().restore(m)
	}
	watchedThought := m.transcript.TimingThought()
	entries := m.transcript.Apply(evt, m.AgentName)
	// The snapshot's usage summary follows its complete history. An idle
	// snapshot has no live completion event left to close its last reply.
	if evt.EndsIdleHistory {
		entries = append(entries, m.transcript.CloseTurn(false)...)
	}
	m.recordStreamEntries(entries, anchor, retired)
	m.notifyTurnEnd(evt, entries)
	m.applyStreamEventEffects(evt, entries, watchedThought, opensTurn)
}

func (m *ChatModel) updateExistingHistoryEntry(evt daemon.StreamEvent) bool {
	if evt.EntryID == "" {
		return false
	}
	index := m.History.Find(evt.EntryID)
	if index < 0 {
		return false
	}
	entry := m.History.Entries()[index]
	entry.ApplyCanonicalEvent(evt)
	m.appendSettledEntry(entry)
	return true
}

func (m *ChatModel) retireLiveForEvent(evt daemon.StreamEvent) (readingAnchor, bool) {
	retireAll := evt.Type == daemon.EventRetry || evt.Type == daemon.EventError || evt.Type == daemon.EventInterrupted || evt.Type == daemon.EventTurnCompleted && (evt.Outcome == daemon.OutcomeInterrupted || evt.Outcome == daemon.OutcomeFailed)
	if len(evt.ReplacesLiveIDs) == 0 && !retireAll && !evt.ReplacesAllLive {
		return readingAnchor{}, false
	}
	var anchor readingAnchor
	retired := false
	if firstRetired := m.History.FirstLiveIndex(evt.ReplacesLiveIDs, retireAll || evt.ReplacesAllLive); firstRetired >= 0 {
		anchor = m.anchorForRetire(firstRetired)
		retired = m.History.RetireLive(evt.ReplacesLiveIDs, retireAll || evt.ReplacesAllLive)
	}
	if retireAll {
		m.transcript.ResetStream()
	}
	return anchor, retired
}

func (m *ChatModel) recordStreamEntries(entries []transcript.Entry, anchor readingAnchor, retired bool) {
	if retired {
		m.replaceHistory(anchor, func() {
			for _, entry := range entries {
				entry = transcript.PrepareEntry(entry, m.Flags)
				if !m.History.Replace(entry) {
					m.History.Append(entry)
				}
			}
		})
		return
	}
	for _, entry := range entries {
		m.appendSettledEntry(entry)
	}
}

func (m *ChatModel) applyStreamEventEffects(evt daemon.StreamEvent, entries []transcript.Entry, watchedThought, opensTurn bool) {
	if m.applyStreamStateEffects(evt) {
		return
	}
	m.applyStreamTurnEffects(evt, entries, watchedThought, opensTurn)
}

func (m *ChatModel) applyStreamStateEffects(evt daemon.StreamEvent) bool {
	switch evt.Type {
	case daemon.EventReset:
		m.applyStreamReset(evt)
		return true
	case "status":
		m.applyStreamStatus(evt)
		return true
	case daemon.EventKernel:
		if evt.Kernel != nil {
			m.Status.ApplyKernel(*evt.Kernel)
		}
		return true
	case daemon.EventGlances:
		m.applyStreamGlances(evt.Glances)
		return true
	case "input", daemon.EventTurnMembership:
		if evt.Receipt != nil {
			m.applyInputReceipt(*evt.Receipt)
		}
		return true
	case daemon.EventCommitted:
		m.History.Stamp(evt.Seq)
		return true
	case daemon.EventRetry:
		m.clearAction()
		return true
	case daemon.EventUser, daemon.EventText, daemon.EventThinking, daemon.EventToolProgress,
		daemon.EventTool, daemon.EventMessage, daemon.EventTurnCompleted, daemon.EventError,
		daemon.EventUsage, daemon.EventInterrupted, daemon.EventNote, daemon.EventCompacted,
		daemon.EventInvalidate, daemon.EventShellCommand, daemon.EventSideQuestion:
		return false
	}
	return false
}

func (m *ChatModel) applyStreamTurnEffects(evt daemon.StreamEvent, entries []transcript.Entry, watchedThought, opensTurn bool) {
	switch evt.Type {
	case daemon.EventUser:
		m.applyStreamUser(evt, opensTurn)
	case daemon.EventText, daemon.EventThinking:
		m.applyStreamTextOrThinking(evt, entries)
	case daemon.EventToolProgress:
		m.applyStreamToolProgress(evt)
	case daemon.EventTool:
		m.applyStreamTool(evt, entries)
	case daemon.EventMessage, daemon.EventTurnCompleted:
		m.applyStreamCompletion(evt)
	case daemon.EventError:
		m.TurnFailed = true
		m.clearAction()
		m.Status.Running, m.Status.Idle, m.Status.Phase = false, true, &phaseResting
	case daemon.EventUsage:
		m.applyStreamUsage(evt, entries, watchedThought)
	case daemon.EventInterrupted:
		m.Stopping, m.Stopped, m.TurnFailed = false, true, false
		m.clearAction()
		m.Status.Running, m.Status.Idle, m.Status.Phase = false, true, &phaseResting
	case daemon.EventReset, daemon.EventKernel, daemon.EventGlances, daemon.EventTurnMembership,
		daemon.EventCommitted, daemon.EventRetry, daemon.EventNote, daemon.EventCompacted,
		daemon.EventInvalidate, daemon.EventShellCommand, daemon.EventSideQuestion:
	}
}

func (m *ChatModel) applyStreamReset(evt daemon.StreamEvent) {
	m.openingPreview = nil
	if evt.Snapshot != nil {
		m.Status = evt.Snapshot.Status
		m.applyStreamGlances(evt.Snapshot.Glances)
	}
	m.History.Clear()
	m.resetSideQuestion(evt.SideQuestion)
	for _, command := range evt.ShellCommands {
		m.History.Append(transcript.NewShellEntry(command))
	}
	m.burstEpoch++
	m.settledLines = nil
	m.settledSpans = nil
	m.settledLinesBytes, m.droppedSettledLines = 0, 0
	m.clearAction()
	m.Usage = nil
	// A first subscription has shown nothing the notices could be about,
	// so they report what happened here meanwhile: an editor that failed,
	// a paste, a session the app recovered.
	if evt.Reset != daemon.ResetInitial {
		m.ClearNotices()
	}
	m.TurnFailed, m.Stopping, m.Stopped = false, false, false
	m.Follow, m.scrollOffset = true, 0
	m.olderBefore, m.olderMore, m.loadingOlder = evt.Before, evt.More, false
}

func (m *ChatModel) applyStreamStatus(evt daemon.StreamEvent) {
	if evt.Status == nil {
		return
	}
	m.Status.Phase = evt.Status.Phase
	m.Status.Running = evt.Status.Running
	m.Status.Idle = evt.Status.Idle
	m.Status.RunID = evt.Status.RunID
	if m.Status.BlockingReason != evt.Status.BlockingReason {
		m.Status.BlockingReason = evt.Status.BlockingReason
		m.syncViewportHeight()
	}
	m.reconcileStopped()
}

func (m *ChatModel) applyStreamGlances(glances []PageGlance) {
	m.Glances = glances
	if m.sidebarWidth() != m.layoutSidebar {
		m.SetSize(m.Width, m.Height)
	} else {
		m.syncViewportHeight()
	}
}

func (m *ChatModel) applyStreamUser(evt daemon.StreamEvent, opensTurn bool) {
	if !evt.Replayed && opensTurn {
		m.Stopped, m.TurnFailed = false, false
		m.clearAction()
	}
	if !evt.Replayed {
		m.ClearNotices()
	}
	if evt.OperationID != "" {
		if i := slices.IndexFunc(m.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == evt.OperationID }); i >= 0 {
			m.pendingUsers = slices.Delete(m.pendingUsers, i, i+1)
		}
	}
}

func (m *ChatModel) applyStreamTextOrThinking(evt daemon.StreamEvent, entries []transcript.Entry) {
	if evt.Text == "" {
		return
	}
	m.settledToolLabel, m.ThoughtProgressText = "", ""
	m.Status.Running, m.Status.Idle, m.Status.Phase = true, false, &phaseReasoning
	// A thought flushed at the buffer cap keeps its last compact line
	// until the next delta, just like an explicitly settled thought.
	if evt.Type == daemon.EventThinking && !m.transcript.HasLiveText() && m.transcript.TimingThought() {
		for _, entry := range entries {
			if entry.Kind == transcript.EntryThinking {
				m.ThoughtProgressText = cmp.Or(transcript.ThinkingLine(entry.Text), "thinking")
			}
		}
	}
}

func (m *ChatModel) applyStreamToolProgress(evt daemon.StreamEvent) {
	if evt.Replayed {
		return // A progress snapshot is not an action happening now.
	}
	if evt.Progress == nil {
		m.clearAction()
		return
	}
	m.ThoughtProgressText = ""
	m.Status.Running, m.Status.Idle, m.Status.Phase = true, false, &phaseTool
	m.rememberProgress(evt.Progress)
}

func (m *ChatModel) applyStreamTool(evt daemon.StreamEvent, entries []transcript.Entry) {
	m.ThoughtProgressText = ""
	m.Status.Running, m.Status.Idle = true, false
	if evt.Replayed {
		return
	}
	progress := m.forgetProgress(evt.ProgressCallID)
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == transcript.EntryTool {
			m.settledToolLabel = actionLabel(progress, &entries[i])
			break
		}
	}
}

func (m *ChatModel) applyStreamCompletion(evt daemon.StreamEvent) {
	if !evt.Replayed {
		m.clearAction()
	}
	if evt.Type == daemon.EventTurnCompleted {
		m.Stopping = false
		if evt.Outcome == daemon.OutcomeInterrupted {
			m.Stopped = true
		}
		if evt.Outcome == daemon.OutcomeFailed {
			m.TurnFailed = true
		}
		m.unseen = false
		if evt.Outcome == daemon.OutcomeCompleted && !evt.Replayed {
			m.unseen = m.blurred
		}
	}
}

func (m *ChatModel) applyStreamUsage(evt daemon.StreamEvent, entries []transcript.Entry, watchedThought bool) {
	m.Usage = evt.Usage
	if watchedThought {
		for _, entry := range entries {
			if entry.Kind == transcript.EntryThinking {
				m.ThoughtProgressText = cmp.Or(transcript.ThinkingLine(entry.Text), "thinking")
			}
		}
	}
}

// stretch is one run of a phase: a thinking or replying spell, or one tool
// call, which keeps a single animation from start to end.
type stretch struct {
	mood transcript.Mood
	call string
}

// reseedMood draws a new animation when a new stretch starts, at random, so
// the same one may well come up twice.
func (m *ChatModel) reseedMood() {
	now := stretch{mood: m.phaseMood()}
	if progress := m.latestProgress(); progress != nil {
		now.call = progress.CallID
	}
	if now != m.stretch {
		var raw [8]byte
		_, _ = rand.Read(raw[:])
		m.stretch, m.moodSeed = now, int64(binary.LittleEndian.Uint64(raw[:])&0x7fffffffffffffff)
	}
}

func (m *ChatModel) syncViewportHeight() {
	if m == nil || m.History == nil || m.Height <= 0 {
		return
	}
	m.Viewport.SetHeight(m.chatLayout().transcriptHeight)
	m.refreshViewportContent()
}

// settledSpan is how many settled rows an entry contributed to the transcript,
// and where its own first row starts after any burst or separator before it.
type settledSpan struct {
	rows int
	head int
}

// readingAnchor records which transcript row sits at screenRow of the viewport
// before a rebuild, so rebuildSettledLines can place that same row back at
// screenRow after entries are prepended, replaced, retired, or re-wrapped.
type readingAnchor struct {
	row       string
	entry     int
	burst     int
	offset    int
	oldRows   int
	screenRow int
	hasRow    bool
	inHead    bool
	tail      bool
}

func (m *ChatModel) captureAnchor() readingAnchor {
	contentOffset := m.scrollOffset - m.settledOffset
	screenRow := 0
	if contentOffset < 0 {
		screenRow = -contentOffset
		contentOffset = 0
	}
	var row string
	var hasRow bool
	if at := m.scrollOffset + screenRow; at >= 0 && at < len(m.frameLines) {
		row, hasRow = m.frameLines[at], true
	} else if contentOffset < len(m.settledLines) {
		row, hasRow = m.settledLines[contentOffset], true
	}
	target := m.droppedSettledLines + contentOffset
	entries := m.History.Entries()
	pos := 0
	for i, span := range m.settledSpans {
		if target < pos+span.rows {
			inBlock := target - pos
			if inBlock < span.head {
				burst := i
				for burst > 0 && transcript.Compact(entries[burst-1], m.Flags) {
					burst--
				}
				return readingAnchor{
					row:       row,
					hasRow:    hasRow,
					entry:     i,
					burst:     burst,
					inHead:    true,
					offset:    inBlock,
					oldRows:   span.head,
					screenRow: screenRow,
				}
			}
			return readingAnchor{
				row:       row,
				hasRow:    hasRow,
				entry:     i,
				offset:    inBlock - span.head,
				oldRows:   span.rows - span.head,
				screenRow: screenRow,
			}
		}
		pos += span.rows
	}
	return readingAnchor{
		row:       row,
		hasRow:    hasRow,
		entry:     len(m.settledSpans),
		tail:      true,
		offset:    target - pos,
		screenRow: screenRow,
	}
}

func (m *ChatModel) anchorForRetire(firstRetired int) readingAnchor {
	anchor := m.captureAnchor()
	if anchor.entry < firstRetired {
		return anchor
	}
	var prefixRows int
	for _, span := range m.settledSpans[:min(firstRetired, len(m.settledSpans))] {
		prefixRows += span.rows
	}
	target := m.droppedSettledLines + max(0, m.scrollOffset-m.settledOffset)
	return readingAnchor{
		entry:     firstRetired,
		tail:      true,
		offset:    max(0, target-prefixRows),
		screenRow: anchor.screenRow,
	}
}

func (m *ChatModel) replaceHistory(anchor readingAnchor, mutate func()) {
	m.History.SetReading(!m.Follow)
	beforeEvicted := m.History.EvictedCount()
	mutate()
	if evicted := m.History.EvictedCount() - beforeEvicted; evicted > 0 {
		anchor.entry = max(0, anchor.entry-evicted)
		anchor.burst = max(0, anchor.burst-evicted)
	}
	m.burstEpoch++
	m.rebuildSettledLinesWith(anchor)
}

func (m *ChatModel) rebuildSettledLines() {
	m.rebuildSettledLinesWith(m.captureAnchor())
}

func (m *ChatModel) rebuildSettledLinesWith(anchor readingAnchor) {
	m.settledLines = nil
	m.settledLinesBytes = 0
	m.droppedSettledLines = 0
	m.settledSpans = nil
	m.userRows = nil
	m.rebuilding = true
	entries := m.History.Entries()
	// Only a reader scrolled up keeps the blocks: each older page rebuilds
	// everything retained, and reuses what the last rebuild rendered.
	var kept map[transcript.SettledKey]settledBlock
	if !m.Follow {
		kept = make(map[transcript.SettledKey]settledBlock, len(entries))
	}
	newTarget := -1
	for i := range entries {
		blockStart := len(m.settledLines)
		block := m.settleEntryBlock(entries[:i], entries[i], kept)
		m.appendRows(entries[i], block)
		if newTarget < 0 {
			if target, ok := anchorTargetForBlock(anchor, i, blockStart, block); ok {
				newTarget = target
			}
		}
	}
	if newTarget < 0 {
		newTarget = len(m.settledLines) + anchor.offset
	}
	m.settled = kept
	m.rebuilding = false
	m.redrawStartedRows() // kept blocks hold their sessions as they stood
	m.settledOffset = 0
	m.scrollOffset = max(0, newTarget)
	m.trimSettledLines()
	m.settledOffset = len(m.headerLines())
	if !m.Follow {
		m.scrollOffset = max(0, m.settledOffset+m.scrollOffset-anchor.screenRow)
	}
}

func (m *ChatModel) settleEntryBlock(before []transcript.Entry, entry transcript.Entry, kept map[transcript.SettledKey]settledBlock) settledBlock {
	key, named := m.Renderer.SettledKey(before, entry, m.Flags, m.burstEpoch)
	block, ok := m.settled[key]
	if !named || !ok {
		block.rows, block.head = m.settle(before, entry)
	}
	if named && kept != nil {
		kept[key] = block
	}
	return block
}

func anchorTargetForBlock(anchor readingAnchor, index, blockStart int, block settledBlock) (int, bool) {
	switch {
	case anchor.tail && index == anchor.entry:
		return blockStart + anchor.offset, true
	case anchor.inHead && index == anchor.entry && block.head > 0:
		if anchor.oldRows == 1 {
			return max(0, blockStart+block.head-1), true
		}
		return blockStart + transcript.PlaceWithin(block.rows[:block.head], anchor.offset, anchor.oldRows, anchor.row, anchor.hasRow), true
	case anchor.inHead && index >= anchor.burst && index <= anchor.entry && len(block.rows) > 0:
		return blockStart + block.head, true
	case !anchor.tail && !anchor.inHead && index == anchor.entry:
		if len(block.rows) > block.head {
			return blockStart + block.head + transcript.PlaceWithin(block.rows[block.head:], anchor.offset, anchor.oldRows, anchor.row, anchor.hasRow), true
		}
		return blockStart, true
	}
	return 0, false
}

// headerLines lead the transcript: where older history stands. Their count
// only changes with what is loaded, and refreshViewportContent keeps the
// reading position steady when it does.
func (m *ChatModel) headerLines() []string {
	var line string
	switch {
	case m.loadingOlder:
		line = chrome.DefaultStyles.Faint.Render("↑ loading earlier messages…")
	case m.hasOlder():
		line = chrome.DefaultStyles.Faint.Render("↑ earlier messages load as you scroll up")
	case m.History.TruncationNotice() != "":
		line = chrome.DefaultStyles.Warning.Render(m.History.TruncationNotice())
	default:
		return nil
	}
	return []string{transcript.MarkChrome + m.Renderer.Rail(transcript.LaneNone) + line, ""}
}

// hasOlder is whether scrolling past the top can show more: rows trimmed
// from the rendering, or transcript the daemon has not sent.
func (m *ChatModel) hasOlder() bool {
	_, more := m.olderCursor()
	return m.droppedSettledLines > 0 || more
}

// olderCursor is the row the next older page ends before. Evicted entries
// move it forward: everything up to the newest evicted row is re-read.
func (m *ChatModel) olderCursor() (int64, bool) {
	before, more := m.olderBefore, m.olderMore
	if through := m.History.EvictedThrough(); through > 0 && through >= before {
		before, more = through+1, true
	}
	return before, more && before > 0
}

// settledBlock is an entry's settled rows, head indexing its own first one.
type settledBlock struct {
	rows []string
	head int
}

// appendBlock settles entry after the entries before it.
func (m *ChatModel) appendBlock(before []transcript.Entry, entry transcript.Entry) {
	var block settledBlock
	block.rows, block.head = m.settle(before, entry)
	m.appendRows(entry, block)
}

func (m *ChatModel) appendRows(entry transcript.Entry, block settledBlock) {
	if entry.IsPersonMessage() {
		m.userRows = append(m.userRows, len(m.settledLines)+block.head)
	}
	m.settledSpans = append(m.settledSpans, settledSpan{rows: len(block.rows), head: block.head})
	for _, row := range block.rows {
		m.settledLines = append(m.settledLines, row)
		m.settledLinesBytes += int64(len(row))
	}
	m.trimSettledLines()
}

// trimSettledLines drops the oldest rows past the caps. While you are scrolled
// up the caps stretch by the reading slack factor and the row you are reading is never
// dropped, so output arriving meanwhile cannot push your place off the top;
// the normal caps apply again once the transcript follows its end.
func (m *ChatModel) trimSettledLines() {
	if m.rebuilding {
		return
	}
	maxLines, maxBytes := MaxSettledLines, int64(MaxSettledLinesBytes)
	if !m.Follow {
		maxLines, maxBytes = maxLines*transcript.ReadingSlack, maxBytes*transcript.ReadingSlack
	}
	dropped := 0
	for len(m.settledLines)-dropped > maxLines || m.settledLinesBytes > maxBytes {
		if dropped >= len(m.settledLines) || !m.Follow && dropped >= m.scrollOffset-m.settledOffset-MaxSettledLines {
			break
		}
		m.settledLinesBytes -= int64(len(m.settledLines[dropped]))
		dropped++
	}

	if dropped > 0 {
		m.droppedSettledLines += dropped
		m.dropLeadingSettled(dropped)
	}
}

func (m *ChatModel) dropLeadingSettled(dropped int) {
	if dropped <= 0 {
		return
	}
	dropped = min(dropped, len(m.settledLines))
	clear(m.settledLines[:dropped])
	m.settledLines = m.settledLines[dropped:]
	m.scrollOffset = max(0, m.scrollOffset-dropped)
	kept := m.userRows[:0]
	for _, row := range m.userRows {
		if row >= dropped {
			kept = append(kept, row-dropped)
		}
	}
	m.userRows = kept
	// Rendered rows own their text: body chunks are concatenated with a
	// nonempty rail; separators retain only small rail strings or empty text.
	fresh := make([]string, len(m.settledLines))
	copy(fresh, m.settledLines)
	clear(m.settledLines)
	m.settledLines = fresh
}

// syncHistoryEviction drops settled spans and rows for entries evicted from the
// front of m.History, keeping settledSpans and settledLines aligned with History.
func (m *ChatModel) syncHistoryEviction(beforeEvicted int) {
	evicted := m.History.EvictedCount() - beforeEvicted
	if evicted <= 0 {
		return
	}
	evicted = min(evicted, len(m.settledSpans))
	var rows int
	for _, span := range m.settledSpans[:evicted] {
		rows += span.rows
	}
	m.settledSpans = slices.Delete(m.settledSpans, 0, evicted)
	if rows <= m.droppedSettledLines {
		m.droppedSettledLines -= rows
		return
	}
	drop := min(len(m.settledLines), rows-m.droppedSettledLines)
	m.droppedSettledLines = 0
	m.settledLinesBytes -= rowBytes(m.settledLines[:drop])
	m.dropLeadingSettled(drop)
}

// replaceSettled swaps the n settled rows at from for rows, and returns how
// many rows the caps then dropped from the top.
func (m *ChatModel) replaceSettled(from, n int, rows []string) int {
	target := m.droppedSettledLines + from
	pos := 0
	for i, span := range m.settledSpans {
		if target >= pos && target < pos+span.rows {
			delta := len(rows) - n
			if target+n <= pos+span.head {
				m.settledSpans[i].head += delta
			}
			m.settledSpans[i].rows += delta
			break
		}
		pos += span.rows
	}
	m.settledLinesBytes += rowBytes(rows) - rowBytes(m.settledLines[from:from+n])
	m.settledLines = slices.Replace(m.settledLines, from, from+n, rows...)
	for i, at := range m.userRows {
		if at >= from+n {
			m.userRows[i] += len(rows) - n
		}
	}
	dropped := m.droppedSettledLines
	m.trimSettledLines()
	return m.droppedSettledLines - dropped
}

func rowBytes(rows []string) int64 {
	var n int64
	for _, row := range rows {
		n += int64(len(row))
	}
	return n
}

func (m *ChatModel) appendSettledEntry(entry transcript.Entry) {
	entry = transcript.PrepareEntry(entry, m.Flags)
	if m.History.Find(entry.ID) >= 0 {
		m.replaceHistory(m.captureAnchor(), func() { m.History.Replace(entry) })
		return
	}
	m.History.SetReading(!m.Follow)
	beforeEvicted := m.History.EvictedCount()
	m.appendBlock(m.History.Entries(), entry)
	m.History.Append(entry)
	m.syncHistoryEviction(beforeEvicted)
}

// settleActiveStream appends assembled text and retains a live thought's last
// line as the compact action until the next action replaces it.
func (m *ChatModel) settleActiveStream() {
	watched := m.transcript.TimingThought()
	for _, entry := range m.transcript.Settle(m.AgentName) {
		if watched && entry.Kind == transcript.EntryThinking {
			m.ThoughtProgressText = cmp.Or(transcript.ThinkingLine(entry.Text), "thinking")
		}
		m.appendSettledEntry(entry)
	}
}

func (m *ChatModel) refreshViewportContent() int {
	if m.Viewport.Height() != m.chatLayout().transcriptHeight {
		m.SetSize(m.Width, m.Height)
		return m.scrollLimit
	}
	m.syncFollowRetention()
	allLines := m.headerLines()
	if !m.Follow {
		// a header growing or shrinking above must not move what you read
		m.scrollOffset = max(0, m.scrollOffset+len(allLines)-m.settledOffset)
	}
	m.settledOffset = len(allLines)
	allLines = append(allLines, m.settledLines...)
	allLines = m.appendLiveTranscriptRows(allLines)
	allLines = append(allLines, m.pendingRows()...)
	m.frameLines = allLines
	return m.sliceViewportRows(allLines)
}

func (m *ChatModel) syncFollowRetention() {
	if !m.Follow {
		m.History.SetReading(true)
		return
	}
	// Reading older history stretched both caps; at the end they return.
	beforeEvicted := m.History.EvictedCount()
	m.History.Trim()
	m.syncHistoryEviction(beforeEvicted)
	m.trimSettledLines()
	m.settled = nil
}

func (m *ChatModel) appendLiveTranscriptRows(allLines []string) []string {
	last, stacks := transcript.LaneNone, false
	if entries := m.History.Entries(); len(entries) > 0 {
		last = transcript.LaneOf(entries[len(entries)-1])
		stacks = transcript.Compact(entries[len(entries)-1], m.Flags)
		if burst := transcript.TrailingBurst(entries, m.Flags); len(burst) > 0 {
			if key := m.rowsKey(); key != m.burstRowsKey {
				m.burstRows = m.Renderer.BurstBlock(entries[:len(entries)-len(burst)], burst, m.Flags)
				m.burstRowsKey = key
			}
			allLines = append(allLines, m.burstRows...)
		}
	}
	before, startedRows := m.Renderer.TrailingStarted(m.History.Entries(), m.missesOlder(), m.Flags)
	if len(startedRows) > 0 {
		allLines = append(allLines, startedRows...)
		last, stacks = transcript.LaneOf(before[len(before)-1]), false
	}
	if activeEntry, ok := m.transcript.ActiveEntry(m.AgentName); ok &&
		(activeEntry.Kind != transcript.EntryThinking || m.Flags.Thinking) {
		allLines = append(allLines, m.liveBlock(before, activeEntry)...)
		last, stacks = transcript.LaneOf(activeEntry), false
	}
	if action := m.liveTailAction(); action != "" {
		if len(allLines) > 0 && !stacks {
			allLines = append(allLines, strings.TrimRight(m.Renderer.Rail(transcript.Joint(last, transcript.LaneBusy)), " "))
		}
		allLines = append(allLines, m.Renderer.Rail(transcript.LaneBusy)+action)
	}
	return allLines
}

// liveTailAction returns the single live-tail slot occupied by the last action
// until another begins.
func (m *ChatModel) liveTailAction() string {
	switch {
	case m.transcript.HiddenThought(m.Flags):
		return m.renderThought()
	case m.toolLabel() != "" && (m.latestProgress() != nil || !m.Flags.Tools):
		return m.renderProgress()
	case m.ThoughtProgressText != "" && !m.Flags.Thinking:
		width := m.Renderer.TextWidth()
		return transcript.MarkChrome + chrome.DefaultStyles.Faint.Render(ansi.Truncate(m.ThoughtProgressText, width, "…"))
	}
	return ""
}

func (m *ChatModel) sliceViewportRows(allLines []string) int {
	totalLines := len(allLines)
	vpHeight := max(1, m.Viewport.Height())
	maxScroll := max(0, totalLines-vpHeight)
	m.scrollLimit = maxScroll

	var visibleSlice []string
	if m.Follow {
		m.scrollOffset = maxScroll
		visibleSlice = allLines[maxScroll:totalLines]
	} else {
		m.scrollOffset = max(0, min(m.scrollOffset, maxScroll))
		end := min(totalLines, m.scrollOffset+vpHeight)
		if m.scrollOffset < end {
			visibleSlice = allLines[m.scrollOffset:end]
		}
	}
	m.Viewport.rows = visibleSlice
	return maxScroll
}

// rowsKey names what rows drawn after the settled transcript depend on.
func (m *ChatModel) rowsKey() burstRowsKey {
	return burstRowsKey{entries: m.History.Len(), evicted: m.History.EvictedCount(), epoch: m.burstEpoch, geometry: m.Renderer.Geometry(), flags: m.Flags}
}

// liveBlock is the reply streaming in as rows. The blocks of it that are
// finished are framed and wrapped once, so a draw renders only the block still
// growing: the cost of the live reply follows what arrived, not its length.
func (m *ChatModel) liveBlock(before []transcript.Entry, entry transcript.Entry) []string {
	key := m.rowsKey()
	drawn, start := m.liveTime(), time.Now()
	var rows []string
	m.Renderer, rows = m.Renderer.RenderLive(before, entry, m.Flags, m.liveRowsContext == key)

	m.liveRowsContext, m.liveDrawn = key, drawn
	m.liveInterval = max(liveFrame, 4*time.Since(start))
	m.liveRows = rows
	return m.liveRows
}

func (m *ChatModel) pendingRows() []string {
	if len(m.pendingUsers) == 0 && len(m.pendingContinuations) == 0 {
		return nil
	}
	before := m.pendingContextEntries()
	var rows []string
	for _, turn := range m.pendingUsers {
		entry := m.pendingUserEntry(turn)
		block, _ := m.Renderer.Block(before, entry, m.Flags)
		rows = append(rows, block...)
		before = append(before, entry)
	}
	for _, id := range slices.Sorted(maps.Keys(m.pendingContinuations)) {
		if m.pendingContinuations[id].Expired {
			entry := transcript.Entry{Kind: transcript.EntryError, Text: "Continue operation " + id + " expired; its outcome is unresolved."}
			block, _ := m.Renderer.Block(before, entry, m.Flags)
			rows = append(rows, block...)
		}
	}
	return rows
}

func (m *ChatModel) pendingContextEntries() []transcript.Entry {
	before := slices.Clone(transcript.Recent(m.History.Entries()))
	if entry, ok := m.transcript.ActiveEntry(m.AgentName); ok {
		before = append(before, transcript.Entry{Kind: entry.Kind, Speaker: entry.Speaker})
	}
	if m.toolLabel() != "" && (m.latestProgress() != nil || !m.Flags.Tools) {
		before = append(before, transcript.Entry{Kind: transcript.EntryTool, Speaker: m.AgentName})
	} else if m.ThoughtProgressText != "" && !m.Flags.Thinking {
		before = append(before, transcript.Entry{Kind: transcript.EntryThinking, Speaker: m.AgentName})
	}
	return before
}

func (m *ChatModel) pendingUserEntry(turn PendingUserTurn) transcript.Entry {
	state := transcript.Sending
	if turn.Queued {
		state = transcript.Queued
	}
	text := turn.Text
	if m.editing != nil && m.editing.id == turn.OperationID {
		state = transcript.Editing
		text += "\nediting in the composer"
	}
	if turn.Expired {
		state = transcript.Unresolved
		text += "\nOperation " + turn.OperationID + " expired; its outcome is unknown."
	}
	if turn.BlockingReason != "" && !turn.Expired {
		text += "\nWaiting: " + turn.BlockingReason
	}
	return transcript.Entry{Kind: transcript.EntryUser, Speaker: "You", Text: text, Timestamp: turn.At, Pending: state}
}

// jumpToYou scrolls to the start of your previous or next message. Past
// your newest message it follows the live transcript again.
func (m *ChatModel) jumpToYou(back bool) {
	at := m.scrollOffset
	if m.Follow {
		at = m.scrollLimit
	}
	target := m.findUserRowTarget(at, back)
	if back && target < 0 && m.droppedSettledLines > 0 {
		target = m.findEarlierUserRowTarget()
	}
	switch {
	case target >= 0 && target < m.scrollLimit:
		m.Follow = false
		m.scrollOffset = target
	case !back || target >= 0:
		m.Follow = true
	}
	m.refreshViewportContent()
}

func (m *ChatModel) findUserRowTarget(at int, back bool) int {
	target := -1
	for _, row := range m.userRows {
		row += m.settledOffset
		if back && row < at {
			target = row
		}
		if !back && row > at {
			return row
		}
	}
	return target
}

func (m *ChatModel) findEarlierUserRowTarget() int {
	wasFollow := m.Follow
	if wasFollow {
		m.scrollOffset = m.scrollLimit
	}
	m.Follow = false
	m.rebuildSettledLines()
	target := m.findUserRowTarget(m.scrollOffset, true)
	if target < 0 {
		m.Follow = wasFollow
	}
	return target
}

// scrollBy moves through the complete rendered transcript, including live output.
func (m *ChatModel) scrollBy(rows int) {
	if rows < 0 {
		m.Follow = false
		if m.droppedSettledLines > 0 && m.scrollOffset+rows <= m.settledOffset {
			m.rebuildSettledLines()
		}
	} else if m.Follow {
		return
	}
	m.scrollOffset = max(0, m.scrollOffset+rows)
	maxScroll := m.refreshViewportContent()
	if rows > 0 && m.scrollOffset >= maxScroll {
		m.Follow = true
		m.refreshViewportContent()
	}
}

// loadOlder runs when you are scrolled to the top of the transcript: rows
// trimmed from the rendering come back from retained history first, then a
// page is asked of the daemon.
func (m *ChatModel) loadOlder() tea.Cmd {
	if m.Follow || m.scrollOffset > 0 || m.loadingOlder {
		return nil
	}
	if m.droppedSettledLines > 0 {
		m.rebuildSettledLines()
		m.refreshViewportContent()
		return nil
	}
	before, more := m.olderCursor()
	if !more {
		return nil
	}
	m.loadingOlder = true
	m.refreshViewportContent()
	client, id, generation := m.client, m.SessionID, m.Generation
	return func() tea.Msg {
		page, err := client.History(context.Background(), before, olderPageRows)
		return ChatOlderLoadedMsg{SessionID: id, Generation: generation, Page: page, Err: err}
	}
}

// showOlder puts a fetched page above what is shown without moving it.
func (m *ChatModel) showOlder(msg ChatOlderLoadedMsg) ChatModel {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation || !m.loadingOlder {
		return *m
	}
	m.loadingOlder = false
	if msg.Err != nil {
		m.AddError(fmt.Sprintf("Could not load earlier messages: %v", msg.Err))
		return *m
	}
	events := make([]daemon.StreamEvent, 0, len(msg.Page.Events))
	for _, event := range msg.Page.Events {
		if event.EntryID == "" || m.History.Find(event.EntryID) < 0 {
			events = append(events, event)
		}
	}
	older, tail := transcript.ReplayTranscript(events, m.AgentName)
	for i := range older {
		older[i] = transcript.PrepareEntry(older[i], m.Flags)
	}
	anchor := m.captureAnchor()
	if tail != nil {
		if inserted := m.transcript.JoinOlderTurn(m.History, tail, m.Status.Idle); inserted >= 0 {
			if anchor.entry >= inserted {
				anchor.entry++
			}
			if anchor.burst >= inserted {
				anchor.burst++
			}
		}
	}
	beforeLen := m.History.Len()
	m.History.Prepend(older)
	prepended := m.History.Len() - beforeLen
	anchor.entry += prepended
	anchor.burst += prepended
	m.olderBefore, m.olderMore = msg.Page.Before, msg.Page.More && msg.Page.Before > 0
	m.rebuildSettledLinesWith(anchor)
	m.refreshViewportContent()
	return *m
}

// Moved takes the session's new folder, then sends again the turn a
// missing folder refused.
func (m *ChatModel) Moved(moved daemon.Session, retry *folder.Retry) tea.Cmd {
	workspace, from := moved.Workspace, m.Workspace
	m.dropSignIn() // the offer was for the old folder's host
	// a hint from an earlier move names a folder this one did not leave
	m.Notices = slices.DeleteFunc(m.Notices, func(n Notice) bool { return n.Kind == WorkspaceLinkNotice })
	m.Notices.add(Notice{Kind: WorkspaceLinkNotice, Message: linkHint(from, workspace, retry)})
	m.Workspace, m.Host, m.hostHome = workspace, folder.SessionHost(moved), ""
	probe := m.localPrompt.Moved(m.promptContext())
	m.syncViewportHeight()
	m.Renderer = m.Renderer.Relocate(workspace)
	m.rebuildSettledLines() // settled rows name paths from the old workspace
	m.refreshViewportContent()
	return tea.Batch(m.resend(retry), probe)
}

const linkHintText = "to share memory and work with the folder you left: /link add "

// linkHint offers linking the folder a session just left with the one it
// moved to, as a command to paste. The folder is named as stored, so the
// link lands on the key the left folder's memory and work items use. A
// session that moved because its folder went missing has nothing to link.
func linkHint(from, to string, retry *folder.Retry) string {
	if from == "" || from == to || retry != nil {
		return ""
	}
	return linkHintText + from
}

// resend sends again a turn the daemon refused, once what refused it is fixed.
func (m *ChatModel) resend(retry *folder.Retry) tea.Cmd {
	if retry == nil {
		return nil
	}
	m.Images.restore(unseen(retry.Images))
	m.Pastes.restore(retry.Pastes)
	m.TextArea.Reset()
	m.syncLayout()
	var cmds []tea.Cmd
	prompt := retry.Prompt
	if retry.Continue {
		prompt = "."
	}
	m.submitInput(prompt, &cmds)
	return tea.Batch(cmds...)
}

func (m *ChatModel) queryOperationCmd(handle *daemon.OperationHandle) tea.Cmd {
	client, id, gen, ctx := m.client, m.SessionID, m.Generation, m.streamCtx
	return func() tea.Msg {
		receipt, err := client.ResolveOperation(ctx, handle)
		return ChatOperationResolvedMsg{SessionID: id, Generation: gen, Handle: handle, Receipt: receipt, Err: err}
	}
}

func (m *ChatModel) resolveOperationCmd(handle *daemon.OperationHandle) tea.Cmd {
	id, gen := m.SessionID, m.Generation
	return tea.Tick(15*time.Second, func(time.Time) tea.Msg { return ChatOperationPollMsg{SessionID: id, Generation: gen, Handle: handle} })
}

func (m *ChatModel) sendCmd(handle *daemon.OperationHandle, prompt string, images []daemon.ImageAttachment, pastes []string, isCont bool) tea.Cmd {
	client, id, gen := m.client, m.SessionID, m.Generation
	return func() tea.Msg {
		msg := ChatTurnSentMsg{SessionID: id, Generation: gen, Prompt: prompt, Images: images, Pastes: pastes, Continue: isCont, Handle: handle, OperationID: handle.ID()}
		result, err := client.SubmitOperation(context.Background(), handle)
		msg.Err = err
		if err == nil {
			msg.OK, msg.Queued, msg.AcceptanceOrder = result.OK, result.Queued, result.AcceptanceOrder
		}
		return msg
	}
}

func (m *ChatModel) interruptCmd() tea.Cmd {
	if m.interruptPending {
		return nil
	}
	m.interruptPending = true
	client, id, gen := m.client, m.SessionID, m.Generation
	status := m.Status
	pending := slices.Clone(m.pendingUsers)
	return func() tea.Msg {
		ok, cancelledIDs, err := client.InterruptObserved(context.Background(), status)
		var cancelled []PendingUserTurn
		if err == nil {
			for _, turn := range pending {
				if slices.Contains(cancelledIDs, turn.OperationID) {
					cancelled = append(cancelled, turn)
				}
			}
		}
		return ChatInterruptMsg{SessionID: id, Generation: gen, Interrupted: ok, Err: err, Cancelled: cancelled}
	}
}

func (m *ChatModel) pendingSendCount() int {
	count := 0
	for _, pending := range m.pendingUsers {
		if !pending.Expired {
			count++
		}
	}
	return count
}

func (m *ChatModel) operationRecoverable(id string) bool {
	for _, pending := range m.pendingUsers {
		if pending.OperationID == id {
			return !pending.Expired
		}
	}
	pending, exists := m.pendingContinuations[id]
	return exists && !pending.Expired
}

func (m *ChatModel) reconcileStopped() {
	if m.Stopping && !m.isSending && !m.interruptDeferred && m.pendingSendCount() == 0 && (!m.Status.Running || m.Status.Idle) {
		m.Stopping = false
		m.Stopped = true
		m.clearAction()
	}
}

func (m *ChatModel) applyInputReceipt(receipt daemon.InputReceipt) {
	m.Status.InputOrder = max(m.Status.InputOrder, receipt.InputOrder())
	for i := range m.pendingUsers {
		if m.pendingUsers[i].OperationID == receipt.ID {
			m.pendingUsers[i].Queued = receipt.Pending()
			if receipt.Settled() {
				m.pendingUsers = slices.Delete(m.pendingUsers, i, i+1)
			}
			m.reconcileStopped()
			return
		}
	}
	if receipt.Settled() {
		delete(m.pendingContinuations, receipt.ID)
	}
	m.reconcileStopped()
}

func (m *ChatModel) handleOperationResults(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOperationPollMsg:
		if msg.SessionID != m.SessionID || msg.Generation != m.Generation || !m.operationRecoverable(msg.Handle.ID()) {
			return nil, true
		}
		return m.queryOperationCmd(msg.Handle), true
	case ChatOperationResolvedMsg:
		return m.handleOperationResolvedMsg(msg), true
	case ChatTurnSentMsg:
		return m.handleTurnSentMsg(msg), true
	case ChatInterruptMsg:
		m.handleInterruptMsg(msg)
		return nil, true
	}
	return nil, false
}

func (m *ChatModel) handleOperationResolvedMsg(msg ChatOperationResolvedMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
		return nil
	}
	index := slices.IndexFunc(m.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == msg.Handle.ID() })
	if !m.operationRecoverable(msg.Handle.ID()) {
		return nil
	}
	if daemon.IsOperationExpired(msg.Err) {
		if index >= 0 {
			m.pendingUsers[index].Expired = true
		} else {
			pending := m.pendingContinuations[msg.Handle.ID()]
			pending.Expired = true
			m.pendingContinuations[msg.Handle.ID()] = pending
		}
		m.refreshViewportContent()
		return nil
	}
	if msg.Err == nil && (msg.Receipt.Admission == "rejected" || msg.Receipt.Settled()) {
		delete(m.pendingContinuations, msg.Handle.ID())
		m.dropSignIn()
		if rejection := msg.Receipt.Rejection(); rejection != nil {
			m.ClearNotices()
			m.AddError(rejection.Error())
		}
		if index >= 0 {
			m.pendingUsers = slices.Delete(m.pendingUsers, index, index+1)
		}
		m.refreshViewportContent()
		m.reconcileStopped()
		return nil
	}
	if msg.Err == nil {
		m.Status.InputOrder = max(m.Status.InputOrder, msg.Receipt.InputOrder())
	}
	if index >= 0 && msg.Err == nil {
		m.pendingUsers[index].Queued = true
		m.pendingUsers[index].BlockingReason = msg.Receipt.BlockingDetail()
		m.refreshViewportContent()
	}
	return tea.Batch(m.resolveOperationCmd(msg.Handle), m.hostAuthCmd(msg.Receipt.BlockingDetail()))
}

func (m *ChatModel) handleTurnSentMsg(msg ChatTurnSentMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
		return nil
	}
	m.isSending = false
	if msg.Err != nil {
		return m.handleTurnSentError(msg)
	}
	m.Status.InputOrder = max(m.Status.InputOrder, msg.AcceptanceOrder)
	var cmds []tea.Cmd
	if msg.Queued {
		if i := slices.IndexFunc(m.pendingUsers, func(p PendingUserTurn) bool {
			return p.OperationID == msg.OperationID && !p.Queued
		}); i >= 0 {
			m.pendingUsers[i].Queued = true
		}
	}
	if msg.Handle != nil && (msg.Continue || slices.ContainsFunc(m.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == msg.OperationID })) {
		cmds = append(cmds, m.resolveOperationCmd(msg.Handle))
	}

	// If user pressed Esc while this send was in flight, dispatch interrupt now that send is accepted
	if m.interruptDeferred {
		m.interruptDeferred = false
		m.Stopping = true
		cmds = append(cmds, m.interruptCmd())
	} else {
		m.reconcileStopped()
	}
	return tea.Batch(cmds...)
}

func (m *ChatModel) handleTurnSentError(msg ChatTurnSentMsg) tea.Cmd {
	m.interruptDeferred = false
	if _, uncertain := errors.AsType[*daemon.UncertainOutcomeError](msg.Err); uncertain {
		return m.handleUncertainTurnError(msg)
	}
	delete(m.pendingContinuations, msg.OperationID)
	m.restoreFailedTurnDraft(msg)
	var cmds []tea.Cmd
	if apiErr, ok := errors.AsType[*daemon.APIError](msg.Err); ok && (apiErr.Code == "workspace_invalid" || apiErr.Code == "workspace_unavailable") && m.Workspace != "" {
		m.Status.Running, m.Status.Idle = false, true
		retry := &folder.Retry{Missing: m.Workspace, Prompt: msg.Prompt, Continue: msg.Continue, Images: msg.Images, Pastes: msg.Pastes}
		cmds = append(cmds, func() tea.Msg { return ChatOpenFolderPickerMsg{Retry: retry} })
	} else {
		m.AddError(fmt.Sprintf("Could not send the message: %v", msg.Err))
		errText := msg.Err.Error()
		if msg.Queued {
			errText = "Message was not queued: " + errText
		}
		m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryError, Text: errText})
	}
	m.refreshViewportContent()
	return tea.Batch(cmds...)
}

func (m *ChatModel) handleUncertainTurnError(msg ChatTurnSentMsg) tea.Cmd {
	if msg.Handle != nil && m.operationRecoverable(msg.Handle.ID()) && daemon.IsOperationExpired(msg.Err) {
		updated, cmd := m.Update(ChatOperationResolvedMsg{SessionID: m.SessionID, Generation: m.Generation, Handle: msg.Handle, Err: msg.Err})
		*m = updated
		return cmd
	}
	message := "Not sure whether that message was accepted. Checking…"
	if msg.Continue {
		message = "Not sure whether the continuation was accepted. Checking…"
	}
	m.AddError(message)
	m.refreshViewportContent()
	if msg.Handle != nil && m.operationRecoverable(msg.Handle.ID()) {
		return m.resolveOperationCmd(msg.Handle)
	}
	return nil
}

func (m *ChatModel) restoreFailedTurnDraft(msg ChatTurnSentMsg) {
	if msg.Continue {
		return
	}
	if i := slices.IndexFunc(m.pendingUsers, func(turn PendingUserTurn) bool { return turn.OperationID == msg.OperationID }); i >= 0 {
		m.pendingUsers = slices.Delete(m.pendingUsers, i, i+1)
	}
	if m.TextArea.Value() == "" {
		m.TextArea.SetValue(msg.Prompt)
		m.Images.restore(unseen(msg.Images))
		m.Pastes.restore(msg.Pastes)
	}
}

func (m *ChatModel) handleInterruptMsg(msg ChatInterruptMsg) {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
		return
	}
	if !m.interruptPending {
		return
	}
	m.interruptPending = false
	if msg.Err == nil {
		m.restoreCancelledInputs(msg.Cancelled)
	}
	if msg.Err != nil || !msg.Interrupted {
		m.Stopping = false
		if msg.Err != nil {
			m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryError, Text: "Could not stop the current reply: " + msg.Err.Error()})
		}
	}
	m.reconcileStopped()
}

// The sessions this one started are read again closely while one works or this
// session has a turn in hand, which is when an agent starts them, and rarely
// at rest. The web client keeps the same pace (web/src/lib/transcript/agentTree.ts).
const (
	startedWorkingPoll = 2 * time.Second
	startedTurnPoll    = 3 * time.Second
	startedIdlePoll    = 6 * time.Second
	startedNonePoll    = 30 * time.Second
)

// ChatStartedMsg carries the sessions a session started, as last read.
type ChatStartedMsg struct {
	Err        error
	SessionID  string
	Sessions   []daemon.StartedSession
	Generation int64
	Poll       uint64
}

type ChatStartedPollMsg struct {
	SessionID  string
	Generation int64
	Poll       uint64
}

// ChatStartedTickMsg moves the rows of working sessions on by one frame.
type ChatStartedTickMsg struct {
	SessionID  string
	Generation int64
}

// ChatOpenStartedMsg asks the workspace to open a session this chat started.
type ChatOpenStartedMsg struct{ Session daemon.Session }

func (m *ChatModel) handleStartedMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatStartedMsg:
		return m.handleStartedMsg(msg), true
	case ChatStartedPollMsg:
		if !m.isCurrentSession(msg.SessionID, msg.Generation) || msg.Poll != m.startedPoll {
			return nil, true
		}
		return m.startedCmd(), true
	case ChatStartedTickMsg:
		return m.handleStartedTickMsg(msg), true
	}
	return nil, false
}

// startedCmd reads the sessions this one started. Only the newest read counts,
// so one asked for early never adds a second polling loop.
func (m *ChatModel) startedCmd() tea.Cmd {
	if m.artifactConn == nil {
		return nil
	}
	m.startedPoll++
	conn, ctx, id, generation, poll := m.artifactConn, m.streamCtx, m.SessionID, m.Generation, m.startedPoll
	return func() tea.Msg {
		sessions, err := daemon.ListStartedSessions(ctx, conn, id)
		return ChatStartedMsg{Err: err, SessionID: id, Sessions: sessions, Generation: generation, Poll: poll}
	}
}

// handleStartedMsg shows what was read, and keeps the last rows after a failed read.
func (m *ChatModel) handleStartedMsg(msg ChatStartedMsg) tea.Cmd {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) || msg.Poll != m.startedPoll {
		return nil
	}
	if msg.Err == nil {
		m.showStarted(msg.Sessions)
	}
	id, generation, poll := m.SessionID, m.Generation, m.startedPoll
	wait := tea.Tick(m.startedDelay(), func(time.Time) tea.Msg {
		return ChatStartedPollMsg{SessionID: id, Generation: generation, Poll: poll}
	})
	return tea.Batch(wait, m.animateStarted())
}

func (m *ChatModel) startedDelay() time.Duration {
	switch {
	case m.Renderer.Started().Working():
		return startedWorkingPoll
	case m.Status.Running:
		return startedTurnPoll
	case !m.Renderer.Started().Empty():
		return startedIdlePoll
	}
	return startedNonePoll
}

// showStarted draws sessions among the messages. The transcript is laid out
// again only when a row comes, goes or moves.
func (m *ChatModel) showStarted(sessions []daemon.StartedSession) {
	var moved bool
	m.Renderer, moved = m.Renderer.ShowStarted(sessions)
	if moved {
		m.burstEpoch++
		m.rebuildSettledLines()
		m.refreshViewportContent()
	} else if len(sessions) > 0 {
		m.redrawStarted()
	}
}

// redrawStarted draws the rows again where they stand.
func (m *ChatModel) redrawStarted() {
	m.redrawStartedRows()
	m.refreshViewportContent()
}

func (m *ChatModel) redrawStartedRows() {
	if m.Renderer.Started().Empty() {
		return
	}
	for i, row := range m.settledLines {
		if fresh, ok := m.Renderer.RedrawStarted(row); ok {
			m.settledLinesBytes += int64(len(fresh) - len(row))
			m.settledLines[i] = fresh
		}
	}
}

// missesOlder is whether entries from before the first one held exist.
func (m *ChatModel) missesOlder() bool {
	_, more := m.olderCursor()
	return more
}

// settle is the rows entry settles after before, with the sessions started
// between them.
func (m *ChatModel) settle(before []transcript.Entry, entry transcript.Entry) ([]string, int) {
	return m.Renderer.Settle(before, m.missesOlder(), entry, m.Flags)
}

// animateStarted keeps the rows of working sessions moving while someone can see them.
func (m *ChatModel) animateStarted() tea.Cmd {
	if m.startedAnimating || m.blurred || !m.Renderer.Started().Working() {
		return nil
	}
	m.startedAnimating = true
	id, generation := m.SessionID, m.Generation
	return tea.Tick(chrome.FaceInterval, func(time.Time) tea.Msg {
		return ChatStartedTickMsg{SessionID: id, Generation: generation}
	})
}

func (m *ChatModel) handleStartedTickMsg(msg ChatStartedTickMsg) tea.Cmd {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) {
		return nil
	}
	m.startedAnimating = false
	next := m.animateStarted()
	if next != nil {
		m.Renderer = m.Renderer.TickStarted()
		m.redrawStarted()
	}
	return next
}

func (m *ChatModel) openStarted(id string) tea.Cmd {
	session, ok := m.Renderer.Started().Find(id)
	if !ok {
		return nil
	}
	return func() tea.Msg { return ChatOpenStartedMsg{Session: session.Session} }
}

// handleStartedKey moves through the started sessions' rows with alt+up and
// alt+down and opens the selected one with enter. Any other key goes back to
// the composer.
func (m *ChatModel) handleStartedKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	selected := m.Renderer.Started().Selected()
	switch key := msg.String(); {
	case m.Renderer.Started().Empty():
		return nil, false
	case key == "alt+up" || key == "alt+down":
		m.selectStarted(key == "alt+up")
		return nil, true
	case selected == "":
		return nil, false
	case key == "enter":
		return m.openStarted(selected), true
	default:
		m.Renderer = m.Renderer.SelectStarted("")
		m.redrawStarted()
		return nil, key == "esc"
	}
}

// selectStarted moves to the next row up or down and scrolls it into view. The
// first press lands on the newest.
func (m *ChatModel) selectStarted(up bool) {
	// Rows the transcript trimmed or has not loaded cannot be shown.
	var shown []string
	var rows []int
	for i, row := range m.frameLines {
		if act, ok := transcript.ActionOf(row); ok && act.Verb == transcript.VerbSession {
			shown, rows = append(shown, act.Key), append(rows, i)
		}
	}
	if len(shown) == 0 {
		return
	}
	at := slices.Index(shown, m.Renderer.Started().Selected())
	switch {
	case at < 0:
		at = len(shown) - 1
	case up:
		at = max(0, at-1)
	default:
		at = min(len(shown)-1, at+1)
	}
	m.Renderer = m.Renderer.SelectStarted(shown[at])
	if row, height := rows[at], m.Viewport.Height(); row < m.scrollOffset || row >= m.scrollOffset+height {
		m.Follow = false
		m.scrollOffset = max(0, row-height/2)
	}
	m.redrawStarted()
}
