package tui

import (
	"strings"

	"albedo/cli/internal/terminalclient/chrome"

	tea "charm.land/bubbletea/v2"
)

type vimSnapshot struct {
	text string
	pos  int
}
type vimState struct {
	normal        bool
	count         int
	operatorCount int
	pending       string
	undo, redo    []vimSnapshot
	insert        *vimSnapshot
	register      string
	linewise      bool
	argument      *vimInput
	lastFind      string
	lastChar      rune
}

func (m *ChatModel) vimMode() string {
	if m.vim.normal {
		return "NORMAL"
	}
	return "INSERT"
}

func (m *ChatModel) vimSnapshot() vimSnapshot {
	text := m.TextArea.Value()
	lines := strings.Split(text, "\n")
	pos := m.TextArea.Column()
	for _, line := range lines[:m.TextArea.Line()] {
		pos += len([]rune(line)) + 1
	}
	return vimSnapshot{text, pos}
}

func (m *ChatModel) vimPosition(pos int) {
	text := []rune(m.TextArea.Value())
	pos = max(0, min(pos, len(text)))
	row, col := 0, 0
	for _, r := range text[:pos] {
		if r == '\n' {
			row++
			col = 0
		} else {
			col++
		}
	}
	m.TextArea.MoveToBegin()
	// CursorDown steps wrapped display rows and can stall on wide runes; from
	// a line's end the cursor is on its last wrapped row, where it always
	// reaches the next logical line.
	for m.TextArea.Line() < row {
		m.TextArea.CursorEnd()
		m.TextArea.CursorDown()
	}
	m.TextArea.SetCursorColumn(col)
}

func (m *ChatModel) vimClamp() {
	s := m.vimSnapshot()
	start, end := vimBounds([]rune(s.text), s.pos)
	m.vimPosition(min(s.pos, max(start, end-1)))
}

func vimBounds(text []rune, pos int) (int, int) {
	start, end := pos, pos
	for start > 0 && text[start-1] != '\n' {
		start--
	}
	for end < len(text) && text[end] != '\n' {
		end++
	}
	return start, end
}

func (m *ChatModel) vimBeginInsert(before vimSnapshot) {
	m.vim.normal = false
	m.vim.insert = &before
}

func (m *ChatModel) vimEndInsert() {
	if m.vim.insert != nil {
		m.vimRemember(*m.vim.insert)
		m.vim.insert = nil
	}
	m.vim.normal = true
	m.TextArea.SetCursorColumn(max(0, m.TextArea.Column()-1))
	m.vimClamp()
}

type vimInput struct {
	key      string
	count    int
	rawCount int
	explicit bool
	operator string
}

func (v *vimState) resetInput() {
	v.pending, v.count, v.operatorCount = "", 0, 0
	v.argument = nil
}

func (v *vimState) accumulateCount(key string) bool {
	if len(key) != 1 || key[0] < '0' || key[0] > '9' || (key == "0" && v.count == 0) {
		return false
	}
	v.count = min(999, v.count*10+int(key[0]-'0'))
	return true
}

func (v *vimState) takeInput(key string) vimInput {
	input := vimInput{key: key, count: max(1, v.count), rawCount: v.count, explicit: v.count > 0 || v.operatorCount > 0, operator: v.pending}
	if input.operator != "" {
		input.count = min(999, input.count*max(1, v.operatorCount))
	}
	v.resetInput()
	return input
}

var vimPassthroughKeys = map[string]bool{
	"enter": true, "shift+enter": true, "left": true, "right": true,
	"up": true, "down": true, "pgup": true, "pgdown": true,
}

func (m *ChatModel) handleVim(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	key := msg.String()
	if !m.vim.normal {
		return nil, m.vimInsertKey(key)
	}
	if len(m.CommandMenu.Matches(m.TextArea.Value(), m.composerCursor())) > 0 {
		return nil, false
	}
	m.vimClamp()
	defer func() {
		if m.vim.normal {
			m.vimClamp()
		}
	}()
	if key == "ctrl+r" {
		count := max(1, m.vim.count)
		m.vim.resetInput()
		m.vimHistory(count, true)
		return nil, true
	}
	if key == "esc" {
		unfinished := m.vim.count != 0 || m.vim.operatorCount != 0 || m.vim.pending != "" || m.vim.argument != nil
		m.vim.resetInput()
		return nil, unfinished
	}
	if msg.Mod & ^tea.ModShift != 0 || vimPassthroughKeys[key] {
		m.vim.resetInput()
		return nil, false
	}
	if m.vim.argument != nil {
		input := *m.vim.argument
		m.vim.argument = nil
		if len([]rune(msg.Text)) == 1 {
			key = msg.Text
		}
		return m.vimArgument(input, key), true
	}
	return m.vimNormalKey(msg, key), true
}

// vimInsertKey reports whether INSERT takes key: esc leaves it, unless the
// command menu is open and esc is the menu's.
func (m *ChatModel) vimInsertKey(key string) bool {
	if key != "esc" || len(m.CommandMenu.Matches(m.TextArea.Value(), m.composerCursor())) > 0 {
		return false
	}
	m.vimEndInsert()
	return true
}

// vimNormalKey runs a NORMAL key once control keys are handled: a count, an
// operator or argument awaited, a command or a motion.
func (m *ChatModel) vimNormalKey(msg tea.KeyPressMsg, key string) tea.Cmd {
	if m.vim.accumulateCount(key) {
		return nil
	}
	input := m.vim.takeInput(key)
	if cmd, handled := m.vimAwaitArgument(input); handled {
		return cmd
	}
	if cmd, handled := m.vimPending(input); handled {
		return cmd
	}
	before := m.vimSnapshot()
	if command, ok := vimCommands[key]; ok {
		return command(m, input, before, msg)
	}
	count := input.count
	if motion := vimMotions[key]; motion.absolute && !input.explicit {
		count = 0
	}
	if target, ok := vimMotion([]rune(before.text), before.pos, key, count); ok {
		m.vimPosition(target)
	}
	return nil
}

func (m *ChatModel) vimPending(input vimInput) (tea.Cmd, bool) {
	pending := input.operator
	if pending == "" {
		return nil, false
	}
	if pending == "g" {
		if input.key == "g" {
			m.vimPosition(vimLineTarget([]rune(m.TextArea.Value()), "gg", input.count))
		}
		return nil, true
	}
	if len(pending) == 2 {
		if input.key != "g" {
			return nil, true
		}
		input.operator, input.key = pending[:1], "gg"
	}
	if input.key == "g" {
		m.vim.pending = input.operator + "g"
		if input.explicit {
			m.vim.operatorCount = input.count
		}
		return nil, true
	}
	before := m.vimSnapshot()
	if span, ok := vimOperatorRange([]rune(before.text), before.pos, input); ok {
		return m.vimApplyOperator(input.operator, span, before), true
	}
	return nil, true
}

// modeHints lead the composer's keys with the vim mode and the key that
// leaves it (albedo-suite): NORMAL in the theme's cyan, INSERT in its green.
func (m *ChatModel) modeHints() []chrome.Hint {
	toggle, style := chrome.Hint{Key: "i", Does: "type", Lead: true}, chrome.DefaultStyles.You
	if !m.vim.normal {
		toggle, style = chrome.Hint{Key: "esc", Does: "normal", Lead: true}, chrome.DefaultStyles.Success
	}
	return []chrome.Hint{{Does: style.Bold(true).Render(m.vimMode()), Lead: true}, toggle}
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
