package tui

import (
	"cmp"
	"fmt"
	"image"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/presentation"
	"albedo/cli/internal/terminalui"

	"albedo/cli/internal/tui/chrome"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// ── logo ───────────────────────────────────────────────────────────────────

// A four-point sparkle with a small companion star, drawn with half blocks so
// each pixel is roughly square.
var svLogoPixels = []string{
	"........#...............",
	"........#...........#...",
	".......###..........#...",
	".......###........#####.",
	"......#####.........#...",
	".....#######........#...",
	"...###########..........",
	"#################.......",
	"...###########..........",
	".....#######............",
	"......#####.............",
	".......###.........#....",
	".......###..............",
	"........#...............",
	"........#...............",
	"........................",
}

func svLogo() []string {
	rows := len(svLogoPixels) / 2
	width := len(svLogoPixels[0])
	lines := make([]string, rows)
	for r := range rows {
		var b strings.Builder
		for c := range width {
			top := svLogoPixels[2*r][c] == '#'
			bottom := svLogoPixels[2*r+1][c] == '#'
			ch := " "
			switch {
			case top && bottom:
				ch = "█"
			case top:
				ch = "▀"
			case bottom:
				ch = "▄"
			}
			// Diagonal sweep so the gradient reads as light glancing off the mark.
			if ch != " " {
				t := (float64(c)/float64(width) + float64(r)/float64(rows)) / 2
				ch = chrome.BrandInk(t).Render(ch)
			}
			b.WriteString(ch)
		}
		lines[r] = b.String()
	}
	return lines
}

// ── helpers ────────────────────────────────────────────────────────────────

func svCompactAge(ts *int64, now time.Time) string {
	if ts == nil {
		return "—"
	}
	d := now.Sub(time.Unix(*ts, 0))
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d < 60*24*time.Hour:
		return fmt.Sprintf("%dw", int(d.Hours()/24/7))
	}
	return fmt.Sprintf("%dmo", int(d.Hours()/24/30))
}

type svColumns struct {
	title, model, workspace, cost, age int
}

func svLayout(width int) svColumns {
	// Row: bar(1) icon(2) space(1) title … model … workspace … cost … age, two-space gaps.
	cols := svColumns{}
	rest := width - 4
	if width >= 32 {
		cols.age = 4
		rest -= cols.age + 2
	}
	if width >= 40 {
		cols.cost = 8
		rest -= cols.cost + 2
	}
	if width >= 48 {
		cols.model = min(20, max(12, width/5))
		rest -= cols.model + 2
	}
	if width >= 90 {
		cols.workspace = min(18, max(10, width/8))
		rest -= cols.workspace + 2
	}
	cols.title = max(1, rest-1)
	return cols
}

// svSep divides the columns.
func svSep() string { return chrome.DefaultStyles.Decor.Render(" │ ") }

// ── view ───────────────────────────────────────────────────────────────────

// Page shows the grouped session list beside its preview when there is room,
// and the list alone on narrow terminals.
func (m *SessionViewer) Page() terminalui.Page {
	return m.PageWithFooter(chrome.FooterLine)
}

func (m *SessionViewer) PageWithFooter(render chrome.FooterRenderer) terminalui.Page {
	m.ensure()
	width := cmp.Or(m.Width, 80)
	now := m.clock()
	filter := chrome.PromptLead() + m.SearchInput.View()
	if chips := m.filterChips(); chips != "" {
		filter += "\n" + chips
	}
	return terminalui.Page{
		Title:        chrome.Located(m.brandName(), sessionText(m.workspacePlace())),
		Meta:         m.totalCost(),
		Filter:       filter,
		List:         func(w, h int) []string { return m.column(w, h, now) },
		Detail:       func(w, h int) []string { return m.preview(w, h, now) },
		DetailWidth:  halfPane,
		FilterBounds: &m.filterBounds,
		ListBounds:   &m.listBounds,
		DetailBounds: &m.detailBounds,
		Footer:       m.footer(render, width, now),
	}
}

// totalCost is the title rule's right end: what every stored session cost,
// marked as a lower bound when some sessions could not be priced.
func (m *SessionViewer) totalCost() string {
	if m.TotalCost == nil {
		return ""
	}
	cost, known := estimatedCost(&m.TotalCost.USD, false)
	if !known {
		return ""
	}
	if m.TotalCost.Partial {
		cost = "≥" + cost
	}
	return chrome.DefaultStyles.Faint.Render("total ") + chrome.DefaultStyles.Muted.Render(cost)
}

type chipSpan struct {
	token      string
	start, end int
}

// filterChips is the active listing filter below the search line.
func (m *SessionViewer) filterChips() string {
	m.chipSpans = m.chipSpans[:0]
	if m.ArchiveView || len(m.Filter) == 0 {
		return ""
	}
	chips := make([]string, len(m.Filter))
	// The first label lines up with search text after the prompt.
	x := chrome.PromptMarkWidth - 1
	used := x
	for i, chip := range m.Filter {
		chips[i] = chrome.Chip(chip.Token, chip.Typed)
		used += ansi.StringWidth(chips[i])
	}
	gap := 1
	if used+2*(len(chips)-1) <= cmp.Or(m.Width, 80) {
		gap = 2
	}
	for i, chip := range m.Filter {
		end := x + ansi.StringWidth(chips[i])
		m.chipSpans = append(m.chipSpans, chipSpan{chip.Token, x, end})
		x = end + gap
	}
	return strings.Repeat(" ", chrome.PromptMarkWidth-1) + strings.Join(chips, strings.Repeat(" ", gap))
}

// filterChipAt returns the token under a visible chip cell. Gaps and the
// truncation marker have no action.
func (m *SessionViewer) filterChipAt(x, y int) string {
	if m.ArchiveView || !m.canShowFilterPopup() || !image.Pt(x, y).In(m.filterBounds) || y != m.filterBounds.Min.Y+1 || len(m.chipSpans) == 0 {
		return ""
	}
	width := m.filterBounds.Dx()
	if x == width-1 && m.chipSpans[len(m.chipSpans)-1].end > width {
		return ""
	}
	for _, span := range m.chipSpans {
		if x >= span.start && x < span.end {
			return span.token
		}
	}
	return ""
}

// filterOverlay composites the filter menu or typeahead over the rendered page.
func (m *SessionViewer) filterOverlay(base string) string {
	m.suggestionBounds = image.Rectangle{}
	if m.ArchiveView {
		return base
	}
	if m.filterMenu {
		return m.floatPopup(base, daemon.SessionFilterOptions(), 0, true)
	}
	if start, _, items := m.suggestions(); len(items) > 0 {
		return m.floatPopup(base, items, start, false)
	}
	return base
}

func (m *SessionViewer) canShowFilterPopup() bool {
	return cmp.Or(m.Width, 80) >= 18 && cmp.Or(m.Height, 24)-m.filterBounds.Max.Y >= 3
}

func (m *SessionViewer) floatPopup(base string, items []daemon.FilterSuggestion, start int, menu bool) string {
	width, height := cmp.Or(m.Width, 80), cmp.Or(m.Height, 24)
	y := m.filterBounds.Max.Y
	if len(items) == 0 || !m.canShowFilterPopup() {
		return base
	}
	maxTok, maxDesc := 0, 0
	for _, item := range items {
		maxTok = max(maxTok, ansi.StringWidth(item.Token))
		maxDesc = max(maxDesc, ansi.StringWidth(item.Description))
	}
	capacity := min(len(items), height-y-2)
	selected := max(0, min(m.suggestIdx, len(items)-1))
	first := min(max(0, selected-capacity/2), len(items)-capacity)
	visible := items[first : first+capacity]
	selected -= first
	hintText := "tab"
	if menu {
		hintText = "space"
	}
	inset, columnGap := chrome.MenuSpacing(width)
	inner := min(width-4-2*inset, maxTok+columnGap+maxDesc+len(hintText)+6)
	rows := make([]string, len(visible))
	for i, item := range visible {
		token := item.Token
		if menu && slices.ContainsFunc(m.Filter, func(chip daemon.FilterChip) bool {
			return chip.Token == item.Token
		}) {
			token = chrome.DefaultStyles.Prompt.Bold(true).Render(item.Token)
		}
		pad := strings.Repeat(" ", maxTok-ansi.StringWidth(item.Token)+columnGap)
		row := token + pad + chrome.DefaultStyles.Faint.Render(item.Description)
		if i == selected {
			hint := ""
			maxLabel := max(1, inner-4)
			if inner >= 22 {
				hint = chrome.DefaultStyles.Faint.Render(hintText) + " "
				maxLabel = max(1, inner-4-ansi.StringWidth(hint))
			}
			label := ansi.Truncate(row, maxLabel, "…")
			gap := strings.Repeat(" ", max(1, inner-2-ansi.StringWidth(label)-ansi.StringWidth(hint)))
			rows[i] = chrome.SelectedLine(chrome.SelectBar()+" "+label+gap+hint, inner)
		} else {
			text := "  " + ansi.Truncate(row, max(1, inner-4), "…")
			if padRight := inner - ansi.StringWidth(text); padRight > 0 {
				text += strings.Repeat(" ", padRight)
			}
			rows[i] = text
		}
	}
	popup := chrome.PopoverStyle().Padding(0, inset).Render(strings.Join(rows, "\n"))
	xOff := 0
	if runes := []rune(m.SearchInput.Value()); start > 0 && start <= len(runes) {
		xOff = ansi.StringWidth(string(runes[:start]))
	}
	x := max(1, min(ansi.StringWidth(chrome.PromptLead())+xOff, width-lipgloss.Width(popup)-1))
	m.suggestionBounds = image.Rect(x+1, y+1, x+1+inner+2*inset, y+1+len(visible))
	m.suggestionFirst = first
	return lipgloss.NewCompositor(
		lipgloss.NewLayer(base),
		lipgloss.NewLayer(popup).X(x).Y(y).Z(1),
	).Render()
}

// brandName is the title's brand: the archive says so.
func (m *SessionViewer) brandName() string {
	if m.ArchiveView {
		return "albedo  archive"
	}
	return "albedo"
}

// footer is the keys and the status, or the question while one is asked.
func (m *SessionViewer) footer(render chrome.FooterRenderer, width int, now time.Time) string {
	if m.confirm.Asking() {
		return m.confirm.RenderFooter(render, width, "")
	}
	status, urgent := m.footerStatus(now)
	return render(width, m.hints(), status, urgent)
}

func (m *SessionViewer) footerStatus(now time.Time) (string, bool) {
	status, urgent := m.counts(now), false
	switch {
	case m.notice != "":
		status, urgent = chrome.DefaultStyles.Error.Render(m.notice), true
	case m.Loading:
		status = chrome.DefaultStyles.Faint.Render("loading…")
	}
	return status, urgent
}

func (m *SessionViewer) rowActions() []chrome.Hint {
	actions := []chrome.Hint{{Key: "ctrl+r", Does: "rename"}}
	item, _ := m.Highlighted()
	if !m.ArchiveView {
		label := "pin"
		if session, ok := m.session(item.ID); ok && session.Pinned {
			label = "unpin"
		}
		actions = append(actions, chrome.Hint{Key: "ctrl+s", Does: label})
	}
	label := "archive"
	if m.archivedIDs[item.ID] {
		label = "restore"
	}
	actions = append(actions, chrome.Hint{Key: "ctrl+a", Does: label})
	if m.ArchiveView {
		actions = append(actions, chrome.Hint{Key: "ctrl+d", Does: "delete"})
	}
	return actions
}

// hints are the keys for the list, the archive, or a rename in progress.
func (m *SessionViewer) hints() []chrome.Hint {
	switch {
	case m.rename.Active():
		return append(chrome.RenameHints(), chrome.Hint{Does: "blank restores title"})
	case m.ArchiveView:
		if _, ok := m.Highlighted(); !ok {
			return []chrome.Hint{{Key: "esc", Does: "back"}}
		}
		return slices.Concat([]chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "enter", Does: "open"}}, m.rowActions(), []chrome.Hint{{Key: "esc", Does: "back"}})
	}
	esc := "quit"
	if m.HasActive {
		esc = "back"
	}
	if m.filterMenu {
		return []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "space", Does: "toggle"}, {Key: "enter", Does: "apply"}, {Key: "esc", Does: "close"}}
	}
	if item, ok := m.Highlighted(); !ok || m.section[item.ID] == secAction {
		return []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "enter", Does: "open"}, {Key: "ctrl+t", Does: "filters"}, {Key: "tab", Does: "groups"}, {Key: "ctrl+f", Does: "folders"}, {Key: "esc", Does: esc}}
	}
	return slices.Concat([]chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "enter", Does: "open"}, {Key: "ctrl+t", Does: "filters"}}, m.rowActions(), []chrome.Hint{{Key: "tab", Does: "groups"}, {Key: "ctrl+f", Does: "folders"}, {Key: "esc", Does: esc}})
}

// counts is how many sessions the list holds, and how many of them today.
func (m *SessionViewer) counts(now time.Time) string {
	count, today := len(m.order), 0
	if m.ArchiveView {
		count = len(m.archivedIDs)
	} else {
		for _, s := range m.order {
			if dateSection(s, now) == secToday {
				today++
			}
		}
	}
	out := chrome.DefaultStyles.Faint.Render(counted(count, "session"))
	if today > 0 {
		out += chrome.DefaultStyles.Decor.Render(" · ") + chrome.DefaultStyles.Success.Render(fmt.Sprintf("%d today", today))
	}
	return out
}

// column renders items with section headings at exactly width × height,
// scrolled to keep the cursor visible.
func (m *SessionViewer) column(width, height int, now time.Time) []string {
	rows := m.measureListRows(height)
	if len(m.Filtered) == 0 {
		message := "   No matching sessions"
		switch {
		case m.ArchiveView && m.SearchInput.Value() == "":
			message = "   No archived sessions yet"
		case m.Loading:
			message = "   loading sessions…"
		}
		return scrollWindow([]string{chrome.DefaultStyles.Faint.Render(message)}, -1, width, height)
	}

	out := make([]string, height)
	cols := svLayout(width)
	for i, row := range rows {
		var line string
		switch {
		case row.id != "":
			item := m.Filtered[row.index]
			session, _ := m.session(row.id)
			line = m.row(item, session, row.section, row.index == m.Cursor, width, cols, now)
		case row.overflow:
			line = chrome.DefaultStyles.Faint.Render("   ···")
		case row.section != secAction:
			line = chrome.SectionRule(sectionTitles[row.section], m.sectionCounts[row.section], width)
		}
		out[i] = chrome.Fit(line, width)
	}
	return out
}

// Keep the painted ID so a refresh between drawing and clicking cannot
// turn the same screen row into an action on another session.
type sessionListRow struct {
	id             string
	index, section int
	overflow       bool
}

func (m *SessionViewer) measureListRows(height int) []sessionListRow {
	m.visibleRows = slices.Grow(m.visibleRows[:0], height)[:height]
	clear(m.visibleRows)
	if len(m.Filtered) == 0 {
		return m.visibleRows
	}
	selectedAt, total := m.listRowExtent(height)
	start := m.listWindowStart(total, selectedAt, height)
	m.windowStart = start
	end := min(total, start+height)
	// Overflow markers replace edge rows rather than adding to the window.
	first, last := start, end
	if total > height && height >= 3 {
		if start > 0 {
			m.visibleRows[0].overflow = true
			first++
		}
		if end < total {
			m.visibleRows[height-1].overflow = true
			last--
		}
	}

	position := 0
	for _, group := range m.groups {
		if group.section != secAction {
			if position > 0 && height >= 10 {
				position++
			}
			if position >= first && position < last {
				m.visibleRows[position-start].section = group.section
			}
			position++
		}
		for offset := max(0, first-position); offset < min(group.count, last-position); offset++ {
			index := group.first + offset
			m.visibleRows[position+offset-start] = sessionListRow{id: m.Filtered[index].ID, index: index, section: group.section}
		}
		position += group.count
	}
	return m.visibleRows
}

func (m *SessionViewer) listRowExtent(height int) (selectedAt, total int) {
	selectedAt = -1
	for _, group := range m.groups {
		if group.section != secAction {
			if total > 0 && height >= 10 {
				total++
			}
			total++
		}
		if m.Cursor >= group.first && m.Cursor < group.first+group.count {
			selectedAt = total + m.Cursor - group.first
		}
		total += group.count
	}
	return selectedAt, total
}

func (m *SessionViewer) listWindowStart(total, selectedAt, height int) int {
	if total <= height {
		return 0
	}
	start := min(max(0, selectedAt-height/2), total-height)
	// Keep the row under the pointer between the two presses of a
	// double-click. A refresh may have moved it outside the old window.
	prior := min(m.windowStart, total-height)
	if m.clickedID != "" && m.Filtered[m.Cursor].ID == m.clickedID && selectedAt >= prior && selectedAt < prior+height &&
		(height < 3 || (prior == 0 || selectedAt > prior) && (prior+height == total || selectedAt < prior+height-1)) {
		return prior
	}
	return start
}

// scrollWindow shows exactly width × height of lines, centred on selectedAt
// when they overflow, with ··· where lines were cut off.
func scrollWindow(all []string, selectedAt, width, height int) []string {
	return drawWindow(len(all), func(i int) string { return all[i] }, selectedAt, width, height)
}

// drawWindow is scrollWindow over n lines that line draws on demand, so a
// long list draws only the lines that show.
func drawWindow(n int, line func(int) string, selectedAt, width, height int) []string {
	return drawFrom(n, line, windowStart(n, selectedAt, height), width, height)
}

// windowStart is the first of n lines a window of height shows, centred on
// selectedAt.
func windowStart(n, selectedAt, height int) int {
	if n <= height {
		return 0
	}
	return min(max(0, selectedAt-height/2), n-height)
}

// drawFrom draws the window of n lines that starts at start.
func drawFrom(n int, line func(int) string, start, width, height int) []string {
	cut := n > height && height >= 3
	out := make([]string, height)
	for i := range out {
		switch at := start + i; {
		case cut && (i == 0 && start > 0 || i == height-1 && at < n-1):
			out[i] = chrome.Fit(chrome.DefaultStyles.Faint.Render("   ···"), width)
		case at < n:
			out[i] = chrome.Fit(line(at), width)
		default:
			out[i] = strings.Repeat(" ", width)
		}
	}
	return out
}

func (m *SessionViewer) row(item PickerItem, s daemon.Session, sec int, selected bool, width int, cols svColumns, now time.Time) string {
	// A row being renamed drops the selection surface and takes the prompt's
	// color, so it reads as a place to type rather than a highlight.
	editing := m.rename.ID == item.ID
	selected = selected && !editing
	st := func(style lipgloss.Style) lipgloss.Style {
		if selected {
			return style.Inherit(chrome.DefaultStyles.Selected)
		}
		return style
	}
	bar := " "
	titleStyle := lipgloss.NewStyle()
	if selected {
		bar = st(chrome.DefaultStyles.Agent).Render(chrome.Icon.Selection)
		titleStyle = chrome.DefaultStyles.Bold
	}
	fill := func(line string) string {
		if pad := width - ansi.StringWidth(line); pad > 0 {
			line += st(lipgloss.NewStyle()).Render(strings.Repeat(" ", pad))
		}
		return line
	}

	if sec == secAction {
		return fill(m.actionRow(item, bar, titleStyle, st, width, cols))
	}

	bar, glyph, iconStyle := sessionRowIcon(s, sec, bar, editing, selected, now)
	title := st(titleStyle).Render(chrome.Cell(item.Label, cols.title, false))
	if editing {
		title = m.rename.View(cols.title)
	}
	line := bar + st(iconStyle).Render(glyph) + st(lipgloss.NewStyle()).Render(" ") + title
	line += m.sessionRowCells(s, selected, cols, now, st)
	return fill(line)
}

func sessionRowIcon(s daemon.Session, sec int, bar string, editing, selected bool, now time.Time) (string, string, lipgloss.Style) {
	switch {
	case editing:
		return chrome.DefaultStyles.Prompt.Render(chrome.Icon.Selection), chrome.Icon.ItemEditing + " ", chrome.DefaultStyles.Prompt
	case selected:
		return bar, chrome.Icon.ItemSelected + " ", chrome.DefaultStyles.Agent
	case sec == secPinned:
		return bar, chrome.Icon.ItemPinned + " ", chrome.DefaultStyles.Agent
	case s.Moved != nil:
		return bar, chrome.Icon.ItemMoved + " ", chrome.DefaultStyles.Faint
	case s.MovePending != nil:
		return bar, chrome.Icon.ItemMoved + " ", chrome.DefaultStyles.Warning
	case warm(s, now):
		return bar, chrome.Icon.ItemActive + " ", chrome.DefaultStyles.Success
	default:
		return bar, chrome.Icon.Item + " ", chrome.DefaultStyles.Faint
	}
}

func (m *SessionViewer) sessionRowCells(s daemon.Session, selected bool, cols svColumns, now time.Time, st func(lipgloss.Style) lipgloss.Style) string {
	gap := st(lipgloss.NewStyle()).Render("  ")
	var out string
	if cols.model > 0 {
		out += gap + rowModelCell(s, selected, cols.model, st)
	}
	if cols.workspace > 0 {
		ws := chrome.DefaultStyles.Muted
		if s.Workspace == m.Workspace {
			ws = chrome.DefaultStyles.Faint
		}
		out += gap + st(ws).Render(chrome.Cell(sessionText(filepath.Base(s.Workspace)), cols.workspace, false))
	}
	if cols.cost > 0 {
		cost, known := estimatedCost(s.SessionCostUSD, true)
		cs := chrome.DefaultStyles.Muted
		if !known {
			cost, cs = "—", chrome.DefaultStyles.Faint
		}
		out += gap + st(cs).Render(chrome.Cell(cost, cols.cost, true))
	}
	if cols.age > 0 {
		as := chrome.DefaultStyles.Faint
		if warm(s, now) {
			as = chrome.DefaultStyles.Success
		}
		out += gap + st(as).Render(chrome.Cell(svCompactAge(s.LastAssistantAt, now), cols.age, true))
	}
	return out
}

func (m *SessionViewer) actionRow(item PickerItem, bar string, titleStyle lipgloss.Style, st func(lipgloss.Style) lipgloss.Style, width int, cols svColumns) string {
	glyph, hint, fg := chrome.Icon.NewSession+" ", "in "+sessionText(filepath.Base(m.Workspace)), chrome.DefaultStyles.You
	switch item.ID {
	case "settings":
		glyph, hint, fg = chrome.Icon.Settings+" ", "connections and preferences", chrome.DefaultStyles.Muted
	case "archive":
		glyph, hint, fg = chrome.Icon.Archive+" ", counted(len(m.archivedIDs), "session"), chrome.DefaultStyles.Muted
	case "login":
		glyph, hint, fg = chrome.Icon.Accounts+" ", "sign-ins", chrome.DefaultStyles.Muted
	}
	title := item.Label
	titleWidth := min(ansi.StringWidth(title), cols.title)
	return bar + st(fg).Render(glyph) + st(lipgloss.NewStyle()).Render(" ") +
		st(titleStyle.Inherit(fg)).Render(chrome.Cell(title, titleWidth, false)) +
		st(chrome.DefaultStyles.Faint).Render(chrome.Cell("  "+hint, max(0, width-4-titleWidth), false))
}

func rowModelCell(s daemon.Session, selected bool, width int, st func(lipgloss.Style) lipgloss.Style) string {
	ms := chrome.DefaultStyles.Muted
	if selected {
		ms = lipgloss.NewStyle()
	}
	model := cmp.Or(sessionText(s.Model), "—")
	switch {
	case s.Moved != nil:
		ms, model = chrome.DefaultStyles.Faint, "↗ "+sessionText(s.Moved.Host)
	case s.MovePending != nil:
		ms, model = chrome.DefaultStyles.Faint, "↗ "+sessionText(s.MovePending.Host)+" · pending"
		if ansi.StringWidth(model) > width {
			model = "↗ pending"
		}
	}
	return st(ms).Render(chrome.Cell(model, width, false))
}

// ── preview ────────────────────────────────────────────────────────────────

// paneBox frames lines into width × height with a one-column side margin.
func paneBox(lines []string, inner, width, height int) []string {
	out := make([]string, 0, height)
	for _, l := range lines[:min(len(lines), height)] {
		out = append(out, " "+chrome.Fit(l, inner)+" ")
	}
	for len(out) < height {
		out = append(out, strings.Repeat(" ", width))
	}
	return out
}

// preview renders the highlighted row's pane at exactly width × height: the
// session's title and metadata over its latest turns, newest at the bottom.
func (m *SessionViewer) preview(width, height int, now time.Time) []string {
	inner := max(1, width-2)
	item, ok := m.Highlighted()
	s, isSession := m.session(item.ID)
	switch {
	case !ok && m.SearchInput.Value() == "":
		return paneBox([]string{"", chrome.DefaultStyles.Muted.Render("Nothing listed here")}, inner, width, height)
	case !ok:
		return paneBox(nil, inner, width, height)
	case !isSession:
		return paneBox(m.actionPreview(item, inner, height), inner, width, height)
	}

	var top []string
	for _, line := range svWrap(sessionTitle(s), inner, 2) {
		top = append(top, chrome.DefaultStyles.Bold.Render(line))
	}
	top = append(top, m.previewMetaLine(s, now))
	switch {
	case s.Moved != nil:
		top = append(top, chrome.DefaultStyles.Muted.Render("moved to "+sessionText(s.Moved.Host))+chrome.DefaultStyles.Faint.Render(" · "+sessionText(s.Moved.Workspace)))
	case s.MovePending != nil:
		top = append(top, chrome.DefaultStyles.Warning.Render("moving to "+sessionText(s.MovePending.Host)+" · checklist pending"), chrome.DefaultStyles.Faint.Render("open it, then enter or /cd reopens the checklist"))
	}
	top = append(top, chrome.DefaultStyles.Decor.Render(strings.Repeat("─", inner)))
	bottom := m.transcript(s, inner, max(0, height-len(top)-1))
	return paneBox(append(top, bottom...), inner, width, height)
}

func (m *SessionViewer) previewMetaLine(s daemon.Session, now time.Time) string {
	var meta []string
	if s.Pinned {
		meta = append(meta, chrome.DefaultStyles.Agent.Render("★ pinned"))
	}
	if s.Model != "" {
		meta = append(meta, chrome.DefaultStyles.Muted.Render(sessionText(s.Model)))
	}
	if s.Workspace != "" {
		meta = append(meta, chrome.DefaultStyles.Muted.Render(sessionText(sessionPlace(s))))
	}
	meta = append(meta, chrome.DefaultStyles.Faint.Render(presentation.AssistantAge(s.LastAssistantAt, now)))
	if preview := m.previews[s.ID]; preview != nil && !preview.loading && !preview.err {
		meta = append(meta, chrome.DefaultStyles.Faint.Render(fmt.Sprintf("%d messages", s.TranscriptCount)))
		switch {
		case preview.olderFailed:
			meta = []string{chrome.DefaultStyles.Warning.Render("Earlier messages unavailable · scroll up to retry")}
		case preview.request != nil:
			meta = []string{chrome.DefaultStyles.Faint.Render("loading earlier messages…")}
		}
	}
	return strings.Join(meta, chrome.DefaultStyles.Decor.Render(" · "))
}

// actionPreview is a centred splash for the New session and Accounts rows.
func (m *SessionViewer) actionPreview(item PickerItem, inner, height int) []string {
	var lines []string
	switch item.ID {
	case "new":
		if logo := svLogo(); height >= len(logo)+6 {
			lines = append(append(lines, ""), logo...)
		}
		lines = append(lines, "", chrome.GradientText(item.Label, true), "",
			chrome.DefaultStyles.Muted.Render("start fresh in ")+lipgloss.NewStyle().Render(sessionText(m.workspacePlace())))
	case "settings":
		lines = []string{"", chrome.DefaultStyles.Bold.Render(item.Label), "", chrome.DefaultStyles.Muted.Render("connections and preferences")}
	case "archive":
		lines = []string{
			"", "", chrome.DefaultStyles.Muted.Bold(true).Render("▤ " + item.Label), "",
			chrome.DefaultStyles.Muted.Render("Sessions kept out of the main list."),
		}
	default:
		lines = []string{
			"", "", chrome.DefaultStyles.Muted.Bold(true).Render("◇ " + item.Label), "",
			chrome.DefaultStyles.Muted.Render(item.Detail),
		}
	}
	for i, l := range lines {
		lines[i] = strings.Repeat(" ", max(0, (inner-ansi.StringWidth(l))/2)) + l
	}
	return lines
}

// transcript is the tail of the session's conversation in at most height lines.
func (m *SessionViewer) transcript(s daemon.Session, width, height int) []string {
	if height <= 0 {
		return nil
	}
	preview := m.previews[s.ID]
	switch {
	case m.Fetch == nil:
		return nil
	case preview == nil || preview.loading:
		return previewNote("loading conversation…")
	case preview.err:
		return previewNote("Could not load this preview.", "Open the session to read its messages.")
	case len(preview.entries) == 0:
		return previewNote("no messages yet")
	}

	if preview.width != width || preview.flags != m.previewFlags {
		m.reflowPreview(preview, s.Workspace, width, height)
	} else if preview.height != height && preview.offset < 0 {
		preview.offset = 0
	}
	preview.height = height
	preview.maxOffset = max(0, len(preview.rows)-height)
	preview.offset = min(preview.offset, preview.maxOffset)
	start := max(0, len(preview.rows)-height-preview.offset)
	return preview.rows[start:min(len(preview.rows), start+height)]
}

func previewNote(lines ...string) []string {
	out := make([]string, 1, len(lines)+1)
	for _, line := range lines {
		out = append(out, chrome.DefaultStyles.Faint.Render(line))
	}
	return out
}

func (m *SessionViewer) reflowPreview(preview *cachedPreview, workspace string, width, height int) {
	// Paging can join a turn split between two responses. Remember the
	// visible entry as well as the row inside its rendered block.
	oldRows, oldSpans := preview.rows, preview.spans
	oldTop := max(0, len(oldRows)-preview.offset-preview.height)
	preview.rows, preview.spans = renderPreview(preview.entries, TranscriptRenderer{BodyWidth: width, Workspace: workspace}, m.previewFlags, true)
	if (preview.expanded || preview.offset != 0) && oldTop < len(oldRows) {
		if offset, ok := anchorPreviewOffset(oldRows, oldSpans, oldTop, preview.rows, preview.spans, height); ok {
			preview.offset = offset
		}
	}
	preview.width, preview.flags = width, m.previewFlags
}

func anchorPreviewOffset(oldRows []string, oldSpans []previewSpan, oldTop int, newRows []string, newSpans []previewSpan, height int) (int, bool) {
	for _, old := range oldSpans {
		if oldTop < old.start || oldTop >= old.end {
			continue
		}
		for _, span := range newSpans {
			if span.id != old.id || span.seq != old.seq || span.kind != old.kind {
				continue
			}
			row := placeWithin(newRows[span.start:span.end], oldTop-old.start, old.end-old.start, oldRows[oldTop], true)
			return len(newRows) - height - (span.start + row), true
		}
		break
	}
	return 0, false
}

type previewSpan struct {
	id         string
	kind       EntryKind
	seq        int64
	start, end int
}

func previewRows(entries []HistoryEntry, renderer TranscriptRenderer, flags DisplayFlags) []string {
	rows, _ := renderPreview(entries, renderer, flags, false)
	return rows
}

func renderPreview(entries []HistoryEntry, renderer TranscriptRenderer, flags DisplayFlags, track bool) ([]string, []previewSpan) {
	var rows []string
	var spans []previewSpan
	appendBlock := func(entry HistoryEntry, block []string) {
		if track && len(block) > 0 {
			spans = append(spans, previewSpan{entry.ID, entry.Kind, entry.Seq, len(rows), len(rows) + len(block)})
		}
		rows = append(rows, block...)
	}
	for i, entry := range entries {
		block, _ := renderer.Settle(entries[:i], entry, flags)
		// Inter-turn signoffs are synthetic; the following user entry
		// supplies their durable boundary. The final signoff stays at zero.
		if entry.Kind == EntryTurnEnd && entry.Seq == 0 && i+1 < len(entries) {
			entry.Seq = entries[i+1].Seq
			entry.ID = entries[i+1].ID
		}
		appendBlock(entry, block)
	}
	if len(entries) > 0 {
		appendBlock(entries[len(entries)-1], renderer.OpenBurst(entries, flags))
	}
	return rows, spans
}

// svWrap word-wraps plain text into at most maxLines lines of width columns.
func svWrap(text string, width, maxLines int) []string {
	lines := strings.Split(ansi.Wrap(text, width, " /"), "\n")
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		last := strings.TrimRight(lines[maxLines-1], " ")
		lines[maxLines-1] = ansi.Truncate(last+" …", width, "…")
	}
	return lines
}

func (m *SessionViewer) Keys(width int, render chrome.FooterRenderer) string {
	if m.confirm.Asking() {
		return render(width, m.confirm.Hints(""), "", false)
	}
	if m.rename.Active() {
		return m.footer(render, width, m.clock())
	}
	hints := m.hints()
	if m.filterMenu {
		hints = append(hints,
			chrome.Hint{Key: chrome.TabKeys, Does: "select", AliasFor: chrome.VerticalKeys},
			chrome.Hint{Key: chrome.NextPreviousKeys, Does: "select", AliasFor: chrome.VerticalKeys},
			chrome.Hint{Key: "ctrl+t", Does: "close", AliasFor: "esc"},
		)
		return render(width, hints, "", false)
	}
	hints = append(hints, chrome.Hint{Key: chrome.PreviousNextKeys, Does: "select", AliasFor: chrome.VerticalKeys})
	hints = m.appendNavigationKeyHints(hints)
	hints = m.appendViewKeyHints(hints)
	return render(width, hints, "", false)
}

func (m *SessionViewer) appendNavigationKeyHints(hints []chrome.Hint) []chrome.Hint {
	if _, _, suggestions := m.suggestions(); len(suggestions) > 0 {
		for i := range hints {
			switch hints[i].Key {
			case "tab":
				hints[i].Does = "complete"
			case "esc":
				hints[i].Does = "dismiss"
			}
		}
		return append(hints, chrome.Hint{Key: "shift+tab", Does: "next suggestion"})
	}
	hints = append(hints, chrome.Hint{Key: "shift+tab", Does: "groups", AliasFor: "tab"})
	if m.SearchInput.Value() == "" {
		hints = append(hints, chrome.Hint{Key: chrome.HorizontalKeys, Does: "groups", AliasFor: "tab"})
	}
	return hints
}

func (m *SessionViewer) appendViewKeyHints(hints []chrome.Hint) []chrome.Hint {
	if m.ArchiveView {
		if _, ok := m.Highlighted(); ok {
			hints = append(hints, chrome.Hint{Key: "ctrl+x", Does: "delete", AliasFor: "ctrl+d"})
		}
		return hints
	}
	if m.SearchInput.Value() != "" {
		return hints
	}
	hints = append(hints,
		chrome.Hint{Key: "/", Does: "root folder"},
		chrome.Hint{Key: "~", Does: "home folder"},
		chrome.Hint{Key: "@", Does: "hosts"},
	)
	if len(m.typedOrder) > 0 {
		hints = append(hints, chrome.Hint{Key: "backspace", Does: "remove filter"})
	}
	return hints
}
