package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/cursor"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/tui/chat/questions"
	"albedo/cli/internal/tui/chat/transcript"
	"albedo/cli/internal/tui/screens/export"
	modelpicker "albedo/cli/internal/tui/screens/pickers/model"
	"albedo/cli/internal/tui/screens/settings"
	"albedo/cli/internal/tui/screens/settings/extensions"
	"albedo/cli/internal/tui/screens/settings/fields"
	"albedo/cli/internal/tui/screens/settings/integrations/discord"
	"albedo/cli/internal/tui/screens/settings/integrations/webhooks"
	termswarning "albedo/cli/internal/tui/screens/terms"
)

func (m *ChatModel) composerCursor() int {
	if m.TextArea.HasSelection() {
		return -1
	}
	lines := strings.Split(m.TextArea.Value(), "\n")
	cursor := m.TextArea.Column()
	for _, line := range lines[:min(m.TextArea.Line(), len(lines))] {
		cursor += len([]rune(line)) + 1
	}
	return cursor
}

func (m *ChatModel) replaceComposer(text string, cursor int) {
	m.TextArea.SetValue(text)
	runes := []rune(text)
	prefix := runes[:max(0, min(cursor, len(runes)))]
	row, column := 0, 0
	for _, r := range prefix {
		if r == '\n' {
			row++
			column = 0
		} else {
			column++
		}
	}
	m.TextArea.MoveToBegin()
	for m.TextArea.Line() < row {
		m.TextArea.CursorDown()
	}
	m.TextArea.SetCursorColumn(column)
}

func (m *ChatModel) handleInput(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, handled := m.handleTerminalClipboard(msg); handled {
		return cmd, true
	}
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		return m.handleKeyPress(msg), true
	case dragScrollMsg:
		return m.dragScrolled(msg), true
	case tea.MouseMsg:
		return m.handleMouseMsg(msg), true
	case tea.PasteMsg:
		return m.handlePasteMsg(msg)
	case ClipboardImagePastedMsg:
		return m.handleClipboardImagePastedMsg(msg), true
	case ChatEditorFinishedMsg:
		if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
			return nil, true
		}
		if msg.Edited {
			edited := m.trackComposerEdit()
			defer edited()
			m.TextArea.SetValue(strings.TrimRight(msg.Text, "\r\n"))
			m.syncLayout()
		}
		if msg.Err != nil {
			m.AddError("Could not finish editing the prompt: " + msg.Err.Error())
		}
		return nil, true
	default:
		return nil, false
	}
}

func (m *ChatModel) handleKeyPress(msg tea.KeyPressMsg) tea.Cmd {
	if cmd, handled := m.handleOverlayKey(msg); handled {
		return cmd
	}
	if cmd, handled := m.handleStartedKey(msg); handled {
		return cmd
	}
	if cmd, handled := m.handleGlobalKey(msg); handled {
		return cmd
	}
	if cmd, handled := m.handleVim(msg); handled {
		return cmd
	}
	var cmds []tea.Cmd
	inputVal := m.TextArea.Value()
	consumed := m.CommandMenu.OnKey(
		msg,
		inputVal,
		m.composerCursor(),
		func(replacement string, cursor int) {
			defer m.trackComposerEdit()()
			m.replaceComposer(replacement, cursor)
		},
		func(commandName string) {
			m.handleSubmittedCommand(commandName, &cmds)
		},
	)
	if consumed {
		m.syncLayout()
		return tea.Batch(cmds...)
	}

	step := deleteChar
	if msg.String() == "backspace" {
		step = m.backspace.press(time.Now())
	} else {
		m.backspace = heldBackspace{}
	}
	if cmd, handled := m.handleChatShortcutKey(msg, step); handled {
		return cmd
	}
	if cmd, handled := m.handleNavAndSubmitKey(msg); handled {
		return cmd
	}
	return m.updateComposer(msg, cmds)
}

func (m *ChatModel) handleOverlayKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if m.terms != nil {
		return m.termsKey(msg), true
	}
	// The side question panel owns keys while open, before the turn
	// interrupt or composer input.
	if m.btw.open {
		return m.btwKey(msg), true
	}
	// The selector owns keys while open, before chat navigation or composer input.
	if len(m.effortOptions) > 0 {
		return m.handleEffortKey(msg), true
	}
	if len(m.tierOptions) > 0 {
		return m.handleTierKey(msg), true
	}
	// The question dock owns keys while open, except the ones that scroll
	// the transcript it asks about.
	if key := msg.String(); m.questions.Focused() && key != "pgup" && key != "pgdown" {
		return m.handleQuestionsKey(msg), true
	}
	return m.handleBannerKey(msg)
}

func (m *ChatModel) handleBannerKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	emptyComposer := m.TextArea.Value() == ""
	if msg.String() == "tab" && emptyComposer && m.questions.ShowStowed() {
		m.syncLayout()
		return nil, true
	}
	if msg.String() == "tab" && emptyComposer && m.offersRecentWork() {
		var cmds []tea.Cmd
		m.handleSubmittedCommand(recentWorkCommand, &cmds)
		return tea.Batch(cmds...), true
	}
	if m.moved != nil {
		if cmd, handled := m.answerMoved(msg); handled {
			return cmd, true
		}
	} else if m.movePending != nil && msg.String() == "enter" && emptyComposer {
		id := m.SessionID
		return func() tea.Msg { return ChatChecklistMsg{SessionID: id} }, true
	}
	if m.localPrompt.Pending() && emptyComposer {
		cmd, handled := m.localPrompt.Answer(msg)
		if !m.localPrompt.Pending() {
			m.syncLayout()
		}
		return cmd, handled
	}
	return nil, false
}

func (m *ChatModel) handleEffortKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "left", "up":
		m.effortSelected = max(0, m.effortSelected-1)
	case "right", "down":
		m.effortSelected = min(len(m.effortOptions)-1, m.effortSelected+1)
	case "ctrl+t":
		if modelpicker.ProfileEffort(m.effortProfile) {
			if m.effortDefaultChoice == "default" {
				m.effortDefaultChoice = "inherit"
			} else {
				m.effortDefaultChoice = "default"
			}
			m.rebuildEffortOptions("")
			m.syncLayout()
		}
	case "ctrl+x":
		m.effortDefaultChoice = "inherit"
		m.rebuildEffortOptions("")
		m.syncLayout()
	case "enter", "esc":
		level := m.selectedEffort()
		m.effortOptions = nil
		m.syncLayout()
		if msg.String() == "enter" {
			return func() tea.Msg { return ChatExecuteCommandMsg{Name: "/effort", Args: level} }
		}
	case "ctrl+c":
		m.Close()
		return func() tea.Msg { return ChatQuitMsg{} }
	}
	return nil
}

func (m *ChatModel) handleTierKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "left", "up":
		m.tierSelected = max(0, m.tierSelected-1)
	case "right", "down":
		m.tierSelected = min(len(m.tierOptions)-1, m.tierSelected+1)
	case "enter", "esc":
		choice := m.tierOptions[m.tierSelected].Value
		m.tierOptions = nil
		m.syncLayout()
		if msg.String() == "enter" {
			return func() tea.Msg { return ChatExecuteCommandMsg{Name: "/tier", Args: choice} }
		}
	case "ctrl+c":
		m.Close()
		return func() tea.Msg { return ChatQuitMsg{} }
	}
	return nil
}

func (m *ChatModel) handleQuestionsKey(msg tea.KeyPressMsg) tea.Cmd {
	action := m.questions.HandleKey(msg)
	m.syncLayout()
	switch action {
	case questions.Submit:
		return m.settleQuestionsCmd(false)
	case questions.Dismiss:
		return m.settleQuestionsCmd(true)
	case questions.Start, questions.Decline, questions.SendNote:
		return m.decideSuggestionCmd(action)
	case questions.Compose:
		return m.handleKeyPress(msg)
	case questions.Quit:
		m.Close()
		return func() tea.Msg { return ChatQuitMsg{} }
	case questions.None:
	}
	return nil
}

func (m *ChatModel) handleGlobalKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	key := msg.String()
	if key == "left" && m.TextArea.Value() == "" {
		return func() tea.Msg { return ChatBackToSessionsMsg{} }, true
	}
	// ctrl+c clears a draft first, so quitting takes a second press.
	if key == "ctrl+c" && m.editing == nil && m.TextArea.Value() != "" {
		m.TextArea.Reset()
		m.Images.restore(nil)
		m.Pastes.restore(nil)
		m.syncLayout()
		return nil, true
	}
	if key == "ctrl+c" || (key == "ctrl+d" && m.TextArea.Focused() && m.TextArea.Value() == "") {
		m.Close()
		return func() tea.Msg { return ChatQuitMsg{} }, true
	}
	if key == "ctrl+s" {
		return func() tea.Msg { return ChatBackToSessionsMsg{} }, true
	}
	if key == "ctrl+n" {
		return func() tea.Msg { return ChatNewSessionMsg{} }, true
	}
	if key == "ctrl+o" {
		return func() tea.Msg { return ChatOpenAgentsMsg{} }, true
	}
	if key == "esc" && m.dragAnchor != nil {
		m.dragAnchor, m.dragDir = nil, 0
		return nil, true
	}
	return nil, false
}

func (m *ChatModel) handleChatShortcutKey(msg tea.KeyPressMsg, step backspaceStep) (tea.Cmd, bool) {
	switch msg.String() {
	case "ctrl+shift+o":
		return m.toggleLatestShell(), true
	case "ctrl+shift+x":
		return m.cancelLatestRunningShell(), true
	case "esc":
		return m.handleEscKey()
	case "ctrl+v":
		return m.pasteImage(), true
	case "backspace", "ctrl+h", "ctrl+w", "alt+backspace", "ctrl+backspace":
		return m.handleBackspaceShortcut(step)
	case "delete":
		if m.deleteMarker(false) {
			return nil, true
		}
	case "ctrl+g":
		return m.openEditorCmd(), true
	case "ctrl+l":
		if m.hostAuth != nil && m.hostAuth.here {
			return m.signInCmd(), true
		}
	}
	return nil, false
}

func (m *ChatModel) cancelLatestRunningShell() tea.Cmd {
	for _, entry := range slices.Backward(m.History.Entries()) {
		if entry.Kind == transcript.EntryShell && entry.ShellCommand != nil && entry.ShellCommand.Status == "running" {
			return m.cancelShellCommand(entry.ShellCommand.ID)
		}
	}
	return nil
}

func (m *ChatModel) handleBackspaceShortcut(step backspaceStep) (tea.Cmd, bool) {
	if step == deleteNothing || m.deleteMarker(true) {
		return nil, true
	}
	if step == deleteWord {
		return m.updateComposer(tea.KeyPressMsg{Code: tea.KeyBackspace, Mod: tea.ModAlt}, nil), true
	}
	return nil, false
}

func (m *ChatModel) handleEscKey() (tea.Cmd, bool) {
	if m.editing != nil {
		if m.editing.saving {
			return nil, true
		}
		return m.cancelEdit(), true
	}
	if m.isSending {
		m.interruptDeferred = true
		m.Stopping = true
		return m.startAnimation(), true
	}
	if m.Status.Running || len(m.pendingUsers) > 0 {
		m.Stopping = true
		return tea.Batch(m.interruptCmd(), m.startAnimation()), true
	}
	return nil, false
}

func (m *ChatModel) handleNavAndSubmitKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	switch key := msg.String(); key {
	case "pgup", "pgdown":
		delta := m.Viewport.Height()
		if key == "pgup" {
			delta = -delta
		}
		m.scrollBy(delta)
		return nil, true
	case "up":
		return m.handleUpKey()
	case "down":
		if m.TextArea.Line() >= m.TextArea.LineCount()-1 && m.TextArea.LineInfo().RowOffset >= m.TextArea.LineInfo().Height-1 {
			m.scrollBy(1)
			return nil, true
		}
	case "shift+up", "shift+down":
		m.jumpToYou(key == "shift+up")
		return nil, true
	case "ctrl+home", "ctrl+end":
		m.jumpToBoundary(key == "ctrl+end")
		return nil, true
	case "ctrl+j", "ctrl+k":
		m.toggleDisplayFlag(key == "ctrl+j")
		return nil, true
	case "ctrl+left":
		// Bubbles wordLeft never terminates when everything before the cursor
		// is whitespace. Move to the input start directly in that case.
		if m.wordBackwardAtStart() {
			var cmd tea.Cmd
			m.TextArea, cmd = m.TextArea.Update(tea.KeyPressMsg{Code: tea.KeyHome, Mod: tea.ModCtrl})
			return cmd, true
		}
	case "enter":
		return m.handleEnterKey(), true
	}
	return nil, false
}

func (m *ChatModel) handleUpKey() (tea.Cmd, bool) {
	if m.editing != nil && m.TextArea.Value() == m.editing.loaded {
		return m.startQueueEdit(m.editing.id), true
	}
	if m.editing == nil && m.TextArea.Value() == "" {
		if cmd := m.startQueueEdit(""); cmd != nil {
			return cmd, true
		}
	}
	if m.TextArea.Line() == 0 && m.TextArea.LineInfo().RowOffset == 0 {
		m.scrollBy(-1)
		return nil, true
	}
	return nil, false
}

func (m *ChatModel) jumpToBoundary(toEnd bool) {
	m.Follow = toEnd
	if !m.Follow {
		if m.droppedSettledLines > 0 {
			m.rebuildSettledLines()
		}
		m.scrollOffset = 0
	}
	m.refreshViewportContent()
}

func (m *ChatModel) toggleDisplayFlag(diffs bool) {
	if diffs {
		m.Flags.Diffs = !m.Flags.Diffs
	} else {
		m.Flags.Compaction = !m.Flags.Compaction
	}
	m.rebuildSettledLines()
	m.refreshViewportContent()
}

func (m *ChatModel) handleEnterKey() tea.Cmd {
	if m.editing != nil {
		return m.submitQueueEdit()
	}
	trimmed := strings.TrimSpace(m.TextArea.Value())
	// a draft typed while connecting waits in the composer
	if m.connecting() && (!strings.HasPrefix(trimmed, "/") || !m.isRecognizedCommand(trimmed)) {
		return nil
	}
	if trimmed == "/questions" {
		m.TextArea.Reset()
		if m.questions.Show() {
			m.syncLayout()
			return nil
		}
		m.syncLayout()
		return m.loadQuestionsCmd(true)
	}
	if trimmed != "" {
		var cmds []tea.Cmd
		m.TextArea.Reset()
		m.vimSubmitted()
		m.syncLayout()
		m.submitInput(trimmed, &cmds)
		return tea.Batch(cmds...)
	}
	return nil
}

func (m *ChatModel) handleMouseMsg(msg tea.MouseMsg) tea.Cmd {
	if m.terms != nil {
		return nil
	}
	if m.btw.open {
		if wheel, ok := msg.(tea.MouseWheelMsg); ok {
			switch wheelDirection(wheel.Button) {
			case -1:
				m.btw.scroll = max(0, m.btw.scroll-3)
			case 1:
				m.btw.scroll = min(m.btw.maxScroll, m.btw.scroll+3)
			}
		}
		return nil
	}
	if m.idleMotion(msg) {
		return nil
	}
	layout := m.chatLayout()
	firstRow := layout.transcriptTop
	mouse := msg.Mouse()
	point := func() transcript.Point {
		screen := max(0, min(m.Viewport.Height()-1, mouse.Y-firstRow))
		return transcript.Point{Row: m.scrollOffset + screen, Col: max(0, min(m.Viewport.Width(), mouse.X))}
	}
	switch msg := msg.(type) {
	case tea.MouseReleaseMsg:
		return m.handleMouseRelease(mouse, layout, point)
	case tea.MouseMotionMsg:
		if m.composerDragging && m.frame != nil {
			m.frame.forgetComposer()
			m.TextArea.ExtendSelection(mouse.X, mouse.Y-layout.editorTop)
			return nil
		}
		if m.dragAnchor != nil {
			m.dragHead = point()
			return m.steerDragScroll(mouse.Y - firstRow)
		}
	case tea.MouseClickMsg:
		return m.handleMouseClick(msg, mouse, layout, firstRow, point)
	case tea.MouseWheelMsg:
		m.handleMouseWheel(msg, mouse, layout, point)
	}
	return nil
}

func (m *ChatModel) handleMouseRelease(mouse tea.Mouse, layout chatLayout, point func() transcript.Point) tea.Cmd {
	if m.composerDragging && m.frame != nil {
		m.frame.forgetComposer()
		m.TextArea.ExtendSelection(mouse.X, mouse.Y-layout.editorTop)
		m.TextArea.EndSelection()
		m.composerDragging = false
		return nil
	}
	if m.dragAnchor == nil {
		return nil
	}
	m.dragHead = point()
	sel := transcript.Selection{Anchor: *m.dragAnchor, Head: m.dragHead, Gutter: m.Renderer.RailWidth()}
	isCtrl := m.dragCtrl || mouse.Mod.Contains(tea.ModCtrl) || mouse.Mod.Contains(tea.ModSuper)
	m.dragAnchor, m.dragDir, m.dragCtrl = nil, 0, false
	if isCtrl {
		return m.openFileAt(sel.Head.Row, sel.Head.Col)
	}
	if sel.IsEmpty() {
		return m.actAtCol(sel.Head.Row, sel.Head.Col)
	}
	if text := transcript.SelectedText(m.frameLines, sel); text != "" {
		return m.copied(text)
	}
	return nil
}

func (m *ChatModel) handleMouseClick(msg tea.MouseClickMsg, mouse tea.Mouse, layout chatLayout, firstRow int, point func() transcript.Point) tea.Cmd {
	if msg.Button != tea.MouseLeft {
		return nil
	}
	if len(m.effortOptions) > 0 {
		visible := m.effortVisibleRows()
		row := mouse.Y - (layout.editorTop + 3)
		if row >= 0 && row < visible {
			m.effortSelected = m.effortWindowStart() + row
		}
		return nil
	}
	if len(m.tierOptions) > 0 {
		visible := m.tierVisibleRows()
		row := mouse.Y - (layout.editorTop + 2)
		if row >= 0 && row < visible {
			m.tierSelected = m.tierWindowStart() + row
		}
		return nil
	}
	if m.frame != nil && mouse.Y >= layout.editorTop {
		y := mouse.Y - layout.editorTop
		if y < layout.editorHeight {
			cmd := m.TextArea.Focus()
			m.frame.forgetComposer()
			m.TextArea.BeginSelection(mouse.X, y)
			m.composerDragging = true
			m.syncLayout()
			return cmd
		}
		m.CommandMenu.SelectVisible(m.TextArea.Value(), m.composerCursor(), y-layout.editorHeight)
		return nil
	}
	if mouse.Y >= firstRow && mouse.Y < firstRow+m.Viewport.Height() {
		pt := point()
		m.dragAnchor = &pt
		m.dragHead = pt
		m.dragCtrl = mouse.Mod.Contains(tea.ModCtrl) || mouse.Mod.Contains(tea.ModSuper)
	}
	return nil
}

func wheelDirection(button tea.MouseButton) int {
	if button == tea.MouseWheelUp {
		return -1
	}
	if button == tea.MouseWheelDown {
		return 1
	}
	return 0
}

func (m *ChatModel) handleMouseWheel(msg tea.MouseWheelMsg, mouse tea.Mouse, layout chatLayout, point func() transcript.Point) {
	dir := wheelDirection(msg.Button)
	if len(m.effortOptions) == 0 && len(m.tierOptions) == 0 && m.frame != nil {
		y := mouse.Y - layout.menuTop
		if m.CommandMenu.ScrollVisible(m.TextArea.Value(), m.composerCursor(), y, dir) {
			return
		}
	}
	if len(m.effortOptions) > 0 {
		switch dir {
		case -1:
			m.effortSelected = max(0, m.effortSelected-1)
		case 1:
			m.effortSelected = min(len(m.effortOptions)-1, m.effortSelected+1)
		}
		return
	}
	if len(m.tierOptions) > 0 {
		switch dir {
		case -1:
			m.tierSelected = max(0, m.tierSelected-1)
		case 1:
			m.tierSelected = min(len(m.tierOptions)-1, m.tierSelected+1)
		}
		return
	}
	if dir != 0 {
		m.scrollBy(3 * dir)
	}
	if m.dragAnchor != nil {
		m.dragHead = point()
	}
}

func (m *ChatModel) handlePasteMsg(msg tea.PasteMsg) (tea.Cmd, bool) {
	if m.questions.Suggesting() {
		m.questions.Stow()
		m.syncLayout()
	}
	if m.questions.Focused() {
		m.questions.Paste(msg.Content)
		m.syncLayout()
		return nil, true
	}
	text := strings.ReplaceAll(msg.Content, "\r\n", "\n")
	if !collapses(text) {
		return nil, false
	}
	edited := m.trackComposerEdit()
	defer edited()
	m.TextArea.InsertString(m.Pastes.add(text))
	m.syncLayout()
	return nil, true
}

func (m *ChatModel) handleClipboardImagePastedMsg(msg ClipboardImagePastedMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
		return nil
	}
	switch {
	case msg.Err != nil:
		m.AddError(fmt.Sprintf("Could not paste: %v", msg.Err))
	case msg.Image == nil:
	case len(m.Images.referenced(m.TextArea.Value())) >= MaxPromptImages:
		m.AddError(fmt.Sprintf("A prompt can attach at most %d images and clips.", MaxPromptImages))
	default:
		edited := m.trackComposerEdit()
		defer edited()
		m.TextArea.InsertString(m.Images.add(pastedImage{*msg.Image, msg.thumb}))
		m.CopyStatus = msg.hint
		m.syncLayout()
		if msg.transmit != "" {
			return tea.Raw(msg.transmit)
		}
	}
	return nil
}

func (m *ChatModel) updateComposer(msg tea.Msg, cmds []tea.Cmd) tea.Cmd {
	// Keep the fallback for the textarea's private clipboard-result messages.
	// Cursor and focus updates cannot edit text and need no undo snapshot.
	switch msg.(type) {
	case cursor.BlinkMsg, tea.FocusMsg, tea.BlurMsg:
	default:
		edited := m.trackComposerEdit()
		defer edited()
	}
	oldRows := m.chatLayout().inputRows
	var taCmd tea.Cmd
	m.TextArea, taCmd = m.TextArea.Update(msg)
	// any message may move the caret, a selection or the virtual cursor without
	// changing the value the input block is cached on
	m.frame.forgetComposer()
	if m.chatLayout().inputRows != oldRows {
		m.syncLayout()
	}
	cmds = append(cmds, taCmd)

	return tea.Batch(cmds...)
}

// deleteMarker removes the whole image or paste marker that a deletion at
// the cursor would cut into, reporting whether there was one.
func (m *ChatModel) deleteMarker(backward bool) bool {
	lines := strings.Split(m.TextArea.Value(), "\n")
	row := m.TextArea.Line()
	if row >= len(lines) {
		return false
	}
	start, end, ok := markerSpan([]rune(lines[row]), m.TextArea.Column(), backward)
	if !ok {
		return false
	}
	edited := m.trackComposerEdit()
	defer edited()
	m.TextArea.SetCursorColumn(end)
	for range end - start {
		m.TextArea, _ = m.TextArea.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	m.syncLayout()
	return true
}

// wordBackwardAtStart reports whether the prompt has no word before its cursor.
// The textarea's word-backward handler loops indefinitely in this case.
func (m *ChatModel) wordBackwardAtStart() bool {
	lines := strings.Split(m.TextArea.Value(), "\n")
	row := m.TextArea.Line()
	if row < 0 || row >= len(lines) {
		return false
	}
	if slices.ContainsFunc(lines[:row], func(line string) bool { return strings.TrimSpace(line) != "" }) {
		return false
	}
	col := m.TextArea.LineInfo().StartColumn + m.TextArea.LineInfo().ColumnOffset
	current := []rune(lines[row])
	col = max(0, min(col, len(current)))
	return strings.TrimSpace(string(current[:col])) == ""
}

func (m *ChatModel) isRecognizedCommand(input string) bool {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") {
		return false
	}
	fields := strings.Fields(trimmed)
	token, typed := fields[0], len(fields) > 1
	switch token {
	case "/a", "/agents", "/sessions", "/q", "/quit", "/exit", "/new", "/persona", "/personas", "/model", "/extensions",
		"/plugins", "/tree", "/fork", "/btw", "/quota", "/usage", "/stats", "/wrapped", "/context", "/t", "/thinking", "/v", "/verbose",
		"/status", "/login", "/accounts", "/mouse", "/skills", "/instructions", "/mcp", "/cd", "/effort", "/tier", "/compact", "/kernel", "/reload",
		"/work", "/paperclips", "/webhooks", "/export", "/discord", "/config", "/settings":
		return true
	}
	// Text after a command that declares no arguments is a prompt that
	// happens to start with the command's name.
	return m.CommandMenu.Recognizes(token, typed)
}

func (m *ChatModel) submitInput(input string, cmds *[]tea.Cmd) {
	// /btw is intercepted here, before any catalog or prompt path, so it is
	// handled even when the daemon has no side question capability.
	if question, ok := parseBtwInput(input); ok {
		m.startSideQuestion(question, input, cmds)
		return
	}
	if strings.HasPrefix(input, "!") {
		m.startShellCommand(input, cmds)
		return
	}
	if strings.HasPrefix(input, "/") && m.isRecognizedCommand(input) {
		m.handleSubmittedCommand(input, cmds)
		return
	}
	if input != "." && m.termsFor != nil {
		if terms := m.termsFor(m.Provider); terms != nil {
			m.terms, m.termsHeld = termswarning.FirstMessage(*terms), input
			return
		}
	}
	m.submitPrompt(input, cmds)
}

// termsKey answers the terms box: enter sends the held message and records
// the warning as seen, esc puts the message back in the composer.
func (m *ChatModel) termsKey(msg tea.KeyPressMsg) tea.Cmd {
	proceed, closed := m.terms.Key(msg)
	if !closed {
		return nil
	}
	id, held := m.terms.ID(), m.termsHeld
	m.terms, m.termsHeld = nil, ""
	if !proceed {
		m.TextArea.SetValue(held)
		m.syncLayout()
		return nil
	}
	cmds := []tea.Cmd{func() tea.Msg { return termsSeenMsg{ID: id} }}
	m.submitPrompt(held, &cmds)
	return tea.Batch(cmds...)
}

// fitsOneMessage reports whether images stay inside what one prompt carries,
// telling the person how far over they are when they do not.
func (m *ChatModel) fitsOneMessage(images []pastedImage) bool {
	total := attachmentBytes(images)
	if total <= MaxMessageBytes {
		return true
	}
	m.AddError(fmt.Sprintf("Attachments are %d MiB together. One prompt sends at most %d MiB; remove some.", (total+(1<<20)-1)>>20, MaxMessageBytes>>20))
	return false
}

// submitPrompt sends input as a message, or queues it behind the turn.
func (m *ChatModel) submitPrompt(input string, cmds *[]tea.Cmd) {
	if m.pendingSendCount() >= MaxPendingUsers {
		m.AddError("Too many messages are waiting. Wait for the current reply to finish before sending another message.")
		m.refreshViewportContent()
		return
	}

	m.ClearNotices()
	m.TurnFailed = false
	m.Stopped = false

	continuation := input == "."
	var images []daemon.ImageAttachment
	var pastes []string
	if !continuation {
		var pasted []pastedImage
		input, pasted = m.Images.resolve(input)
		if !m.fitsOneMessage(pasted) {
			return
		}
		for _, image := range pasted {
			images = append(images, image.ImageAttachment)
		}
		input, pastes = m.Pastes.resolve(input)
	}
	handle, err := m.client.PrepareTurn(input, images, pastes, continuation)
	if err != nil {
		m.AddError(err.Error())
		return
	}
	m.vimSubmitted()
	cmd := m.sendCmd(handle, input, images, pastes, continuation)
	if continuation {
		if m.pendingContinuations == nil {
			m.pendingContinuations = make(map[string]pendingOperation)
		}
		m.pendingContinuations[handle.ID()] = pendingOperation{Handle: handle}
	}
	if !continuation {
		m.Images.restore(nil)
		m.Pastes.restore(nil)
		m.pendingUsers = append(m.pendingUsers, PendingUserTurn{Text: input, Images: images, Pastes: pastes, At: time.Now().UnixMilli(), Handle: handle, OperationID: handle.ID()})
	}
	m.isSending, m.sentHere, m.Follow = true, true, true
	m.reseedMood()
	m.refreshViewportContent()
	*cmds = append(*cmds, cmd, m.startAnimation())
}

func (m *ChatModel) handleSubmittedCommand(input string, cmds *[]tea.Cmd) {
	m.vimSubmitted()
	m.TextArea.Reset()
	m.syncLayout()
	trimmed := strings.TrimSpace(input)
	emit := func(msg tea.Msg) { *cmds = append(*cmds, func() tea.Msg { return msg }) }

	if question, ok := parseBtwInput(trimmed); ok {
		m.startSideQuestion(question, trimmed, cmds)
		return
	}

	name, args, _ := strings.Cut(trimmed, " ")
	if command, ok := m.CommandMenu.InputCommand(name); ok {
		m.submitInputCommand(command, input, trimmed, args, cmds)
		return
	}

	if msg, ok := staticSlashCommandMsg(trimmed); ok {
		emit(msg)
		return
	}

	switch trimmed {
	case "/q", "/quit", "/exit":
		m.Close()
		emit(ChatQuitMsg{})
	case "/t", "/thinking", "/v", "/verbose":
		if trimmed == "/t" || trimmed == "/thinking" {
			m.Flags.Thinking = !m.Flags.Thinking
		} else {
			m.Flags.Tools = !m.Flags.Tools
		}
		m.rebuildSettledLines()
		m.refreshViewportContent()
	case "/status":
		m.appendStatusNote()
	default:
		m.dispatchFallbackSlashCommand(trimmed, emit)
	}
}

func (m *ChatModel) submitInputCommand(command daemon.SessionCommand, input, trimmed, args string, cmds *[]tea.Cmd) {
	if m.pendingSendCount() >= MaxPendingUsers {
		m.AddError("Too many messages are waiting.")
		return
	}
	var handle *daemon.OperationHandle
	arguments, err := daemon.ParseCommandArguments(command, args)
	if err == nil {
		handle, err = m.client.PrepareCommand(command.CommandID, arguments)
	}
	if err != nil {
		m.TextArea.SetValue(input)
		m.AddError(err.Error())
		return
	}
	m.pendingUsers = append(m.pendingUsers, PendingUserTurn{Text: trimmed, At: time.Now().UnixMilli(), Handle: handle, OperationID: handle.ID()})
	m.isSending, m.sentHere, m.Follow = true, true, true
	m.TurnFailed, m.Stopped = false, false
	*cmds = append(*cmds, m.sendCmd(handle, trimmed, nil, nil, false), m.startAnimation())
	m.refreshViewportContent()
}

var staticSlashCommands = map[string]tea.Msg{
	"/agents":       ChatOpenAgentsMsg{},
	"/a":            ChatBackToSessionsMsg{},
	"/sessions":     ChatBackToSessionsMsg{},
	"/new":          ChatNewSessionMsg{},
	"/persona":      ChatExecuteCommandMsg{Name: "/persona"},
	"/personas":     ChatExecuteCommandMsg{Name: "/personas"},
	"/model":        ChatOpenModelPickerMsg{},
	"/extensions":   extensions.OpenPickerMsg{},
	"/plugins":      extensions.OpenPickerMsg{},
	"/tree":         ChatOpenTreePickerMsg{},
	"/fork":         ChatOpenForkPickerMsg{},
	"/quota":        ChatOpenQuotaMsg{},
	"/usage":        ChatOpenUsageMsg{},
	"/stats":        ChatOpenStatsMsg{},
	"/wrapped":      ChatOpenWrappedMsg{},
	"/context":      ChatOpenContextInspectorMsg{},
	"/ttl":          ChatOpenPageMsg{Command: "/ttl"},
	"/requests":     ChatOpenPageMsg{Command: "/requests"},
	"/webhooks":     webhooks.OpenMsg{},
	"/export":       export.OpenMsg{},
	"/discord":      discord.OpenMsg{},
	"/settings":     settings.OpenMsg{},
	"/config":       fields.OpenMsg{},
	"/skills":       extensions.OpenCapabilityMsg{Kind: "skills"},
	"/instructions": extensions.OpenCapabilityMsg{Kind: "instructions"},
	"/mcp":          extensions.OpenCapabilityMsg{Kind: "mcp"},
}

func staticSlashCommandMsg(trimmed string) (tea.Msg, bool) {
	msg, ok := staticSlashCommands[trimmed]
	return msg, ok
}

func (m *ChatModel) appendStatusNote() {
	statusText := fmt.Sprintf("session: %s\nworkspace: %s\nmodel: %s", m.SessionID, m.Workspace, m.Model)
	if m.Effort != "" {
		statusText += "\neffort: " + m.Effort
	}
	if m.Usage != nil {
		statusText += "\ntokens: " + formatUsage(m.Usage)
		if m.Usage.Spent != nil {
			statusText += "\nspent: " + daemon.FormatCharge(m.Usage.Spent.Usd)
			if m.Usage.Spent.Basis != "" {
				statusText += " (" + m.Usage.Spent.Basis + ")"
			}
			statusText += " this session"
		}
	}
	m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryNote, Text: statusText})
	m.refreshViewportContent()
}

func (m *ChatModel) dispatchFallbackSlashCommand(trimmed string, emit func(tea.Msg)) {
	switch {
	case strings.HasPrefix(trimmed, "/model "):
		emit(ChatExecuteCommandMsg{Name: "/model", Args: strings.TrimSpace(trimmed[7:])})
	case trimmed == "/login" || strings.HasPrefix(trimmed, "/login "):
		emit(ChatOpenLoginMsg{Name: strings.TrimSpace(strings.TrimPrefix(trimmed, "/login"))})
	case trimmed == "/accounts" || strings.HasPrefix(trimmed, "/accounts "):
		emit(ChatOpenLoginMsg{Name: strings.TrimSpace(strings.TrimPrefix(trimmed, "/accounts"))})
	default:
		if m.CommandMenu.HasPage(trimmed) {
			emit(ChatOpenPageMsg{Command: trimmed})
			return
		}
		cmdName, cmdArgs, _ := strings.Cut(trimmed, " ")
		emit(ChatExecuteCommandMsg{Name: cmdName, Args: cmdArgs})
	}
}

const (
	// holdGap is the longest pause between two repeats of a held key. Tapping
	// is slower than any key repeat rate a terminal sends.
	holdGap = 110 * time.Millisecond
	// holdChars is how long a hold deletes characters before it takes words.
	holdChars = 600 * time.Millisecond
	// holdWordPace is the least time between two words, whatever the repeat rate.
	holdWordPace = 80 * time.Millisecond
)

type backspaceStep int

const (
	deleteChar backspaceStep = iota
	deleteWord
	deleteNothing
)

// heldBackspace tells a held backspace from tapping by the rhythm of its
// repeats, so a long hold moves on from characters to words. A terminal
// reports a repeat as one more key press.
type heldBackspace struct {
	since, last, word time.Time
}

// press returns what the backspace arriving at now deletes.
func (h *heldBackspace) press(now time.Time) backspaceStep {
	if now.Sub(h.last) > holdGap {
		h.since = now
	}
	h.last = now
	switch {
	case now.Sub(h.since) < holdChars:
		return deleteChar
	case now.Sub(h.word) < holdWordPace:
		return deleteNothing
	}
	h.word = now
	return deleteWord
}

// queuedEdit is the queued message the composer is editing. The message stays
// held while it is edited; stash is the draft the composer held before.
type queuedEdit struct {
	id     string
	loaded string
	stash  editDraft
	lease  time.Duration
	saving bool
}

// editDraft is a composer's text with the attachments its markers name.
type editDraft struct {
	text   string
	images promptImages
	pastes promptPastes
}

// ChatQueueHeldMsg answers a hold, or a renewal of the hold on the message
// being edited.
type ChatQueueHeldMsg struct {
	Err        error
	SessionID  string
	ID         string
	LeaseMs    int64
	Generation int64
	Renew      bool
}

// ChatQueueRenewMsg fires when the hold on the message being edited is due to
// be renewed.
type ChatQueueRenewMsg struct {
	SessionID  string
	ID         string
	Generation int64
}

// ChatQueueEditedMsg answers saving an edit to a queued message.
type ChatQueueEditedMsg struct {
	Err        error
	SessionID  string
	ID         string
	Text       string
	Images     []daemon.ImageAttachment
	Pastes     []string
	Generation int64
}

// ChatQueueDroppedMsg answers cancelling a queued message from the composer.
type ChatQueueDroppedMsg struct {
	Err        error
	SessionID  string
	ID         string
	Generation int64
}

// handleQueueEdit applies the answers to the edit of a queued message.
func (m *ChatModel) handleQueueEdit(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatQueueHeldMsg:
		if !m.isCurrentSession(msg.SessionID, msg.Generation) {
			return nil, true
		}
		return m.queueHeld(msg), true
	case ChatQueueRenewMsg:
		return m.queueRenew(msg), true
	case ChatQueueEditedMsg:
		if !m.isCurrentSession(msg.SessionID, msg.Generation) {
			return nil, true
		}
		return m.queueEdited(msg), true
	case ChatQueueDroppedMsg:
		if !m.isCurrentSession(msg.SessionID, msg.Generation) {
			return nil, true
		}
		m.queueDropped(msg)
		return nil, true
	}
	return nil, false
}

func (m *ChatModel) queueRenew(msg ChatQueueRenewMsg) tea.Cmd {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) || m.editing == nil || m.editing.id != msg.ID {
		return nil
	}
	if m.editing.saving {
		return m.renewLater(msg.ID, m.editing.lease)
	}
	return m.holdQueued(msg.ID, true)
}

// queueHeld loads a held message into the composer, or, while already editing,
// steps to the one before it. A renewal keeps the lease running.
func (m *ChatModel) queueHeld(msg ChatQueueHeldMsg) tea.Cmd {
	if !msg.Renew {
		m.queueHold = false
	}
	if msg.Renew {
		if m.editing == nil || m.editing.id != msg.ID {
			return nil
		}
		if msg.Err != nil {
			if daemon.IsAPICode(msg.Err, "input_not_waiting") {
				return m.readUnderEdit()
			}
			m.AddError("Could not keep the queued message on hold: " + msg.Err.Error())
			return m.renewLater(msg.ID, m.editing.lease)
		}
		m.editing.lease = time.Duration(msg.LeaseMs) * time.Millisecond
		return m.renewLater(msg.ID, m.editing.lease)
	}
	if msg.Err != nil {
		if daemon.IsAPICode(msg.Err, "input_not_waiting") {
			m.AddNotice("The agent already read that message, so it goes as it was sent.")
		} else {
			m.AddError("Could not edit the queued message: " + msg.Err.Error())
		}
		return nil
	}
	index := slices.IndexFunc(m.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == msg.ID })
	if index < 0 {
		return m.releaseQueued(msg.ID)
	}
	var cmd tea.Cmd
	if m.editing != nil {
		cmd = m.releaseQueued(m.editing.id)
	} else {
		m.editing = &queuedEdit{stash: m.currentDraft()}
	}
	m.editing.id = msg.ID
	m.editing.lease = time.Duration(msg.LeaseMs) * time.Millisecond
	m.loadEditing(m.pendingUsers[index])
	m.refreshViewportContent()
	return tea.Batch(cmd, m.renewLater(msg.ID, m.editing.lease))
}

// queueEdited applies a saved edit to the local copy of the message, then
// restores the draft the composer held before the edit.
func (m *ChatModel) queueEdited(msg ChatQueueEditedMsg) tea.Cmd {
	if m.editing == nil || m.editing.id != msg.ID {
		return nil
	}
	m.editing.saving = false
	if msg.Err != nil {
		if daemon.IsAPICode(msg.Err, "input_not_waiting") {
			return m.readUnderEdit()
		}
		m.AddError("Could not save the edit: " + msg.Err.Error())
		return nil
	}
	if index := slices.IndexFunc(m.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == msg.ID }); index >= 0 {
		m.pendingUsers[index].Text = msg.Text
		m.pendingUsers[index].Images = msg.Images
		m.pendingUsers[index].Pastes = msg.Pastes
	}
	m.leaveEdit(m.editing.stash)
	return nil
}

// queueDropped removes the cancelled message. One the turn already read keeps
// its place, so the draft comes back with a note.
func (m *ChatModel) queueDropped(msg ChatQueueDroppedMsg) {
	if m.editing == nil || m.editing.id != msg.ID {
		return
	}
	m.editing.saving = false
	if msg.Err != nil && !daemon.IsAPICode(msg.Err, "queue_item_not_found") {
		m.AddError("Could not cancel the queued message: " + msg.Err.Error())
		return
	}
	if msg.Err != nil {
		m.AddNotice("The agent already read that message.")
	}
	m.pendingUsers = slices.DeleteFunc(m.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == msg.ID })
	m.leaveEdit(m.editing.stash)
}

// startQueueEdit holds the latest queued message, or with after set the one
// queued before it. It does nothing when no such message waits.
func (m *ChatModel) startQueueEdit(after string) tea.Cmd {
	end := len(m.pendingUsers)
	if after != "" {
		end = slices.IndexFunc(m.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == after })
		if end < 0 {
			return nil
		}
	}
	if m.queueHold || (m.editing != nil && m.editing.saving) {
		return nil
	}
	for i := end - 1; i >= 0; i-- {
		if p := m.pendingUsers[i]; p.Queued && !p.Expired && p.OperationID != "" {
			m.queueHold = true
			return m.holdQueued(p.OperationID, false)
		}
	}
	return nil
}

// submitQueueEdit saves the composer as the edit, or cancels the message when
// the composer is empty.
func (m *ChatModel) submitQueueEdit() tea.Cmd {
	if m.editing.saving || m.queueHold {
		return nil
	}
	m.editing.saving = true
	if strings.TrimSpace(m.TextArea.Value()) == "" {
		return m.dropQueued(m.editing.id)
	}
	text, pasted := m.Images.resolve(m.TextArea.Value())
	if !m.fitsOneMessage(pasted) {
		m.editing.saving = false
		return nil
	}
	var images []daemon.ImageAttachment
	for _, image := range pasted {
		images = append(images, image.ImageAttachment)
	}
	text, pastes := m.Pastes.resolve(text)
	client, session, gen, id := m.client, m.SessionID, m.Generation, m.editing.id
	return func() tea.Msg {
		err := client.EditQueuedInput(context.Background(), id, text, images, pastes)
		return ChatQueueEditedMsg{SessionID: session, Generation: gen, ID: id, Text: text, Images: images, Pastes: pastes, Err: err}
	}
}

// cancelEdit releases the hold and restores the composer's draft; the message
// goes as it was.
func (m *ChatModel) cancelEdit() tea.Cmd {
	cmd := m.releaseQueued(m.editing.id)
	m.leaveEdit(m.editing.stash)
	return cmd
}

// readUnderEdit keeps what was typed as a draft when the turn read the message
// before the edit could land.
func (m *ChatModel) readUnderEdit() tea.Cmd {
	m.AddNotice("The agent already read that message; what you typed stays in the composer.")
	m.leaveEdit(joinDrafts(m.editing.stash, m.currentDraft()))
	return nil
}

// leaveEdit ends the edit and shows draft in the composer.
func (m *ChatModel) leaveEdit(draft editDraft) {
	m.editing = nil
	m.TextArea.SetValue(draft.text)
	m.Images, m.Pastes = draft.images, draft.pastes
	m.syncLayout()
	m.refreshViewportContent()
}

func (m *ChatModel) currentDraft() editDraft {
	return editDraft{text: m.TextArea.Value(), images: m.Images, pastes: m.Pastes}
}

// loadEditing puts a queued message's text and attachments in the composer,
// numbered from one.
func (m *ChatModel) loadEditing(p PendingUserTurn) {
	m.Images, m.Pastes = promptImages{}, promptPastes{}
	text := m.Images.adopt(p.Text, unseen(p.Images))
	text = m.Pastes.adopt(text, p.Pastes)
	m.TextArea.SetValue(text)
	m.editing.loaded = m.TextArea.Value()
	m.syncLayout()
}

// joinDrafts puts two drafts one after the other, a paragraph apart, with
// their attachments numbered once.
func joinDrafts(first, second editDraft) editDraft {
	var joined editDraft
	var parts []string
	for _, draft := range []editDraft{first, second} {
		if draft.text == "" {
			continue
		}
		text, images := draft.images.resolve(draft.text)
		text, pastes := draft.pastes.resolve(text)
		text = joined.images.adopt(text, images)
		parts = append(parts, joined.pastes.adopt(text, pastes))
	}
	joined.text = strings.Join(parts, "\n\n")
	return joined
}

// holdQueued holds a queued message; a renewal extends the hold on the one
// being edited.
func (m *ChatModel) holdQueued(id string, renew bool) tea.Cmd {
	client, session, gen := m.client, m.SessionID, m.Generation
	return func() tea.Msg {
		lease, err := client.HoldQueuedInput(context.Background(), id)
		return ChatQueueHeldMsg{SessionID: session, Generation: gen, ID: id, LeaseMs: lease, Err: err, Renew: renew}
	}
}

// releaseQueued lets a held message be read. A release that fails needs no
// report: the lease lapses on its own.
func (m *ChatModel) releaseQueued(id string) tea.Cmd {
	client := m.client
	return func() tea.Msg {
		_ = client.ReleaseQueuedInput(context.Background(), id)
		return nil
	}
}

// dropQueued cancels a queued message without touching the running turn.
func (m *ChatModel) dropQueued(id string) tea.Cmd {
	client, session, gen := m.client, m.SessionID, m.Generation
	return func() tea.Msg {
		err := client.CancelQueuedInput(context.Background(), id)
		return ChatQueueDroppedMsg{SessionID: session, Generation: gen, ID: id, Err: err}
	}
}

// editRows names the queued message being edited, above the composer.
func (m *ChatModel) editRows(width int) []string {
	if m.editing == nil {
		return nil
	}
	line := "editing a queued message · send it empty to remove it"
	if m.editing.saving {
		line = "saving the edit…"
	}
	return []string{chrome.DefaultStyles.Warning.Render(ansi.Truncate(line, width, "…"))}
}

// renewLater renews the hold a third of its lease from now.
func (m *ChatModel) renewLater(id string, lease time.Duration) tea.Cmd {
	session, gen := m.SessionID, m.Generation
	return tea.Tick(lease/3, func(time.Time) tea.Msg {
		return ChatQueueRenewMsg{SessionID: session, ID: id, Generation: gen}
	})
}

func parseShellInput(input string) (string, bool) {
	if !strings.HasPrefix(input, "!") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(input, "!")), true
}

func (m *ChatModel) startShellCommand(input string, cmds *[]tea.Cmd) {
	command, recognized := parseShellInput(input)
	if !recognized {
		return
	}
	if m.shellSubmitting {
		m.TextArea.SetValue(input)
		m.AddError("A shell command is still starting.")
		return
	}
	if command == "" {
		m.TextArea.SetValue(input)
		m.AddError("Type a shell command after !.")
		return
	}
	if m.Host != "" {
		m.TextArea.SetValue(input)
		m.AddError("! shell commands are unavailable for remote workspaces. No local command was run.")
		return
	}
	for _, entry := range m.History.Entries() {
		if entry.Kind == transcript.EntryShell && entry.ShellCommand != nil && entry.ShellCommand.Status == "running" {
			m.TextArea.SetValue(input)
			m.AddError("A shell command is already running. Cancel it or wait for it to finish.")
			return
		}
	}
	if m.shellIDsByCommand == nil {
		m.shellIDsByCommand = map[string]string{}
	}
	id := m.shellIDsByCommand[command]
	if id == "" {
		var err error
		id, err = daemon.NewID()
		if err != nil {
			m.TextArea.SetValue(input)
			m.AddError(err.Error())
			return
		}
		m.shellIDsByCommand[command] = id
	}
	m.ClearNotices()
	m.shellSubmitting = true
	*cmds = append(*cmds, m.shellSubmitCmd(id, command, input))
	m.AddNotice("starting shell command…")
	m.syncLayout()
}

func (m *ChatModel) shellSubmitCmd(id, command, original string) tea.Cmd {
	session, generation, client := m.SessionID, m.Generation, m.client
	return func() tea.Msg {
		result, err := client.PutShellCommand(context.Background(), id, command)
		if err != nil {
			// A lost response is ambiguous. Query the same id before presenting a
			// retry; if that too fails, the retained ID makes a later retry safe.
			if recovered, readErr := client.GetShellCommand(context.Background(), id); readErr == nil && recovered.Command == command {
				result, err = recovered, nil
			}
		}
		return ChatShellSubmitMsg{Err: err, Command: result, SessionID: session, OriginalInput: original, Generation: generation}
	}
}

func (m *ChatModel) upsertShellCommand(command daemon.ShellCommand) {
	if at := m.History.Find(command.ID); at >= 0 {
		entry := m.History.Entries()[at].ReconcileShellCommand(command)
		m.History.Replace(entry)
	} else {
		m.History.Append(transcript.NewShellEntry(command))
	}
	m.burstEpoch++ // The shell card may change without changing its history ID.
	m.rebuildSettledLines()
	m.refreshViewportContent()
}

func (m *ChatModel) cancelShellCommand(id string) tea.Cmd {
	for _, entry := range m.History.Entries() {
		if entry.Kind == transcript.EntryShell && entry.ShellCommand != nil && entry.ShellCommand.ID == id && entry.ShellCommand.Status == "running" {
			session, generation, client := m.SessionID, m.Generation, m.client
			return func() tea.Msg {
				command, err := client.StopShellCommand(context.Background(), id)
				return ChatShellCancelMsg{Err: err, Command: command, SessionID: session, Generation: generation}
			}
		}
	}
	return nil
}

func (m *ChatModel) shellOutputCmd(id string) tea.Cmd {
	if m.shellOutputOwner != id || m.shellOutputLoading {
		return nil
	}
	target := m.shellOutputTargetBytes(id)
	if target <= 0 {
		return nil
	}
	m.shellOutputLoading = true
	m.shellOutputRequest++
	request := m.shellOutputRequest
	session, generation, client := m.SessionID, m.Generation, m.client
	return func() tea.Msg {
		text, err := fetchShellOutput(client, id, target)
		return ChatShellOutputMsg{Err: err, ID: id, Text: text, SessionID: session, Generation: generation, Request: request}
	}
}

func (m *ChatModel) shellOutputTargetBytes(id string) int64 {
	for _, entry := range m.History.Entries() {
		if entry.ID == id && entry.ShellCommand != nil {
			return entry.ShellCommand.OutputBytes
		}
	}
	return 0
}

// A request belongs to one expansion. Reopening even the same command
// starts a new request, so a late reply cannot populate a closed card.
func (m *ChatModel) selectShellOutput(id string) {
	if m.shellOutputOwner == id {
		return
	}
	if at := m.History.Find(m.shellOutputOwner); at >= 0 {
		old := m.History.Entries()[at]
		m.Renderer = m.Renderer.CloseFold(transcript.EntryKey(old))
		old.ReleaseShellOutput()
		m.History.Replace(old)
		m.rebuildSettledLines()
		m.refreshViewportContent()
	}
	m.shellOutputOwner = id
	m.shellOutputLoading = false
}

func fetchShellOutput(client *daemon.ChatClient, id string, target int64) (string, error) {
	var output strings.Builder
	offset := int64(0)
	for offset < target {
		page, err := client.GetShellCommandOutput(context.Background(), id, offset, 65536)
		if err != nil {
			return "", err
		}
		output.WriteString(page.Text)
		offset += int64(len(page.Text))
		if page.NextOffset == nil || *page.NextOffset <= offset-int64(len(page.Text)) {
			break
		}
		if *page.NextOffset != offset {
			return "", errors.New("could not load the full shell output")
		}
	}
	if offset != target {
		return "", errors.New("could not load the full shell output")
	}
	return output.String(), nil
}

func (m *ChatModel) expandShellEntry(entry transcript.Entry) tea.Cmd {
	if entry.ShellCommand == nil {
		return nil
	}
	m.selectShellOutput(entry.ID)
	if _, loaded := entry.LoadedShellOutput(); loaded {
		return nil
	}
	if entry.ShellCommand.OutputBytes <= int64(len(entry.ShellCommand.Output)) {
		entry.CacheShellOutput(entry.ShellCommand.Output)
		m.History.Replace(entry)
		m.rebuildSettledLines()
		m.refreshViewportContent()
		return nil
	}
	return m.shellOutputCmd(entry.ShellCommand.ID)
}

func (m *ChatModel) collapseShellEntry(entry transcript.Entry) {
	if m.shellOutputOwner == entry.ID {
		m.selectShellOutput("")
	}
}

func (m *ChatModel) toggleLatestShell() tea.Cmd {
	entries := m.History.Entries()
	for _, entry := range slices.Backward(entries) {
		if entry.Kind != transcript.EntryShell || entry.ShellCommand == nil {
			continue
		}
		key := transcript.EntryKey(entry)
		renderer, open := m.Renderer.ToggleFoldState(key)
		m.Renderer = renderer
		if open {
			return m.expandShellEntry(entry)
		}
		m.collapseShellEntry(entry)
		return nil
	}
	return nil
}

func (m *ChatModel) handleShellResult(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatShellSubmitMsg:
		m.handleShellSubmitMsg(msg)
		return nil, true
	case ChatShellCancelMsg:
		m.handleShellCancelMsg(msg)
		return nil, true
	case ChatShellOutputMsg:
		return m.handleShellOutputMsg(msg), true
	}
	return nil, false
}

func (m *ChatModel) handleShellSubmitMsg(msg ChatShellSubmitMsg) {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) {
		return
	}
	m.shellSubmitting = false
	if msg.Err != nil {
		m.TextArea.SetValue(msg.OriginalInput)
		m.syncLayout()
		m.AddError(fmt.Sprintf("shell command was not confirmed: %v", msg.Err))
		return
	}
	delete(m.shellIDsByCommand, msg.Command.Command)
	m.upsertShellCommand(msg.Command)
}

func (m *ChatModel) handleShellCancelMsg(msg ChatShellCancelMsg) {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) {
		return
	}
	if msg.Err != nil {
		m.AddError(msg.Err.Error())
		return
	}
	m.upsertShellCommand(msg.Command)
}

func (m *ChatModel) handleShellOutputMsg(msg ChatShellOutputMsg) tea.Cmd {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) {
		return nil
	}
	if m.shellOutputOwner != msg.ID || !m.shellOutputLoading || m.shellOutputRequest != msg.Request {
		return nil
	}
	m.shellOutputLoading = false
	if msg.Err != nil {
		m.AddError(msg.Err.Error())
		return nil
	}
	at := m.History.Find(msg.ID)
	if at < 0 {
		return nil
	}
	entry := m.History.Entries()[at]
	if entry.ShellCommand == nil {
		return nil
	}
	if entry.ShellCommand.OutputBytes > int64(len(msg.Text)) {
		return m.shellOutputCmd(msg.ID)
	}
	entry.CacheShellOutput(msg.Text)
	m.History.Replace(entry)
	m.rebuildSettledLines()
	m.refreshViewportContent()
	return nil
}

func currentModelNameStyle() modelpicker.NameStyle {
	switch fields.CurrentPreferences().Names {
	case fields.NamesIDs:
		return modelpicker.NamesIDs
	case fields.NamesLowercase:
		return modelpicker.NamesLowercase
	case fields.NamesPretty:
		return modelpicker.NamesPretty
	}
	return modelpicker.NamesIDs
}

// Effort choices come from the active model, not the command catalog's examples.
func (m *ChatModel) openEffortSelector(levels []string) {
	m.effortLevels = slices.Clone(levels)
	chosen := m.Effort
	if m.Pending != nil && m.Pending.Effort != nil {
		chosen = daemon.PendingValue(*m.Pending.Effort)
	}
	m.effortDefaultChoice = "inherit"
	if chosen == "default" {
		m.effortDefaultChoice = "default"
	}
	m.rebuildEffortOptions(modelpicker.ReasoningEffort(chosen, m.effortDefault, m.effortProfile))
	m.TextArea.Reset()
	m.syncLayout()
}

func (m *ChatModel) rebuildEffortOptions(selected string) {
	preferred := modelpicker.ReasoningEffort(m.effortDefaultChoice, m.effortDefault, m.effortProfile)
	m.effortOptions = modelpicker.LevelChoices(m.effortLevels, preferred)
	if selected == "" {
		selected = preferred
	}
	if selected == "" {
		selected = "inherit"
	}
	m.effortSelected = max(0, slices.Index(m.effortOptions, selected))
}

func (m *ChatModel) effortVisibleRows() int {
	return min(len(m.effortOptions), max(1, m.Height-10))
}

func (m *ChatModel) effortWindowStart() int {
	visible := m.effortVisibleRows()
	return max(0, min(m.effortSelected-visible/2, len(m.effortOptions)-visible))
}

func (m *ChatModel) effortSelectorView() string {
	width := m.chatWidth()
	visible := m.effortVisibleRows()
	start := m.effortWindowStart()
	rows := make([]string, 0, visible)
	for i := start; i < start+visible; i++ {
		choice := m.effortOptions[i]
		label := currentModelNameStyle().ReasoningName(choice)
		preferred := modelpicker.ReasoningEffort(m.effortDefaultChoice, m.effortDefault, m.effortProfile)
		switch {
		case choice == "inherit":
			label = "Provider default · level not reported"
		case !slices.Contains(m.effortLevels, choice) && (choice != preferred || !m.usesAdapterEffortDefault()):
			label += " · Unsupported"
		case choice == preferred:
			label += " · Default"
		}
		marker, style := "  ", chrome.DefaultStyles.Muted
		if i == m.effortSelected {
			marker, style = "● ", chrome.DefaultStyles.Selected.Bold(true)
		}
		rows = append(rows, style.Render(ansi.Truncate(marker+label, width, "…")))
	}
	return strings.Join(rows, "\n")
}

func (m *ChatModel) selectedEffort() string {
	if len(m.effortOptions) == 0 {
		return m.Effort
	}
	choice := m.effortOptions[m.effortSelected]
	if choice == "inherit" || choice == modelpicker.ReasoningEffort(m.effortDefaultChoice, m.effortDefault, m.effortProfile) {
		return m.effortDefaultChoice
	}
	return choice
}

func (m *ChatModel) effortSelectorDescription() string {
	effective := modelpicker.ReasoningEffort(m.selectedEffort(), m.effortDefault, m.effortProfile)
	if effective != "" && !slices.Contains(m.effortLevels, effective) && !m.usesAdapterEffortDefault() {
		return "Unsupported by this model; choose another level or use ctrl+t for the model default"
	}
	return modelpicker.ReasoningSource(m.selectedEffort(), m.effortDefault, m.effortProfile, m.Provider, m.effortDefaultSource)
}

func (m *ChatModel) effortSelectorHint() string {
	hint := "↑↓ choose · enter · esc"
	if m.selectedEffort() != "inherit" {
		hint += " · ctrl+x reset"
	}
	if modelpicker.ProfileEffort(m.effortProfile) {
		action := "model default"
		if m.effortDefaultChoice == "default" {
			action = "profile default"
		}
		hint += " · ctrl+t " + action
	}
	return hint
}

func (m *ChatModel) tierVisibleRows() int {
	return min(len(m.tierOptions), max(1, m.Height-10))
}

func (m *ChatModel) tierWindowStart() int {
	visible := m.tierVisibleRows()
	return max(0, min(m.tierSelected-visible/2, len(m.tierOptions)-visible))
}

func (m *ChatModel) tierSelectorView() string {
	width := m.chatWidth()
	visible := m.tierVisibleRows()
	start := m.tierWindowStart()
	rows := make([]string, 0, visible)
	for i := start; i < start+visible; i++ {
		choice := m.tierOptions[i]
		label := choice.Label
		if choice.Note != "" {
			label += " · " + choice.Note
		}
		marker, style := "  ", chrome.DefaultStyles.Muted
		if i == m.tierSelected {
			marker, style = "● ", chrome.DefaultStyles.Selected.Bold(true)
		}
		rows = append(rows, style.Render(ansi.Truncate(marker+label, width, "…")))
	}
	return strings.Join(rows, "\n")
}

func (m *ChatModel) selectedTierLabel() string {
	if len(m.tierOptions) == 0 {
		return "default"
	}
	return m.tierOptions[m.tierSelected].Label
}

func (m *ChatModel) tierSelectorHint() string {
	return "↑↓ choose · enter · esc"
}

func (m *ChatModel) usesAdapterEffortDefault() bool {
	choice := m.selectedEffort()
	return m.effortDefaultSource == "albedo" && (choice == "default" || choice == "inherit" && !modelpicker.ProfileEffort(m.effortProfile))
}
