package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/daemon"

	"charm.land/bubbles/v2/cursor"
	tea "charm.land/bubbletea/v2"
)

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
	// The question dock owns keys while open, except the ones that scroll
	// the transcript it asks about.
	if key := msg.String(); m.questions.focused() && key != "pgup" && key != "pgdown" {
		return m.handleQuestionsKey(msg), true
	}
	return m.handleBannerKey(msg)
}

func (m *ChatModel) handleBannerKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	emptyComposer := m.TextArea.Value() == ""
	if m.questions.hasOpen() && m.questions.stowed && msg.String() == "tab" && emptyComposer {
		m.questions.stowed = false
		m.syncLayout()
		return nil, true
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
		if profileEffort(m.effortProfile) {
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

func (m *ChatModel) handleQuestionsKey(msg tea.KeyPressMsg) tea.Cmd {
	action := m.questions.handleKey(msg)
	m.syncLayout()
	switch action {
	case questionSubmit:
		return m.settleQuestionsCmd(false)
	case questionDismiss:
		return m.settleQuestionsCmd(true)
	case questionQuit:
		m.Close()
		return func() tea.Msg { return ChatQuitMsg{} }
	case questionNone:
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
		if entry.Kind == EntryShell && entry.ShellCommand != nil && entry.ShellCommand.Status == "running" {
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
		if m.questions.hasOpen() {
			m.questions.stowed = false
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
	// A motion outside a drag moves nothing, so it skips measuring the
	// composer, which walks every row of a long draft (albedo-suite).
	if _, ok := msg.(tea.MouseMotionMsg); ok && !m.composerDragging && m.dragAnchor == nil {
		return nil
	}
	layout := m.chatLayout()
	firstRow := layout.transcriptTop
	mouse := msg.Mouse()
	point := func() Point {
		screen := max(0, min(m.Viewport.Height()-1, mouse.Y-firstRow))
		return Point{Row: m.scrollOffset + screen, Col: max(0, min(m.Viewport.Width(), mouse.X))}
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

func (m *ChatModel) handleMouseRelease(mouse tea.Mouse, layout chatLayout, point func() Point) tea.Cmd {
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
	sel := Selection{Anchor: *m.dragAnchor, Head: m.dragHead, Gutter: m.Renderer.railWidth()}
	isCtrl := m.dragCtrl || mouse.Mod.Contains(tea.ModCtrl) || mouse.Mod.Contains(tea.ModSuper)
	m.dragAnchor, m.dragDir, m.dragCtrl = nil, 0, false
	if isCtrl {
		return m.openFileAt(sel.Head.Row, sel.Head.Col)
	}
	if sel.IsEmpty() {
		return m.actAtCol(sel.Head.Row, sel.Head.Col)
	}
	if text := SelectedText(m.frameLines, sel); text != "" {
		return m.copied(text)
	}
	return nil
}

func (m *ChatModel) handleMouseClick(msg tea.MouseClickMsg, mouse tea.Mouse, layout chatLayout, firstRow int, point func() Point) tea.Cmd {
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
		matches := m.CommandMenu.Matches(m.TextArea.Value(), m.composerCursor())
		start, end := m.CommandMenu.window(len(matches))
		if i := start + y - layout.editorHeight; i >= start && i < end {
			m.CommandMenu.Selected = i
		}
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

func (m *ChatModel) handleMouseWheel(msg tea.MouseWheelMsg, mouse tea.Mouse, layout chatLayout, point func() Point) {
	dir := wheelDirection(msg.Button)
	if len(m.effortOptions) == 0 && m.frame != nil {
		matches := m.CommandMenu.Matches(m.TextArea.Value(), m.composerCursor())
		start, end := m.CommandMenu.window(len(matches))
		y := mouse.Y - layout.menuTop
		if y >= 0 && y < end-start {
			switch dir {
			case 1:
				m.CommandMenu.Selected = min(len(matches)-1, m.CommandMenu.Selected+1)
			case -1:
				m.CommandMenu.Selected = max(0, m.CommandMenu.Selected-1)
			}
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
	if dir != 0 {
		m.scrollBy(3 * dir)
	}
	if m.dragAnchor != nil {
		m.dragHead = point()
	}
}

func (m *ChatModel) handlePasteMsg(msg tea.PasteMsg) (tea.Cmd, bool) {
	if m.questions.focused() {
		m.questions.paste(msg.Content)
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
		"/plugins", "/tree", "/fork", "/btw", "/quota", "/usage", "/context", "/t", "/thinking", "/v", "/verbose",
		"/status", "/login", "/accounts", "/mouse", "/skills", "/instructions", "/mcp", "/cd", "/effort", "/compact", "/kernel", "/reload",
		"/work", "/paperclips", "/webhooks", "/discord", "/config", "/settings":
		return true
	}
	// Text after a command that declares no arguments is a prompt that
	// happens to start with the command's name.
	return slices.ContainsFunc(m.CommandMenu.Catalog, func(cmd daemon.SessionCommand) bool {
		return cmd.Name == token && (!typed || len(cmd.Arguments) > 0)
	})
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
			m.terms, m.termsHeld = messageTerms(*terms), input
			return
		}
	}
	m.submitPrompt(input, cmds)
}

// termsKey answers the terms box: enter sends the held message and records
// the warning as seen, esc puts the message back in the composer.
func (m *ChatModel) termsKey(msg tea.KeyPressMsg) tea.Cmd {
	proceed, closed := m.terms.key(msg)
	if !closed {
		return nil
	}
	id, held := m.terms.terms.ID, m.termsHeld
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
	commandIndex := slices.IndexFunc(m.CommandMenu.Catalog, func(command daemon.SessionCommand) bool {
		return command.Name == name && command.Delivery == "input"
	})
	if commandIndex >= 0 {
		m.submitInputCommand(m.CommandMenu.Catalog[commandIndex], input, trimmed, args, cmds)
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
	"/extensions":   ChatOpenExtensionPickerMsg{},
	"/plugins":      ChatOpenExtensionPickerMsg{},
	"/tree":         ChatOpenTreePickerMsg{},
	"/fork":         ChatOpenForkPickerMsg{},
	"/quota":        ChatOpenQuotaMsg{},
	"/usage":        ChatOpenUsageMsg{},
	"/context":      ChatOpenContextInspectorMsg{},
	"/ttl":          ChatOpenPageMsg{Command: "/ttl"},
	"/requests":     ChatOpenPageMsg{Command: "/requests"},
	"/webhooks":     ChatOpenWebhooksPageMsg{},
	"/discord":      ChatOpenDiscordPageMsg{},
	"/settings":     openSettingsMsg{},
	"/config":       ChatOpenConfigPageMsg{},
	"/skills":       ChatOpenCapabilityPageMsg{Kind: "skills"},
	"/instructions": ChatOpenCapabilityPageMsg{Kind: "instructions"},
	"/mcp":          ChatOpenCapabilityPageMsg{Kind: "mcp"},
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
	m.appendSettledEntry(HistoryEntry{Kind: EntryNote, Text: statusText})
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
		for _, cmd := range m.CommandMenu.Catalog {
			if cmd.Name == trimmed && cmd.Page != nil && *cmd.Page {
				emit(ChatOpenPageMsg{Command: trimmed})
				return
			}
		}
		cmdName, cmdArgs, _ := strings.Cut(trimmed, " ")
		emit(ChatExecuteCommandMsg{Name: cmdName, Args: cmdArgs})
	}
}

func (m *ChatModel) vimComposerEdited(before vimSnapshot) {
	if before.text == m.TextArea.Value() {
		return
	}
	if m.vim.normal {
		m.vimRemember(before)
	} else if m.vim.insert == nil {
		m.vim.insert = &before
	}
}

func (m *ChatModel) vimSubmitted() {
	m.vim.undo, m.vim.redo, m.vim.insert = nil, nil, nil
	m.vim.resetInput()
	// Attachment numbers are reused after submission, so the register expires.
	m.vim.register, m.vim.linewise = "", false
}

// trackComposerEdit captures the pre-edit cursor only at a mutation boundary.
func (m *ChatModel) trackComposerEdit() func() {
	before := m.vimSnapshot()
	return func() { m.vimComposerEdited(before) }
}
