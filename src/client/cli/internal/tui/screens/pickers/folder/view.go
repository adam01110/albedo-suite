package folder

import (
	"cmp"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/terminalui/presentation"

	"albedo/cli/internal/terminalclient/widgets"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/terminalui"

	"albedo/cli/internal/terminalclient/chrome"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// folderChrome is the rows around the list: the title, the filter with its
// rules, and the footer.
const folderChrome = 6

// hostSplit is the index of the first host row when folder rows precede it,
// or -1 when all rows share one section rule.
func (m *Picker) hostSplit() int {
	if i := slices.IndexFunc(m.rows, func(r folderRow) bool { return r.hostRow }); i > 0 {
		return i
	}
	return -1
}

// rowLine is the list line a row sits on under its section rule(s), and n is
// the total lines in the list.
func (m *Picker) rowLine(r, split int) (line, n int) {
	if split > 0 && r >= split {
		return r + 2, len(m.rows) + 2
	}
	if split > 0 {
		return r + 1, len(m.rows) + 2
	}
	return r + 1, len(m.rows) + 1
}

// visibleRows is the range of rows the list window shows, the way
// scrollWindow cuts it under the section rules.
func (m *Picker) visibleRows() (first, last int) {
	if len(m.rows) == 0 {
		return 0, 0
	}
	split := m.hostSplit()
	selectedAt, n := m.rowLine(m.cursor, split)
	h := max(1, cmp.Or(m.Height, 24)-folderChrome)
	if n <= h {
		return 0, len(m.rows)
	}
	start := widgets.WindowStart(n, selectedAt, h)
	first = len(m.rows)
	for r := range m.rows {
		if line, _ := m.rowLine(r, split); line >= start && line < start+h {
			first = min(first, r)
			last = r + 1
		}
	}
	if first > last {
		return 0, 0
	}
	return first, last
}

func (m *Picker) Page() terminalui.Page {
	return m.PageWithFooter(chrome.FooterLine)
}

func (m *Picker) PageWithFooter(render chrome.FooterRenderer) terminalui.Page {
	width := cmp.Or(m.Width, 80)
	heading, title := "sessions by folder", ""
	if !m.browse {
		heading, title = "move session", chrome.DefaultStyles.Faint.Render(chrome.SessionTitle(m.session.Title))
	}
	if m.listHits == nil {
		m.listHits = map[int]int{}
	} else {
		clear(m.listHits)
	}
	if m.sessionHits == nil {
		m.sessionHits = map[int]string{}
	} else {
		clear(m.sessionHits)
	}
	frame := terminalui.Page{
		ListBounds: &m.listBounds, DetailBounds: &m.detailBounds,
		Title:       chrome.Brand("albedo") + " " + chrome.DefaultStyles.Muted.Render(heading),
		Meta:        title,
		Filter:      chrome.PromptLead() + m.input.View(),
		List:        func(w, h int) []string { return m.list(w, h) },
		DetailWidth: chrome.HalfPane,
		Detail: func(w, h int) []string {
			pane := m.preview(w-1, h)
			for i := range pane {
				pane[i] = chrome.Fit(pane[i], w-1) + " "
			}
			return pane
		},
		Footer: m.footer(render, width),
	}
	if m.waitingForFolders() {
		frame.Detail = nil
	}
	return frame
}

// narrowKeys is the width the full keys need beside a status; less than that
// and a failed session list keeps only its retry.
const narrowKeys = 28

// footer is the keys on the left and the most pressing thing to say on the
// right: an urgent one whole, for footerLine to place, a quiet one in what
// the keys leave.
func (m *Picker) footer(render chrome.FooterRenderer, width int) string {
	hints := m.hints()
	keys := " " + chrome.KeyHints(hints...)
	if m.sessionsError != "" && width-ansi.StringWidth(keys) < narrowKeys {
		hints = []chrome.Hint{m.retryHint()}
		keys = " " + chrome.KeyHints(hints...)
	}
	status, urgent := m.status(width - 2)
	if !urgent {
		status, _ = m.status(width - ansi.StringWidth(keys) - 3)
	}
	return render(width, hints, status, urgent)
}

// status is the most pressing thing to say in room columns: a move in
// flight, a refusal, a failed listing, a folder that went missing, or else
// where the session is.
func (m *Picker) status(room int) (string, bool) {
	switch {
	case m.moving:
		return chrome.DefaultStyles.Faint.Render("moving…"), true
	case m.notice != "":
		return chrome.DefaultStyles.Warning.Render(tailFit(m.notice, room)), true
	case m.sessionsError != "":
		return chrome.DefaultStyles.Warning.Render(ansi.Truncate("Recent sessions: "+m.sessionsError, room, "…")), true
	case m.retry != nil:
		const missing = "Folder not found: "
		return chrome.DefaultStyles.Warning.Render(missing) + chrome.DefaultStyles.Muted.Render(tailFit(m.homed(m.retry.Missing), room-ansi.StringWidth(missing))), true
	case m.browse: // nothing moves, so there is no "now in"
		return "", false
	}
	const here = "now in "
	where := tailFit(m.homed(m.workspace()), room-ansi.StringWidth(here))
	if where == "" {
		return "", false
	}
	return chrome.DefaultStyles.Faint.Render(here) + chrome.DefaultStyles.Muted.Render(where), false
}

// hints are the footer's keys for where the cursor is; → shows only when
// the highlighted folder has sessions to step into.
func (m *Picker) hints() []chrome.Hint {
	var hints []chrome.Hint
	if m.sessionsError != "" {
		hints = append(hints, m.retryHint())
	}
	if m.inSessions {
		return append(hints, chrome.Hint{Key: chrome.VerticalKeys, Does: "select"}, chrome.Hint{Key: "enter", Does: "open"}, chrome.Hint{Key: "left", Does: "folders"})
	}
	row, ok := m.highlighted()
	if ok {
		hints = append(hints, chrome.Hint{Key: chrome.VerticalKeys, Does: "select"}, chrome.Hint{Key: "tab", Does: "open"})
	}
	hints = append(hints, chrome.Hint{Key: "shift+tab", Does: "up"})
	if ok && len(m.sessionsFor(row)) > 0 {
		hints = append(hints, chrome.Hint{Key: "right", Does: "sessions"})
	}
	if ok && m.probe(row.hostKey).State == "needs_auth" {
		hints = append(hints, chrome.Hint{Key: "ctrl+l", Does: "sign in"})
	}
	if m.target() != "" {
		action := "move here"
		if m.browse {
			action = "new session"
		}
		hints = append(hints, chrome.Hint{Key: "enter", Does: action})
	}
	return append(hints, chrome.Hint{Key: "esc", Does: "back"})
}

// retryHint is the way back into a session list that failed to load.
func (m *Picker) retryHint() chrome.Hint {
	if m.sessionsLoading {
		return chrome.Hint{Key: "ctrl+r", Does: "retrying…"}
	}
	return chrome.Hint{Key: "ctrl+r", Does: "retry sessions"}
}

// tailFit keeps the end of plain text, where a path names its folder.
func tailFit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if n := ansi.StringWidth(s); n > w {
		return "…" + ansi.TruncateLeft(s, n-w+1, "")
	}
	return s
}

// list is the section rule over the rows, at exactly width × height.
func (m *Picker) list(width, height int) []string {
	if len(m.rows) == 0 {
		rule := chrome.SectionRule(m.section, 0, width)
		if m.waitingForFolders() {
			rule = plainRule("opening "+m.homed(m.listed), width)
		}
		return widgets.ScrollWindow([]string{rule, chrome.DefaultStyles.Faint.Render("   " + m.emptyNote())}, 1, width, height)
	}
	here := m.workspace()
	tagW := 0
	if slices.ContainsFunc(m.rows, func(r folderRow) bool { return repoTag(m.repos[r.path]) != "" }) {
		tagW = 12
	}
	now := time.Now()
	split := m.hostSplit()
	selectedAt, n := m.rowLine(m.cursor, split)
	sec, topCount := m.section, len(m.rows)
	if split > 0 {
		topCount = split
	} else if m.rows[0].hostRow {
		sec = "hosts"
	}
	return widgets.DrawWindow(n, func(i int) string {
		switch {
		case i == 0:
			return chrome.SectionRule(sec, topCount, width)
		case split > 0 && i == split+1:
			return chrome.SectionRule("hosts", len(m.rows)-split, width)
		}
		r := i - 1
		if split > 0 && i > split+1 {
			r = i - 2
		}
		if m.listHits != nil {
			m.listHits[i-widgets.WindowStart(n, selectedAt, height)] = r
		}
		row := m.rows[r]
		return m.row(row, r == m.cursor, row.path == here, width, tagW, now)
	}, selectedAt, width, height)
}

func (m *Picker) waitingForFolders() bool {
	if len(m.rows) != 0 || m.listed == "" || m.listings[m.listed] != nil {
		return false
	}
	host := m.typedHost()
	return host.hostKey == "" || m.probe(host.hostKey).State == "warming"
}

// typedHost is the host a remote listing is typed for, as a row.
func (m *Picker) typedHost() folderRow {
	if host, _, remote := SplitHost(m.listed); remote {
		return folderRow{hostKey: m.canonical(host), hostRow: true}
	}
	return folderRow{}
}

func (m *Picker) emptyNote() string {
	l := m.listings[m.listed]
	host, _, remote := SplitHost(m.listed)
	switch {
	case m.listed == "" && m.section == "hosts":
		return "no known hosts match; type host: to browse one"
	case m.listed == "":
		return "no matches"
	case l == nil && remote && m.probe(m.canonical(host)).State == "warming":
		label := m.labelOf(host)
		return chrome.ReachingText(label, m.probe(m.canonical(host)).Step) + " " + chrome.DefaultStyles.Agent.Render(chrome.ConnectingFace(label, m.frame))
	case l == nil:
		return "loading…"
	case l.Err != nil:
		return chrome.DefaultStyles.Error.Render(l.Err.Error())
	case len(l.List.Entries) == 0:
		return "No folders here"
	}
	return "no matches"
}

// where is the folder a row is in, led by its host when it is remote.
func (m *Picker) where(row folderRow) string {
	if row.hostRow {
		return ""
	}
	host, p := daemon.SplitLocation(row.path)
	if host == "" {
		return strings.Join(crumbParts(m.homed(path.Dir(p))), " › ")
	}
	// the host leads the first crumb, as in the preview's rule
	crumbs := crumbParts(chrome.ScpRelative(chrome.UnderHome(path.Dir(p), m.homes[m.canonical(host)])))
	crumbs[0] = cmp.Or(row.host, m.labelOf(host)) + ":" + crumbs[0]
	return strings.Join(crumbs, " › ")
}

// reach is a remote row's host state where its head and age would go:
// nothing once ready or while warming (the row is faint then), what is
// wrong otherwise, and the way in when a person must sign in.
func (m *Picker) reach(row folderRow) (note string, style lipgloss.Style, dim bool) {
	p := m.probe(row.hostKey)
	switch p.State {
	case "warming":
		return "", chrome.DefaultStyles.Faint, true
	case "needs_auth":
		return "sign in · ctrl+l", chrome.DefaultStyles.Warning, false
	case "unreachable", "unsupported":
		return cmp.Or(p.Detail, p.State), chrome.DefaultStyles.Error, false
	}
	return "", chrome.DefaultStyles.Faint, false
}

// row is a folder in the sessions view's grammar: bar, glyph, name with
// the matched letters lit, then quiet columns for where, head and age. The
// head column is tagW wide, none when no row has a head, and where takes
// what the others leave.
func (m *Picker) row(row folderRow, selected, here bool, width, tagW int, now time.Time) string {
	glyph, glyphStyle := folderRowGlyph(selected, here)
	ageW := folderRowAgeWidth(here)
	note, noteStyle, dim := m.reach(row)
	nameW, whereW, noteW := folderRowColumns(row, width, tagW, ageW, note != "")
	bar := " "
	if selected {
		bar = chrome.SelectBar()
	}
	base := folderRowNameStyle(row, selected, dim)
	line := bar + glyphStyle.Render(glyph) + " " + litName(row.name, row.matched, nameW, base)
	if whereW > 0 {
		line += "  " + chrome.DefaultStyles.Faint.Render(chrome.Cell(m.where(row), whereW, false))
	}
	if note != "" {
		line += "  " + noteStyle.Render(chrome.Cell(note, noteW, false))
		return finishFolderRow(line, selected, width)
	}
	if tagW > 0 {
		line += "  " + chrome.DefaultStyles.Faint.Render(chrome.Cell(repoTag(m.repos[row.path]), tagW, false))
	}
	age, ageStyle := folderRowAge(row, here, now)
	line += "  " + ageStyle.Render(chrome.Cell(age, ageW, true))
	return finishFolderRow(line, selected, width)
}

func folderRowGlyph(selected, here bool) (string, lipgloss.Style) {
	switch {
	case selected:
		return chrome.Icon.ItemSelected + " ", chrome.DefaultStyles.Agent
	case here:
		return chrome.Icon.ItemActive + " ", chrome.DefaultStyles.Success
	default:
		return chrome.Icon.Item + " ", chrome.DefaultStyles.Faint
	}
}

func folderRowAgeWidth(here bool) int {
	if here {
		return len("current")
	}
	return 4
}

func folderRowColumns(row folderRow, width, tagW, ageW int, hasNote bool) (nameW, whereW, noteW int) {
	tail := ageW + 2
	if tagW > 0 {
		tail += tagW + 2
	}
	nameW, noteW = min(18, max(4, width-4-tail)), max(tail-2, 18)
	if (row.recent || row.hostRow) && width >= 48 {
		nameW = min(18, max(4, width-4-tail-14))
		whereW = width - 4 - nameW - 2 - tail
	}
	if hasNote {
		if whereW -= noteW - (tail - 2); whereW < 8 {
			whereW, noteW = 0, width-6-nameW
		}
	}
	return nameW, whereW, noteW
}

func folderRowNameStyle(row folderRow, selected, dim bool) lipgloss.Style {
	switch {
	case dim:
		return chrome.DefaultStyles.Faint
	case row.hostRow:
		return chrome.HostStyle(row.host).Bold(selected)
	case selected:
		return chrome.DefaultStyles.Bold
	default:
		return lipgloss.NewStyle()
	}
}

func folderRowAge(row folderRow, here bool, now time.Time) (string, lipgloss.Style) {
	if here {
		return "current", chrome.DefaultStyles.Success
	}
	if row.age != nil {
		return presentation.CompactAge(row.age, now), chrome.DefaultStyles.Faint
	}
	return "", chrome.DefaultStyles.Faint
}

func finishFolderRow(line string, selected bool, width int) string {
	if selected {
		return chrome.SelectedLine(line, width)
	}
	return line
}

// litName fits name into w columns in base, its fuzzy-matched letters lit.
func litName(name string, matched []int, w int, base lipgloss.Style) string {
	lit := chrome.DefaultStyles.Prompt.Bold(true).Underline(true)
	fitted := ansi.Truncate(name, w, "…")
	var b strings.Builder
	for i, r := range fitted {
		style := base
		if slices.Contains(matched, i) {
			style = lit
		}
		b.WriteString(style.Render(string(r)))
	}
	return b.String() + strings.Repeat(" ", max(0, w-ansi.StringWidth(fitted)))
}

// crumbParts splits a homed path into the folders it passes through.
func crumbParts(p string) []string {
	if p == "/" {
		return []string{"/"}
	}
	if strings.HasPrefix(p, "/") {
		return append([]string{"/"}, strings.Split(p[1:], "/")...)
	}
	return strings.Split(p, "/")
}

// repoTag is a list row's head: a git branch or detached commit, or a jj
// bookmark or change.
func repoTag(r *daemon.Repo) string {
	switch {
	case r == nil:
		return ""
	case r.Kind == "jj" && r.Bookmark != nil:
		return chrome.Icon.Bookmark + " " + r.Bookmark.Name
	case r.Kind == "jj":
		if r.Change != "" {
			return "@ " + r.Change
		}
		return ""
	}
	if r.Branch != "" || r.Commit != "" {
		return chrome.Icon.Branch + " " + cmp.Or(r.Branch, r.Commit)
	}
	return ""
}

// ── preview ────────────────────────────────────────────────────────────────

// preview is the highlighted folder in exactly height rows: its path
// over its languages, the repository as the root of a two-level tree, then
// the sessions working there.
func (m *Picker) preview(width, height int) []string {
	row, ok := m.highlighted()
	if !ok {
		if row = m.typedHost(); row.hostKey == "" {
			return make([]string, height)
		}
	}
	if row.hostRow || !m.reachable(row) {
		return m.hostPane(row, width, height)
	}
	c := m.previews[row.path]
	var body []string
	var contents protocol.WorkspacePreview
	loaded := false
	switch {
	case c == nil || c.loading:
		body = []string{chrome.DefaultStyles.Faint.Render("looking…")}
	case c.err:
		body = []string{chrome.DefaultStyles.Faint.Render("Could not open this folder")}
	default:
		contents, loaded = c.Contents, true
		if c.Repo != nil {
			body = append(body, repoLine(c.Repo, time.Now()))
		}
	}
	// The tree fits around a third of the pane kept for the sessions, then
	// the sessions fill whatever the tree left.
	sessions := m.sessionsIn(row.path)
	if loaded {
		kept := 0
		if len(sessions) > 0 {
			kept = sessionHead + min(len(sessions), max(3, height/3))
		}
		body = append(body, fitTree(contents, height-2-len(body)-kept)...)
	}
	lines := []string{m.paneRule(row.path, contents, width), ""}
	if m.inSessions && height-len(lines)-len(body)-sessionHead < min(3, len(sessions)) {
		lines = append(lines[:1], m.sessionRows(sessions, width, height-1, 1)...)
		return append(lines, make([]string, max(0, height-len(lines)))...)[:height]
	}
	if len(body) == 0 {
		lines = lines[:1]
	}
	for _, l := range body {
		lines = append(lines, "  "+l)
	}
	lines = append(lines, m.sessionBlock(sessions, width, height-len(lines)-sessionHead, len(lines))...)
	return append(lines, make([]string, max(0, height-len(lines)))...)[:height]
}

// stacked is whether the frame draws the pane under the list, below its own
// divider, so the pane's heading needs no rule of its own.
func (m *Picker) stacked() bool {
	return cmp.Or(m.Width, 80) < terminalui.SideWidth || cmp.Or(m.Height, 24) < terminalui.SideHeight
}

// hostPane is a host, or a folder on a host not reached yet: how the host
// answers, then what it runs and where ~ is once it is ready.
func (m *Picker) hostPane(row folderRow, width, height int) []string {
	p := m.probe(row.hostKey)
	label := m.labelOf(row.hostKey)
	var body []string
	switch p.State {
	case "", "warming":
		body = []string{chrome.DefaultStyles.Faint.Render(chrome.ReachingText(label, p.Step)+" ") + chrome.DefaultStyles.Agent.Render(chrome.ConnectingFace(label, m.frame))}
	case "ready":
		if p.OS != "" {
			body = append(body, chrome.DefaultStyles.Muted.Render(strings.TrimSpace(p.OS+" "+p.Arch)))
		}
		if home := m.homes[m.canonical(row.hostKey)]; home != "" {
			body = append(body, chrome.DefaultStyles.Faint.Render("~ is ")+chrome.DefaultStyles.Muted.Render(home))
		}
	case "needs_auth":
		body = []string{chrome.DefaultStyles.Warning.Render(cmp.Or(p.Detail, "needs a person to sign in")), chrome.DefaultStyles.Faint.Render("ctrl+l signs in here")}
	default:
		body = []string{chrome.DefaultStyles.Error.Render(cmp.Or(p.Detail, p.State))}
	}
	head := chrome.DefaultStyles.Decor.Render("─ ") + chrome.HostStyle(label).Render(label) + " " + chrome.DefaultStyles.Decor.Render(strings.Repeat("─", max(0, width-3-ansi.StringWidth(label))))
	if m.stacked() {
		head = chrome.HostStyle(label).Bold(true).Render(label)
	}
	lines := []string{head, ""}
	for _, l := range body {
		lines = append(lines, "  "+ansi.Truncate(l, max(0, width-2), "…"))
	}
	lines = append(lines, m.sessionBlock(m.sessionsFor(row), width, height-len(lines)-sessionHead, len(lines))...)
	return append(lines, make([]string, max(0, height-len(lines)))...)[:height]
}

// sessionHead is the rows above the sessions: their rule between blanks.
const sessionHead = 3

// sessionBlock is the sessions working in the previewed folder under their
// rule, in at most room rows. Stepped into, it follows the cursor.
func (m *Picker) sessionBlock(sessions []daemon.Session, width, room, top int) []string {
	if len(sessions) == 0 || room <= 0 {
		return nil
	}
	return append([]string{"", plainRule("sessions", width), ""}, m.sessionRows(sessions, width, room, top+sessionHead)...)
}

// sessionRows are the sessions in at most room rows, without their rule.
func (m *Picker) sessionRows(sessions []daemon.Session, width, room, top int) []string {
	now := time.Now()
	rows := make([]string, len(sessions))
	for i, s := range sessions {
		selected := m.inSessions && i == m.sessionCursor
		glyph, style := chrome.Icon.Item+" ", chrome.DefaultStyles.Faint
		switch {
		case selected:
			glyph, style = chrome.Icon.ItemSelected+" ", chrome.DefaultStyles.Agent
		case s.LastAssistantAt != nil && now.Sub(time.Unix(*s.LastAssistantAt, 0)) < time.Hour:
			glyph, style = chrome.Icon.ItemActive+" ", chrome.DefaultStyles.Success
		}
		titleStyle := chrome.DefaultStyles.Muted
		bar := " "
		if selected {
			titleStyle = chrome.DefaultStyles.Bold
			bar = chrome.SelectBar()
		}
		title := titleStyle.Render(chrome.SessionTitle(s.Title))
		line := bar + " " + style.Render(glyph) + title
		if s.LastAssistantAt != nil {
			line += chrome.DefaultStyles.Faint.Render("  " + presentation.CompactAge(s.LastAssistantAt, now))
		}
		if selected {
			line = chrome.SelectedLine(line, width)
		}
		rows[i] = line
	}
	if len(rows) > room && !m.inSessions {
		rows = append(rows[:room-1], chrome.DefaultStyles.Faint.Render(fmt.Sprintf("   … %d more", len(sessions)-room+1)))
	}
	height := min(room, len(rows))
	start := widgets.WindowStart(len(rows), m.sessionCursor, height)
	return widgets.DrawFrom(len(rows), func(i int) string {
		if m.sessionHits != nil && (m.inSessions || len(sessions) <= room || i < room-1) {
			m.sessionHits[top+i-start] = sessions[i].ID
		}
		return rows[i]
	}, start, width, height)
}

func (m *Picker) sessionsIn(p string) []daemon.Session {
	return slices.DeleteFunc(slices.Clone(m.sessions), func(s daemon.Session) bool { return s.Workspace != p })
}

func (m *Picker) sessionsFor(row folderRow) []daemon.Session {
	if !row.hostRow {
		return m.sessionsIn(row.path)
	}
	target := m.canonical(row.hostKey)
	return slices.DeleteFunc(slices.Clone(m.sessions), func(s daemon.Session) bool {
		host, _ := daemon.SplitLocation(s.Workspace)
		return host == "" || m.canonical(host) != target
	})
}

// paneRule heads the preview like sectionRule heads the list: the folder's
// breadcrumbs, then a rule split by language share, then the language that
// leads.
func (m *Picker) paneRule(p string, contents protocol.WorkspacePreview, w int) string {
	languages := contents.Languages
	parts := crumbParts(m.homed(p))
	lead := func() string { return chrome.DefaultStyles.Decor.Render("─ ") + crumbs(parts) + " " }
	tail := ""
	if len(languages) > 0 {
		tail = " " + chrome.LanguageStyle(languages[0].Name, textOf(languages[0].Color)).Render(strings.ToLower(languages[0].Name)) + " "
	}
	for len(parts) > 2 && ansi.StringWidth(lead()+tail) > w-8 {
		parts = append([]string{"…"}, parts[2:]...)
	}
	if m.stacked() {
		return crumbs(parts) + tail
	}
	n := max(0, w-ansi.StringWidth(lead())-ansi.StringWidth(tail))
	var rule strings.Builder
	used, sum := 0, 0.0
	for _, l := range languages {
		sum += l.Share
		k := min(n, int(float64(n)*sum+0.5)) - used
		rule.WriteString(chrome.LanguageStyle(l.Name, textOf(l.Color)).Render(strings.Repeat("─", k)))
		used += k
	}
	rule.WriteString(chrome.DefaultStyles.Decor.Render(strings.Repeat("─", n-used)))
	return lead() + rule.String() + tail
}

// crumbs is a path as soft breadcrumbs, the leaf in bold.
func crumbs(parts []string) string {
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = chrome.DefaultStyles.Muted.Bold(i == len(parts)-1).Render(p)
	}
	return strings.Join(out, chrome.DefaultStyles.Decor.Render(" › "))
}

// plainRule is a section rule without a count.
func plainRule(label string, w int) string {
	head := " " + label + " "
	return chrome.DefaultStyles.Decor.Render("─") + chrome.DefaultStyles.Muted.Bold(true).Render(head) + chrome.DefaultStyles.Decor.Render(strings.Repeat("─", max(0, w-1-ansi.StringWidth(head))))
}

// repoLine is the repository at the root of the tree: the head, how many
// files changed when any did, and when it was last touched.
func repoLine(r *daemon.Repo, now time.Time) string {
	var parts []string
	switch {
	case r.Kind == "jj":
		if r.Bookmark != nil {
			head := chrome.DefaultStyles.Agent.Render(chrome.Icon.Bookmark + " " + r.Bookmark.Name)
			if r.Bookmark.Ahead > 0 {
				head += chrome.DefaultStyles.Faint.Render(fmt.Sprintf("+%d", r.Bookmark.Ahead))
			}
			parts = append(parts, head)
		}
		if r.Change != "" {
			parts = append(parts, chrome.DefaultStyles.Faint.Render("@ ")+chrome.DefaultStyles.Muted.Render(r.Change))
		}
	case r.Branch != "" || r.Commit != "":
		parts = append(parts, chrome.DefaultStyles.Agent.Render(chrome.Icon.Branch+" "+cmp.Or(r.Branch, r.Commit)))
	}
	if r.Changed != nil && *r.Changed > 0 {
		parts = append(parts, chrome.DefaultStyles.Warning.Render(fmt.Sprintf("%s %d", chrome.Icon.Changed, *r.Changed)))
	}
	if r.Touched != nil {
		parts = append(parts, chrome.DefaultStyles.Faint.Render(presentation.CompactAge(r.Touched, now)))
	}
	return strings.Join(parts, "  ")
}

// fitTree is the preview's tree in at most rows lines. When the two levels
// do not fit, directories show fewer children, then none, and last the
// top level itself is cut short.
func fitTree(p protocol.WorkspacePreview, rows int) []string {
	for _, children := range []int{math.MaxInt, 2, 0} {
		if out := folderTree(p, children, len(p.Tree)); len(out) <= rows {
			return out
		}
	}
	for top := len(p.Tree) - 1; top > 0; top-- {
		if out := folderTree(p, 0, top); len(out) <= rows {
			return out
		}
	}
	return nil
}

// folderTree draws the preview's two levels, at most children under each
// directory and top entries in all: directories muted with a slash, files
// in their language's color, changes noted beside them. With no children
// shown, directories stand alone.
func folderTree(p protocol.WorkspacePreview, children, top int) []string {
	colors := map[string]string{}
	for _, l := range p.Languages {
		colors[l.Name] = textOf(l.Color)
	}
	branch := func(last bool) string {
		text := "├─ "
		if last {
			text = "╰─ "
		}
		return chrome.DefaultStyles.Decor.Render(text)
	}
	more := func(n int) string { return chrome.DefaultStyles.Faint.Render(fmt.Sprintf("… %d more", n)) }
	name := func(name, kind string, language *string, changed int64) string {
		s := chrome.DefaultStyles.Muted.Render(name) + chrome.DefaultStyles.Decor.Render("/")
		if kind != "directory" {
			s = chrome.LanguageStyle(textOf(language), colors[textOf(language)]).Render(name)
		}
		if changed > 0 {
			s += "  " + chrome.DefaultStyles.Faint.Render(fmt.Sprintf("%s %d", chrome.Icon.Changed, changed))
		}
		return s
	}
	tree, hidden := p.Tree[:min(top, len(p.Tree))], int(p.More)+max(0, len(p.Tree)-top)
	var out []string
	for i, entry := range tree {
		last := i == len(tree)-1 && hidden == 0
		out = append(out, branch(last)+name(entry.Name, entry.Kind, entry.Language, entry.Changed))
		if children == 0 {
			continue
		}
		indentText := "│  "
		if last {
			indentText = "   "
		}
		indent := chrome.DefaultStyles.Decor.Render(indentText)
		shown := entry.Children[:min(children, len(entry.Children))]
		rest := int(entry.More) + len(entry.Children) - len(shown)
		for j, child := range shown {
			out = append(out, indent+branch(j == len(shown)-1 && rest == 0)+name(child.Name, child.Kind, child.Language, child.Changed))
		}
		if rest > 0 {
			out = append(out, indent+branch(true)+more(rest))
		}
	}
	if hidden > 0 {
		out = append(out, branch(true)+more(hidden))
	}
	return out
}

func textOf(value *string) string {
	if value != nil {
		return *value
	}
	return ""
}

func (m *Picker) Keys(width int, render chrome.FooterRenderer) string {
	return m.footer(render, width)
}
