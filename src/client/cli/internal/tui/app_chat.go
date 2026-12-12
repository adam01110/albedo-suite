package tui

import (
	"albedo/cli/internal/daemon"
	"albedo/cli/internal/tui/localprompt"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

func (m *Workspace) handleChatLifecycle(msg tea.Msg) (tea.Cmd, bool) {
	// First: forward chat lifecycle messages even while a modal is open.
	sid, forward := m.chatLifecycleSessionID(msg)
	if !forward {
		return nil, false
	}

	m.prepareChatLifecycleUpdate(msg, sid)

	var cmd tea.Cmd
	if m.ActiveSession != nil && sid == m.ActiveSession.ID {
		m.Chat, cmd = m.Chat.Update(msg)
	}
	if event, ok := msg.(ChatStreamEventMsg); ok {
		cmd = tea.Batch(cmd, m.afterChatStreamEvent(event))
	}
	return cmd, true
}

func (m *Workspace) chatLifecycleSessionID(msg tea.Msg) (string, bool) {
	if sid, ok := chatUIEventSessionID(msg); ok {
		return sid, true
	}
	if sid, ok := chatStreamAndOpSessionID(msg); ok {
		return sid, true
	}
	switch sm := msg.(type) {
	case tea.ModeReportMsg:
		return m.Chat.SessionID, sm.Mode == kittyClipboardMode
	case uv.UnknownOscEvent:
		return m.Chat.SessionID, true
	}
	return "", false
}

func chatUIEventSessionID(msg tea.Msg) (string, bool) {
	switch sm := msg.(type) {
	case ChatOlderLoadedMsg:
		return sm.SessionID, true
	case ChatWindowMsg:
		return sm.SessionID, true
	case chatModelNameMsg:
		return sm.SessionID, true
	case ChatEditorFinishedMsg:
		return sm.SessionID, true
	case FileOpenResultMsg:
		return sm.SessionID, true
	case ChatClearCopyStatusMsg:
		return sm.SessionID, true
	case ChatStatusPollMsg:
		return sm.SessionID, true
	case ChatCacheFadeMsg:
		return sm.SessionID, true
	case ChatProgressTickMsg:
		// a tick dropped under a modal would leave the face frozen for good
		return sm.SessionID, true
	case ChatLiveDrawMsg:
		return sm.SessionID, true
	case ChatStatusMsg:
		return sm.SessionID, true
	case ClipboardImagePastedMsg:
		return sm.SessionID, true
	case terminalClipboardTimeoutMsg:
		return sm.SessionID, true
	case terminalClipboardProbeTimeoutMsg:
		return sm.SessionID, true
	}
	return "", false
}

func chatStreamAndOpSessionID(msg tea.Msg) (string, bool) {
	switch sm := msg.(type) {
	case ChatStreamResultMsg:
		return sm.SessionID, true
	case ChatStreamClosedMsg:
		return sm.SessionID, true
	case ChatInterruptMsg:
		return sm.SessionID, true
	case ChatStreamEventMsg:
		return sm.SessionID, true
	case toolImageLoadedMsg:
		return sm.SessionID, true
	case ChatOperationPollMsg:
		return sm.SessionID, true
	case ChatSideQuestionAskedMsg:
		return sm.SessionID, true
	case ChatSideQuestionCancelMsg:
		return sm.SessionID, true
	case ChatSideQuestionContinuedMsg:
		return sm.SessionID, true
	case ChatOperationResolvedMsg:
		return sm.SessionID, true
	case localprompt.Result:
		return sm.Context.SessionID, true
	case ChatTurnSentMsg:
		return sm.SessionID, true
	}
	return "", false
}

func (m *Workspace) prepareChatLifecycleUpdate(msg tea.Msg, sid string) {
	if m.ActiveSession == nil || sid != m.ActiveSession.ID {
		return
	}
	switch sm := msg.(type) {
	case ChatStreamEventMsg:
		if sm.Generation != m.Chat.Generation {
			return
		}
		if sm.Event.Snapshot != nil {
			captured := *sm.Event.Snapshot
			m.updateSession(captured)
		}
		if sm.Event.Type == daemon.EventUser && !sm.Event.Replayed {
			m.ClearNotices()
		}
	case ChatTurnSentMsg:
		if sm.Err == nil {
			m.ClearNotices()
		}
	}
}

func (m *Workspace) afterChatStreamEvent(event ChatStreamEventMsg) tea.Cmd {
	if event.SessionID != m.Chat.SessionID || event.Generation != m.Chat.Generation {
		return nil
	}
	var cmd tea.Cmd
	if event.Event.Type == daemon.EventReset {
		cmd = tea.Batch(cmd, m.refreshSettingsCmd())
		if m.afterReset != "" {
			m.Chat.AddNotice(m.afterReset)
			m.afterReset = ""
		}
	}
	if !event.Event.Replayed && event.Event.Invalidation != nil {
		if event.Event.Invalidation.Catalog {
			m.CatalogGen++
			cmd = tea.Batch(cmd, m.loadCommandCatalogCmd(m.CatalogGen))
		}
		if event.Event.Invalidation.Settings {
			cmd = tea.Batch(cmd, m.refreshSettingsCmd())
		}
		// The configuration resource is what a change is conditional on.
		if event.Event.Invalidation.Settings || event.Event.Invalidation.Session {
			cmd = tea.Batch(cmd, m.refreshSessionFactsCmd())
		}
	}
	return cmd
}
