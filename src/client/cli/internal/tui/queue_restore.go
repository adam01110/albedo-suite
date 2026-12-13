package tui

import (
	"slices"
	"strings"
)

// restoreCancelledInputs restores the cancelled turns captured when the
// interrupt was sent, so a stream receipt that retired them first loses
// nothing, through upstream's attachment renumbering. The restore is one
// undoable edit and leaves the composer in INSERT.
func (m *ChatModel) restoreCancelledInputs(cancelled []PendingUserTurn) {
	if len(cancelled) == 0 {
		return
	}
	edited := m.trackComposerEdit()
	defer edited()
	text := strings.TrimRight(m.TextArea.Value(), " \t\n")
	if strings.TrimSpace(text) == "" {
		text = ""
	}
	for _, turn := range cancelled {
		recovered := m.Pastes.adopt(m.Images.adopt(turn.Text, unseen(turn.Images)), turn.Pastes)
		if text != "" {
			text += "\n\n"
		}
		text += recovered
		m.pendingUsers = slices.DeleteFunc(m.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == turn.OperationID })
	}
	m.TextArea.SetValue(text)
	m.TextArea.CursorEnd()
	m.vimBeginInsert(m.vimSnapshot())
	m.syncLayout()
	m.refreshViewportContent()
}

// restoreCancelled is upstream's ID-based entry point, which the suite's
// interrupt no longer calls. Upstream's chat_restore_test.go and
// shot_transcript_test.go still do, so they exercise the suite's restore.
func (m *ChatModel) restoreCancelled(ids []string) {
	var cancelled []PendingUserTurn
	for _, turn := range m.pendingUsers {
		if slices.Contains(ids, turn.OperationID) {
			cancelled = append(cancelled, turn)
		}
	}
	m.restoreCancelledInputs(cancelled)
}
