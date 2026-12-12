package tui

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"albedo/cli/internal/daemon"
)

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
	if m.transcript.activeKind != StreamKindNone || m.ThoughtProgressText != "" {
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
		if command := oneLine(job.Command); command != "" {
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
			if command := oneLine(job.Command); command != "" {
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
	defer func() {
		if m.sidebarWidth() != m.layoutSidebar {
			m.SetSize(m.Width, m.Height)
		}
	}()
	if m.updateExistingHistoryEntry(evt) {
		return
	}
	opensTurn := evt.Type == daemon.EventUser && (m.transcript.turn == nil || evt.Source == "" || evt.Source == "chat")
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
		defer func(live daemon.AgentStatus, stopped, stopping, failed bool, progress map[string]*daemon.ToolProgress, order []string, label, thought string) {
			m.Status = live
			m.Stopped, m.Stopping, m.TurnFailed = stopped, stopping, failed
			m.progressByCallID, m.progressOrder = progress, order
			m.settledToolLabel, m.ThoughtProgressText = label, thought
		}(m.Status, m.Stopped, m.Stopping, m.TurnFailed, m.progressByCallID, m.progressOrder, m.settledToolLabel, m.ThoughtProgressText)
	}
	watchedThought := !m.transcript.thinkingSince.IsZero()
	entries := m.transcript.apply(evt, m.AgentName)
	// The snapshot's usage summary follows its complete history. An idle
	// snapshot has no live completion event left to close its last reply.
	if evt.EndsIdleHistory {
		entries = append(entries, m.transcript.closeTurn(false)...)
	}
	m.recordStreamEntries(entries, anchor, retired)
	// Only a live ending notifies; a user message closing a stale turn does not.
	if !evt.Replayed && (evt.Type == daemon.EventTurnCompleted || evt.Type == daemon.EventError || evt.Type == daemon.EventInterrupted) {
		m.queueTurnNotification(entries)
	}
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
	switch evt.Type {
	case daemon.EventUser:
		entry.Speaker, entry.Source = inputSpeaker(evt), evt.Source
		entry.MailKind, entry.SenderSessionID = evt.MailKind, evt.SenderSessionID
		entry.Images = evt.Images
		entry.Text = evt.Text
	case daemon.EventMessage, daemon.EventThinking:
		entry.Text = evt.Text
		if evt.Type == daemon.EventMessage && evt.Speaker != "" {
			entry.Speaker = evt.Speaker
		}
		entry.ElapsedMs = evt.ElapsedMs
	case daemon.EventNote:
		entry.Text, entry.NoteOrigin = evt.Text, evt.Origin
	case daemon.EventTool:
		entry.ToolArgs, entry.ToolResult, entry.ToolTrace, entry.ToolStatus = evt.ToolArgs, evt.ToolResult, evt.ToolTrace, evt.ToolStatus
		entry.Images = evt.Images
	case daemon.EventCompacted:
		entry.Text = evt.Summary
	case daemon.EventReset, daemon.EventRetry, daemon.EventText, daemon.EventError,
		daemon.EventInterrupted, daemon.EventTurnMembership, daemon.EventTurnCompleted,
		daemon.EventToolProgress, daemon.EventUsage, daemon.EventKernel, daemon.EventGlances,
		daemon.EventInvalidate, daemon.EventCommitted, daemon.EventShellCommand, daemon.EventSideQuestion:
	}
	if evt.Timestamp != nil {
		entry.Timestamp = *evt.Timestamp
	}
	entry.Seq = evt.Position
	entry.facts = nil
	entry.activity = nil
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
	if firstRetired := m.History.firstLiveIndex(evt.ReplacesLiveIDs, retireAll || evt.ReplacesAllLive); firstRetired >= 0 {
		anchor = m.anchorForRetire(firstRetired)
		retired = m.History.retireLive(evt.ReplacesLiveIDs, retireAll || evt.ReplacesAllLive)
	}
	if retireAll {
		m.transcript.resetStream()
	}
	return anchor, retired
}

func (m *ChatModel) recordStreamEntries(entries []HistoryEntry, anchor readingAnchor, retired bool) {
	if retired {
		m.replaceHistory(anchor, func() {
			for _, entry := range entries {
				if Compact(entry, m.Flags) {
					facts := factsOf(entry)
					entry.facts = &facts
				}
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

func (m *ChatModel) applyStreamEventEffects(evt daemon.StreamEvent, entries []HistoryEntry, watchedThought, opensTurn bool) {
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

func (m *ChatModel) applyStreamTurnEffects(evt daemon.StreamEvent, entries []HistoryEntry, watchedThought, opensTurn bool) {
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
		m.History.Append(shellEntry(command))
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

func (m *ChatModel) applyStreamTextOrThinking(evt daemon.StreamEvent, entries []HistoryEntry) {
	if evt.Text == "" {
		return
	}
	m.settledToolLabel, m.ThoughtProgressText = "", ""
	m.Status.Running, m.Status.Idle, m.Status.Phase = true, false, &phaseReasoning
	// A thought flushed at the buffer cap keeps its last compact line
	// until the next delta, just like an explicitly settled thought.
	if evt.Type == daemon.EventThinking && m.transcript.activeText == "" && !m.transcript.thinkingSince.IsZero() {
		for _, entry := range entries {
			if entry.Kind == EntryThinking {
				m.ThoughtProgressText = cmp.Or(thinkingLine(entry.Text), "thinking")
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

func (m *ChatModel) applyStreamTool(evt daemon.StreamEvent, entries []HistoryEntry) {
	m.ThoughtProgressText = ""
	m.Status.Running, m.Status.Idle = true, false
	if evt.Replayed {
		return
	}
	progress := m.forgetProgress(evt.ProgressCallID)
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == EntryTool {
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
	}
}

func (m *ChatModel) applyStreamUsage(evt daemon.StreamEvent, entries []HistoryEntry, watchedThought bool) {
	m.Usage = evt.Usage
	if watchedThought {
		for _, entry := range entries {
			if entry.Kind == EntryThinking {
				m.ThoughtProgressText = cmp.Or(thinkingLine(entry.Text), "thinking")
			}
		}
	}
}

// stretch is one run of a phase: a thinking or replying spell, or one tool
// call, which keeps a single animation from start to end.
type stretch struct {
	mood mood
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
		//nolint:gosec // G404: non-cryptographic seed for picking status animation frame
		m.stretch, m.moodSeed = now, rand.Int64()
	}
}
