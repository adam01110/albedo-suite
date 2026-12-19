// Package contextscreen implements the prepared-context inspector.
package contextscreen

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"albedo/cli/internal/terminalclient/widgets"

	"albedo/cli/internal/tui/screens/screenstate"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalui"

	"albedo/cli/internal/terminalclient/chrome"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

type DoneMsg struct{}

type contextSnapshotLoadedMsg struct {
	Snapshot *daemon.ContextSnapshot
	Err      error
	Gen      int
}

// contextPageLoadedMsg carries one page of a section; the reader appends
// pages in order and asks for the next.
type contextPageLoadedMsg struct {
	Err       error
	Data      *daemon.ContextPage
	SectionID string
	Page      int
	Gen       int
}

// Model lists the sections of the prepared request beside
// the highlighted section's facts. Enter reads a section's content.
type Model struct {
	screenstate.PageStatus
	widgets.ListView

	Conn      *daemon.Connection
	SessionID string
	Snapshot  *daemon.ContextSnapshot
	Detail    *ContextDetail
}

func New(conn *daemon.Connection, sessionID string) Model {
	return Model{
		Conn:       conn,
		SessionID:  sessionID,
		PageStatus: screenstate.NewPageStatus(true),
		ListView:   widgets.NewListView("find a section"),
	}
}

func (m *Model) SetSize(width, height int) {
	m.PageStatus.SetSize(width, height)
	m.SetListSize(width, height)
}

func (m *Model) Init() tea.Cmd {
	return m.loadSnapshotCmd(m.Generation)
}

// compactionStatusLabel is how the inspector words a compaction status.
func compactionStatusLabel(status daemon.CompactionStatus) string {
	switch status {
	case daemon.CompactionNotConfigured:
		return "not configured"
	case daemon.CompactionNotNeeded:
		return "not needed"
	case daemon.CompactionApplied:
		return "applied"
	case daemon.CompactionUnknown:
		return "state unavailable"
	default:
		return "state unavailable"
	}
}

func (m *Model) loadSnapshotCmd(gen int) tea.Cmd {
	conn, sessionID := m.Conn, m.SessionID
	return func() tea.Msg {
		if conn == nil {
			return contextSnapshotLoadedMsg{Err: errors.New("daemon connection unavailable"), Gen: gen}
		}

		snapshot, err := daemon.GetContextSnapshot(context.Background(), conn, sessionID)
		if err != nil {
			return contextSnapshotLoadedMsg{Err: err, Gen: gen}
		}
		return contextSnapshotLoadedMsg{Snapshot: &snapshot, Gen: gen}
	}
}

// loadPageCmd reads one page of a section. A local daemon serves each in
// about a millisecond; the reader asks for the next as each arrives.
func (m *Model) loadPageCmd(sec daemon.ContextSection, page, gen int) tea.Cmd {
	conn, sessionID := m.Conn, m.SessionID
	var snapshotID string
	if m.Snapshot != nil {
		snapshotID = m.Snapshot.SnapshotID
	}
	return func() tea.Msg {
		if conn == nil {
			return contextPageLoadedMsg{SectionID: sec.ID, Page: page, Err: errors.New("daemon connection unavailable"), Gen: gen}
		}
		data, err := daemon.GetContextPage(context.Background(), conn, sessionID, snapshotID, sec.ID, page)
		if err != nil {
			err = fmt.Errorf("page %d of %d: %w", page+1, max(1, sec.Pages), err)
			return contextPageLoadedMsg{SectionID: sec.ID, Page: page, Err: err, Gen: gen}
		}
		return contextPageLoadedMsg{SectionID: sec.ID, Page: page, Data: &data, Gen: gen}
	}
}

// current is the section under the cursor.
func (m *Model) current() (daemon.ContextSection, bool) {
	row, ok := m.HighlightedListRow()
	if !ok || m.Snapshot == nil {
		return daemon.ContextSection{}, false
	}
	i := slices.IndexFunc(m.Snapshot.Sections, func(sec daemon.ContextSection) bool { return sec.ID == row.Key })
	if i < 0 {
		return daemon.ContextSection{}, false
	}
	return m.Snapshot.Sections[i], true
}

func (m *Model) setSections() {
	var rows []widgets.ListRow
	if m.Snapshot != nil {
		rows = make([]widgets.ListRow, len(m.Snapshot.Sections))
		for i, sec := range m.Snapshot.Sections {
			rows[i] = sectionEntry(i, sec)
		}
	}
	m.SetRows(rows)
}

func sectionEntry(i int, sec daemon.ContextSection) widgets.ListRow {
	tag := chrome.DefaultStyles.Faint.Render("no content")
	if sec.Pages > 0 {
		tag = chrome.DefaultStyles.Muted.Render(contextCount(sec.Pages, "page"))
	}
	return widgets.ListRow{
		Key:    sec.ID,
		Lead:   chrome.DefaultStyles.Faint.Render(fmt.Sprintf("%d.", i+1)),
		Name:   sec.Label,
		Desc:   sec.Source,
		Tag:    tag,
		Search: []string{sec.Kind, sec.Preview},
		Detail: func(width int) []string { return sectionDetails(sec, width) },
	}
}

// sectionDetails is the pane: where a section comes from, how much of it
// there is, and its preview.
func sectionDetails(sec daemon.ContextSection, width int) []string {
	pages := "content unavailable"
	if sec.Pages > 0 {
		pages = contextCount(sec.Pages, "page")
	}
	lines := widgets.PaneTitle(sec.Label, "", width)
	lines = append(lines, widgets.FactRows("source", sec.Source, width)...)
	lines = append(lines, widgets.FactRows("items", contextCount(sec.ItemCount, "item"), width)...)
	lines = append(lines, widgets.FactRows("bytes", contextCount(sec.ByteCount, "measured byte"), width)...)
	lines = append(lines, widgets.FactRows("pages", pages, width)...)
	if sec.Preview != "" {
		lines = append(lines, "")
		lines = append(lines, widgets.FactRows("preview", sec.Preview, width)...)
	}
	lines = append(lines, "")
	return append(lines, widgets.PaneNote("enter reads this section", width)...)
}

// requestFacts is the prepared request's standing, drawn above the sections
// so it reads without opening one.
func (m *Model) requestFacts(width int) []string {
	snap := m.Snapshot
	if snap == nil {
		return nil
	}
	if snap.State == "pending" {
		value := "no prepared request yet"
		if snap.Reason != "" {
			value += ": " + snap.Reason
		}
		return append(widgets.FactRows("request", value, width), widgets.FactRows("", chrome.DefaultStyles.Faint.Render("checking again every second"), width)...)
	}
	label := snap.Model
	if snap.Provider != "" {
		label = snap.Provider + " · " + snap.Model
	}
	if snap.Protocol != "" {
		label += " · " + snap.Protocol
	}
	window := "not reported"
	if snap.ContextWindowTokens != nil {
		window = contextCount(*snap.ContextWindowTokens, "token") + " (configured)"
	}
	compaction := snap.Compaction
	lines := widgets.FactRows("model", label, width)
	if !slices.ContainsFunc(snap.Sections, func(sec daemon.ContextSection) bool { return sec.Kind == "history" }) {
		lines = append(lines, widgets.FactRows("request", chrome.DefaultStyles.Warning.Render("preview · nothing sent yet; the first turn adds your message"), width)...)
	}
	lines = append(lines, widgets.FactRows("window", window, width)...)
	strategy := cmp.Or(compaction.Strategy, "none")
	strategy += " · " + compactionStatusLabel(compaction.Status)
	lines = append(lines, widgets.FactRows("compact", strategy, width)...)
	if compaction.TriggerTokens != nil {
		lines = append(lines, widgets.FactRows("trigger", "compacts at "+contextCount(*compaction.TriggerTokens, "token"), width)...)
	}
	if compaction.Size != nil {
		lines = append(lines, sizeFacts(*compaction.Size, width)...)
	}
	if compaction.ProviderInputTokens != nil {
		measured := contextCount(*compaction.ProviderInputTokens, "token") + " from provider"
		if compaction.ProviderCachedInputTokens != nil {
			measured += " · " + contextCount(*compaction.ProviderCachedInputTokens, "cached token")
		}
		lines = append(lines, widgets.FactRows("input", measured, width)...)
	}
	return lines
}

// sizeFacts shows a request's size by what is behind it: the part a provider
// measured, and the part albedo estimated, labelled as an estimate with the
// correction it used. One part reads on a single row; two read as their sum
// and then each.
func sizeFacts(size daemon.Size, width int) []string {
	measured, estimated := "", ""
	if m := size.Measured; m != nil {
		measured = contextCount(m.Tokens, "token") + " from the provider's reported usage"
		if m.Counted {
			measured = contextCount(m.Tokens, "token") + " counted by the provider"
		}
	}
	if e := size.Estimated; e != nil {
		estimated = contextCount(e.Tokens, "token") + " estimated"
		if e.Correction != nil {
			estimated += " · " + correctionText(*e.Correction)
		}
	}
	switch {
	case measured != "" && estimated != "":
		lines := widgets.FactRows("size", contextCount(size.Tokens, "token"), width)
		lines = append(lines, widgets.FactRows("measured", measured, width)...)
		return append(lines, widgets.FactRows("estimated", estimated, width)...)
	case measured != "":
		return widgets.FactRows("size", measured, width)
	case estimated != "":
		return widgets.FactRows("size", estimated, width)
	}
	return widgets.FactRows("size", contextCount(size.Tokens, "token"), width)
}

// correctionText says how an estimate was corrected towards what providers
// reported for the route.
func correctionText(c daemon.SizeCorrection) string {
	factor := fmt.Sprintf("×%d.%02d", c.PerMille/1000, c.PerMille%1000/10)
	if c.Calibrated {
		return "corrected " + factor + " from reported usage"
	}
	return "provisional correction " + factor + " after " + contextCount(c.Reports, "report")
}

// emptyText says why there are no section rows.
func (m *Model) emptyText() string {
	switch {
	case m.Loading && m.Snapshot == nil:
		return "loading prepared request snapshot…"
	case m.Snapshot == nil:
		return "no prepared request to inspect"
	case m.Snapshot.State == "pending":
		return "sections appear once a request is prepared"
	}
	return "the prepared request contains no inspectable sections"
}

// list draws the request's standing above the sections, then the sections,
// at exactly width × height.
func (m *Model) list(width, height int, page terminalui.Page) []string {
	// The window's bar comes first and keeps at least six rows for the
	// sections; the facts and note fit in what is left. A rule like the
	// pane's separates each part (albedo-suite).
	full := height
	rule := chrome.DefaultStyles.Decor.Render(strings.Repeat("─", max(1, width-2)))
	var block []string
	if usage, ok := usageOf(m.Snapshot); ok {
		if block = usage.block(width-2, height-7); block != nil {
			block = append(block, rule)
		}
	}
	height -= len(block)
	head := m.requestFacts(width - 2)
	// The note and the facts give up their rows, in that order, to the
	// sections when the list is short, as it is with the pane stacked below.
	switch {
	case height >= len(head)+8:
		head = append(head, widgets.PaneNote("read-only", width-2)...)
		head = append(head, rule)
	case height >= len(head)+5:
		head = append(head, rule)
	default:
		head = nil
	}
	head = append(block, head...)
	for i := range head {
		head[i] = chrome.Fit("  "+head[i], width)
	}
	page.Pick.Offset = len(head)
	return append(head, page.List(width, max(1, full-len(head)))...)
}

func (m *Model) footer(render chrome.FooterRenderer, width int) string {
	hints := []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "enter", Does: "inspect"}, {Key: "ctrl+r", Does: "refresh"}, {Key: "esc", Does: "back"}}
	var status string
	urgent := true
	switch {
	case m.Error != "":
		status = chrome.DefaultStyles.Error.Render(m.Error)
	case m.Loading:
		status, urgent = chrome.DefaultStyles.Faint.Render("loading…"), false
	case m.Snapshot != nil:
		status, urgent = chrome.DefaultStyles.Faint.Render(widgets.Counted(len(m.Snapshot.Sections), "section")), false
	}
	return render(width, hints, status, urgent)
}

// readerFooter is the footer while a section's content is open.
func readerFooter(render chrome.FooterRenderer, width int) string {
	return render(width, []chrome.Hint{{Key: chrome.VerticalKeys, Does: "scroll"}, {Key: chrome.PageKeys, Does: "jump"}, {Key: "home", Label: "home/end", Does: "ends"}, {Key: "r", Does: "raw/formatted"}, {Key: "esc", Does: "back"}}, "", false)
}

func (m *Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case contextSnapshotLoadedMsg:
		if !m.Settle(msg.Gen, msg.Err, &m.Loading) {
			return *m, nil
		}
		m.Snapshot, m.Error = msg.Snapshot, ""
		m.setSections()
		if m.Snapshot != nil && m.Snapshot.State == "pending" {
			return *m, retryCmd(m.Generation)
		}
		return *m, nil

	case contextRetryMsg:
		return *m, m.retrySnapshot(msg)

	case contextPageLoadedMsg:
		return *m, m.acceptPage(msg)

	case tea.KeyPressMsg:
		if m.Detail != nil {
			return m.readerKey(msg)
		}
		return m.sectionsKey(msg)
	}
	cmd := m.UpdateList(msg)
	return *m, cmd
}

func (m *Model) sectionsKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+c", "ctrl+d":
		return *m, func() tea.Msg { return DoneMsg{} }
	case "enter":
		if sec, ok := m.current(); ok && sec.Pages > 0 {
			m.Detail = &ContextDetail{Section: sec}
			m.Generation = screenstate.NextGeneration()
			return *m, m.loadPageCmd(sec, 0, m.Generation)
		}
		return *m, nil
	case "ctrl+r":
		m.Loading, m.Snapshot, m.Error = true, nil, ""
		m.setSections()
		m.Generation = screenstate.NextGeneration()
		return *m, m.loadSnapshotCmd(m.Generation)
	}
	cmd := m.UpdateList(msg)
	return *m, cmd
}

var englishPrinter = message.NewPrinter(language.English)

func contextCount(n int, unit string) string {
	if n != 1 {
		unit += "s"
	}
	return englishPrinter.Sprintf("%d", n) + " " + unit
}

// reader is the section's content as a list with no filter and no pane.
func (m *Model) reader(render chrome.FooterRenderer) terminalui.Page {
	title := chrome.Brand("albedo") + " " + chrome.DefaultStyles.Muted.Render("/context")
	return terminalui.Page{
		Title:  title,
		Meta:   chrome.DefaultStyles.Faint.Render(chrome.SingleLine(m.Detail.Section.Label)),
		List:   m.Detail.list,
		Footer: readerFooter(render, max(1, m.Width)),
	}
}

func (m *Model) Page() terminalui.Page {
	return m.PageWithFooter(chrome.FooterLine)
}

func (m *Model) PageWithFooter(render chrome.FooterRenderer) terminalui.Page {
	if m.Detail != nil {
		return m.reader(render)
	}
	title := chrome.Brand("albedo") + " " + chrome.DefaultStyles.Muted.Render("/context")
	f := m.ListFrame(title, chrome.DefaultStyles.Faint.Render("prepared request"), m.footer(render, max(1, m.Width)), m.emptyText())
	base := f
	f.List = func(w, h int) []string { return m.list(w, h, base) }
	return f
}

func (m *Model) Keys(width int, render chrome.FooterRenderer) string {
	if m.Detail != nil {
		return readerFooter(render, width)
	}
	return m.footer(render, width)
}
