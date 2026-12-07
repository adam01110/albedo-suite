package tui

import (
	"albedo/cli/internal/daemon"
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
)

// clearAction drops the live action row; the next action starts a new one.
func (m *ChatModel) clearAction() {
	m.settledToolLabel = ""
	m.progressByCallID = nil
	m.progressOrder = nil
	m.ThoughtProgressText = ""
}

func (m ChatModel) latestProgress() *daemon.ToolProgress {
	if len(m.progressOrder) == 0 {
		return nil
	}
	return m.progressByCallID[m.progressOrder[len(m.progressOrder)-1]]
}

// Prose and thoughts occupy the action slot without discarding live calls.
func (m ChatModel) toolLabel() string {
	if m.transcript.activeKind != StreamKindNone || m.ThoughtProgressText != "" {
		return ""
	}
	if progress := m.latestProgress(); progress != nil {
		return m.liveActionLabel(progress)
	}
	return m.settledToolLabel
}

func (m ChatModel) liveActionLabel(progress *daemon.ToolProgress) string {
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
func (m ChatModel) runningJobCommands() []string {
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
func (m ChatModel) agedJobCommands() []string {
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
	if evt.EntryID != "" {
		if index := m.History.Find(evt.EntryID); index >= 0 {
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
			}
			if evt.Timestamp != nil {
				entry.Timestamp = *evt.Timestamp
			}
			entry.Seq = evt.Position
			entry.facts = nil
			entry.activity = nil
			m.appendSettledEntry(entry)
			return
		}
	}
	opensTurn := evt.Type == daemon.EventUser && (m.transcript.turn == nil || evt.Source == "" || evt.Source == "chat")
	m.observeActivity(evt)
	retireAll := evt.Type == daemon.EventRetry || evt.Type == daemon.EventError || evt.Type == daemon.EventInterrupted || evt.Type == daemon.EventTurnCompleted && (evt.Outcome == daemon.OutcomeInterrupted || evt.Outcome == daemon.OutcomeFailed)
	var anchor readingAnchor
	retired := false
	if len(evt.ReplacesLiveIDs) > 0 || retireAll || evt.ReplacesAllLive {
		if firstRetired := m.History.firstLiveIndex(evt.ReplacesLiveIDs, retireAll || evt.ReplacesAllLive); firstRetired >= 0 {
			anchor = m.anchorForRetire(firstRetired)
			retired = m.History.retireLive(evt.ReplacesLiveIDs, retireAll || evt.ReplacesAllLive)
		}
		if retireAll {
			m.transcript.resetStream()
		}
	}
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
	} else {
		for _, entry := range entries {
			m.appendSettledEntry(entry)
		}
	}
	// Only a live ending notifies; a user message closing a stale turn does not.
	switch evt.Type {
	case daemon.EventTurnCompleted, daemon.EventError, daemon.EventInterrupted:
		if !evt.Replayed {
			m.queueTurnNotification(entries)
		}
	}

	switch evt.Type {
	case daemon.EventReset:
		m.openingPreview = nil
		if evt.Snapshot != nil {
			m.Status = evt.Snapshot.Status
			m.Glances = evt.Snapshot.Glances
			if m.sidebarWidth() != m.layoutSidebar {
				m.SetSize(m.Width, m.Height)
			} else {
				m.syncViewportHeight()
			}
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
	case "status":
		if evt.Status != nil {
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
	case daemon.EventKernel:
		if evt.Kernel != nil {
			m.Status.ApplyKernel(*evt.Kernel)
		}
	case daemon.EventGlances:
		m.Glances = evt.Glances
		if m.sidebarWidth() != m.layoutSidebar {
			m.SetSize(m.Width, m.Height)
		} else {
			m.syncViewportHeight()
		}
	case "input", daemon.EventTurnMembership:
		if evt.Receipt != nil {
			m.applyInputReceipt(*evt.Receipt)
		}
	case daemon.EventCommitted:
		m.History.Stamp(evt.Seq)
	case daemon.EventRetry:
		m.clearAction()
	case daemon.EventUser:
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
	case daemon.EventText, daemon.EventThinking:
		if evt.Text != "" {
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
	case daemon.EventToolProgress:
		if evt.Replayed {
			break // A progress snapshot is not an action happening now.
		}
		if evt.Progress == nil {
			m.clearAction()
			break
		}
		m.ThoughtProgressText = ""
		m.Status.Running, m.Status.Idle, m.Status.Phase = true, false, &phaseTool
		m.rememberProgress(evt.Progress)
	case daemon.EventTool:
		m.ThoughtProgressText = ""
		m.Status.Running, m.Status.Idle = true, false
		if !evt.Replayed {
			progress := m.forgetProgress(evt.ProgressCallID)
			for i := len(entries) - 1; i >= 0; i-- {
				if entries[i].Kind == EntryTool {
					m.settledToolLabel = actionLabel(progress, &entries[i])
					break
				}
			}
		}
	case daemon.EventMessage, daemon.EventTurnCompleted:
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
	case daemon.EventError:
		m.TurnFailed = true
		m.clearAction()
		m.Status.Running, m.Status.Idle, m.Status.Phase = false, true, &phaseResting
	case daemon.EventUsage:
		m.Usage = evt.Usage
		if watchedThought {
			for _, entry := range entries {
				if entry.Kind == EntryThinking {
					m.ThoughtProgressText = cmp.Or(thinkingLine(entry.Text), "thinking")
				}
			}
		}
	case daemon.EventInterrupted:
		m.Stopping, m.Stopped, m.TurnFailed = false, true, false
		m.clearAction()
		m.Status.Running, m.Status.Idle, m.Status.Phase = false, true, &phaseResting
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
		m.stretch, m.moodSeed = now, rand.Int64()
	}
}
