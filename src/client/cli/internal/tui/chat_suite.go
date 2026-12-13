package tui

import tea "charm.land/bubbletea/v2"

// chatSuite is the suite's state on a chat (albedo-suite), embedded in
// ChatModel so its fields stay out of upstream's struct.
type chatSuite struct {
	activityEnded     bool
	activityRemainder PageRow
	// activityTools counts tool calls in loaded history and live work.
	activityTools int
	// sessionTools is the daemon's whole-session tool count, which history
	// outside the loaded pages cannot change; nil falls back to activityTools.
	sessionTools       *int
	toolImageSelection *toolImageSelection
	vim                vimState
	// notifyMode, notifyTitle and notifyPending drive turn notifications; see
	// chat_notify.go. notifyTitle names the session when one is sent.
	notifyMode    notifyMode
	notifyTitle   func() string
	notifyPending string
	// interruptPending is set while an interrupt is in flight, so a second
	// one is not sent and a stale reply restores nothing.
	interruptPending bool
}

// composerStartsNormal opens the composer in vim's NORMAL mode. Tests of
// upstream behaviour clear it, so they type as upstream's composer does.
var composerStartsNormal = true

func newChatSuite() chatSuite {
	return chatSuite{notifyMode: turnNotifyMode(), vim: vimState{normal: composerStartsNormal}}
}

// idleMotion reports pointer motion outside a drag, which moves nothing, so
// handleMouseMsg skips measuring the composer, which walks every row of a
// long draft.
func (m *ChatModel) idleMotion(msg tea.MouseMsg) bool {
	_, motion := msg.(tea.MouseMotionMsg)
	return motion && !m.composerDragging && m.dragAnchor == nil
}
