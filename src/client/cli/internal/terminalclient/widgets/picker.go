package widgets

import (
	"slices"
	"strings"

	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/terminalui/pickersearch"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type PickerItem struct {
	ID     string
	Label  string
	Detail string
	// Search is more text the row matches, beyond its label, detail and id.
	Search []string
	// Note is what a detail pane says about the item, where a list has one.
	Note string
}

type PickerSelectMsg struct {
	ID string
}

type PickerCancelMsg struct{}

type PickerModel struct {
	// Text is the part of the search that matches items; all of it when nil.
	Text func(search string) string
	// Found keeps rows another search matched, by id, with the text it matched.
	Found       map[string]string
	Title       string
	Items       []PickerItem
	Filtered    []PickerItem
	SearchInput textinput.Model
	Cursor      int
	Width       int
	Height      int
	WithSearch  bool
}

func NewPickerModel(title string, items []PickerItem, withSearch bool, initialSelection string) PickerModel {
	ti := chrome.NewTextInput()
	ti.Placeholder = ""
	ti.Focus()
	ti.Prompt = ""

	m := PickerModel{
		Title:       title,
		Items:       items,
		WithSearch:  withSearch,
		SearchInput: ti,
	}
	m.ApplyFilter()

	if initialSelection != "" {
		if i := slices.IndexFunc(m.Filtered, func(it PickerItem) bool { return it.ID == initialSelection }); i >= 0 {
			m.Cursor = i
		}
	}

	return m
}

// Highlighted returns the item under the cursor.
func (m *PickerModel) Highlighted() (PickerItem, bool) {
	if m.Cursor >= 0 && m.Cursor < len(m.Filtered) {
		return m.Filtered[m.Cursor], true
	}
	return PickerItem{}, false
}

func (m *PickerModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
	m.SearchInput.SetWidth(max(1, width-8))
}

// ApplyFilter keeps the items whose label, detail, id and search fields
// match every word of the search, and those in Found, in the order they were
// listed.
func (m *PickerModel) ApplyFilter() {
	item, ok := m.Highlighted()
	old := ""
	if ok {
		old = item.ID
	}
	search := m.SearchInput.Value()
	if m.Text != nil {
		search = m.Text(search)
	}
	words := pickersearch.Words(search)
	m.Filtered = nil
	for _, item := range m.Items {
		_, matched := m.Found[item.ID]
		if !matched {
			_, _, matched = pickersearch.Match(words, append([]string{item.Label, item.Detail, item.Note, item.ID}, item.Search...)...)
		}
		if matched {
			m.Filtered = append(m.Filtered, item)
		}
	}
	m.Cursor = max(0, slices.IndexFunc(m.Filtered, func(item PickerItem) bool { return item.ID == old }))
}

// selectableRows is a bottom-anchored list window with the selected row on
// the selection surface.
func selectableRows(lines []string, selected, height, limit, width int) string {
	if height <= 0 {
		height = 24
	}
	if limit <= 0 {
		limit = height
	}
	available := max(1, min(limit, height-8))
	first := min(max(0, selected-available+1), max(0, len(lines)-available))
	if len(lines) == 0 {
		return chrome.DefaultStyles.Faint.Render("no matches")
	}
	var b strings.Builder
	bar := chrome.SelectBar() + " "
	for i := first; i < min(len(lines), first+available); i++ {
		lead := "  "
		if i == selected {
			lead = bar
		}
		line := lead + lines[i]
		if width > 0 {
			line = ansi.Truncate(line, width, "…")
		}
		if i == selected {
			line = chrome.SelectedLine(line, width)
		}
		if i > first {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	return b.String()
}

func pickerRow(item PickerItem) string {
	line := item.Label
	if item.Detail != "" {
		line += chrome.DefaultStyles.Faint.Render("  " + item.Detail)
	}
	return line
}

func (m *PickerModel) Init() tea.Cmd {
	if m.WithSearch {
		return textinput.Blink
	}
	return nil
}

func (m *PickerModel) Update(msg tea.Msg) (PickerModel, tea.Cmd) {
	var cmd tea.Cmd

	if key, ok := msg.(tea.KeyPressMsg); ok {
		switch key.String() {
		case "esc", "ctrl+c", "ctrl+d":
			return *m, func() tea.Msg { return PickerCancelMsg{} }
		case "enter":
			if item, ok := m.Highlighted(); ok {
				return *m, func() tea.Msg { return PickerSelectMsg{ID: item.ID} }
			}
			return *m, nil
		case "up", "ctrl+p":
			if m.Cursor > 0 {
				m.Cursor--
			}
			return *m, nil
		case "down", "ctrl+n":
			if m.Cursor < len(m.Filtered)-1 {
				m.Cursor++
			}
			return *m, nil
		}
	}

	if m.WithSearch {
		var tiCmd tea.Cmd
		m.SearchInput, tiCmd = m.SearchInput.Update(msg)
		m.ApplyFilter()
		cmd = tea.Batch(cmd, tiCmd)
	}

	return *m, cmd
}

func (m *PickerModel) View() string {
	return m.ViewWithFooter(chrome.FooterLine)
}

func (m *PickerModel) ViewWithFooter(render chrome.FooterRenderer) string {
	var b strings.Builder
	if m.Title != "" {
		b.WriteString(m.Title)
		b.WriteByte('\n')
	}
	lines := make([]string, len(m.Filtered))
	for i, item := range m.Filtered {
		lines[i] = pickerRow(item)
	}
	b.WriteString(selectableRows(lines, m.Cursor, m.Height, m.Height, m.Width))
	b.WriteByte('\n')
	if m.WithSearch {
		b.WriteString(chrome.PromptLead())
		b.WriteString(m.SearchInput.View())
	}
	b.WriteByte('\n')
	b.WriteString(m.Keys(m.Width, render))
	return b.String()
}

func (m *PickerModel) Keys(width int, render chrome.FooterRenderer) string {
	return render(width, []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "enter", Does: "choose"}, {Key: "esc", Does: "cancel"}}, "", false)
}
