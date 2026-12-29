package contextscreen

import (
	"fmt"
	"math"
	"strings"
	"time"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/tui/chat/transcript"
	"albedo/cli/internal/tui/screens/screenstate"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// ContextDetail is one section's content, read as one document and scrolled
// line by line (albedo-suite). Pages stream in after the first and are
// appended to Value, so reading starts at once; formatting runs in chunks cut
// at blank lines outside code fences, only as far as the view has scrolled,
// because Markdown over a whole long section takes seconds.
type ContextDetail struct {
	Value   *daemon.ContextPage
	Error   string
	Section daemon.ContextSection
	Scroll  int
	Raw     bool
	// loaded counts the pages appended to Value.
	loaded int
	// visible is the body rows the last frame drew; page jumps move by it.
	visible int
	// wrapped holds the rows formatted so far from wrappedFrom's content, at
	// wrappedWidth; wrappedTo is how many bytes of it they cover and ends
	// marks, per chunk, its last row and the content offset it reached.
	wrapped      []string
	wrappedWidth int
	wrappedFrom  *daemon.ContextPage
	wrappedRaw   bool
	wrappedTo    int
	ends         []chunkEnd
}

type chunkEnd struct{ row, offset int }

// chunkBytes is about how much content one formatting step takes: a page's
// worth, which formats in about 10 ms.
const chunkBytes = 8000

// complete reports whether every page has arrived.
func (d *ContextDetail) complete() bool {
	return d.Value != nil && int64(d.loaded) >= max(1, d.Value.PageCount)
}

// rows is the whole content wrapped to width.
func (d *ContextDetail) rows(width int) []string {
	return d.rowsTo(width, math.MaxInt)
}

// rowsTo formats chunks until at least need rows exist or the loaded content
// runs out, and returns the rows so far.
func (d *ContextDetail) rowsTo(width, need int) []string {
	if d.Value == nil {
		return nil
	}
	if d.wrappedFrom != d.Value || d.wrappedWidth != width || d.wrappedRaw != d.Raw || len(d.Value.Text) < d.wrappedTo {
		d.wrapped, d.wrappedTo, d.ends = nil, 0, nil
		d.wrappedWidth, d.wrappedFrom, d.wrappedRaw = width, d.Value, d.Raw
	}
	content := d.Value.Text
	complete := d.complete() || d.loaded == 0
	if d.Raw {
		// Raw wrapping is cheap; redo the loaded content when it grew.
		if d.wrappedTo != len(content) {
			d.wrapped = wrapContextContent(content, width)
			d.wrappedTo = len(content)
			d.ends = []chunkEnd{{len(d.wrapped), len(content)}}
		}
		return d.wrapped
	}
	for len(d.wrapped) < need && d.wrappedTo < len(content) {
		end, ok := chunkEnding(content, d.wrappedTo, complete)
		if !ok {
			break
		}
		if len(d.wrapped) > 0 {
			d.wrapped = append(d.wrapped, "")
		}
		d.wrapped = append(d.wrapped, formattedContextRows(strings.Trim(content[d.wrappedTo:end], "\n"), min(width, 100))...)
		d.wrappedTo = end
		d.ends = append(d.ends, chunkEnd{len(d.wrapped), end})
	}
	return d.wrapped
}

// chunkEnding is where the chunk starting at from ends: the first blank line
// outside a code fence past chunkBytes, or the content's end once it is
// complete. False when the loaded content holds no such point yet.
func chunkEnding(content string, from int, complete bool) (int, bool) {
	fence := ""
	at := from
	for at < len(content) {
		next := strings.IndexByte(content[at:], '\n')
		if next < 0 {
			break
		}
		line := content[at : at+next]
		fence = transcript.FenceAfter(fence, line)
		at += next + 1
		if fence == "" && strings.TrimSpace(line) == "" && at-from >= chunkBytes {
			return at, true
		}
	}
	if complete {
		return len(content), true
	}
	return 0, false
}

// formatted reports whether every row of the content exists.
func (d *ContextDetail) formatted() bool {
	return d.Value != nil && d.complete() && d.wrappedTo >= len(d.Value.Text)
}

// scroll moves the content by lines, formatting what the move reaches.
func (d *ContextDetail) scroll(by int) {
	if d.wrappedWidth == 0 {
		return
	}
	rows := d.rowsTo(d.wrappedWidth, d.Scroll+by+d.visible)
	d.Scroll = min(max(0, d.Scroll+by), max(0, len(rows)-d.visible))
}

// position is how far down the bottom row is, by content bytes until every
// row exists.
func (d *ContextDetail) position(bottom int) int {
	if d.formatted() {
		return 100 * min(len(d.wrapped), bottom) / max(1, len(d.wrapped))
	}
	total := max(1, int(d.Section.UTF8Bytes), len(d.Value.Text))
	offset := 0
	for _, end := range d.ends {
		offset = end.offset
		if end.row >= bottom {
			break
		}
	}
	return min(99, 100*offset/total)
}

// list is the reader's body at exactly width × height: where the content
// comes from, any warning, then the scrolled rows.
func (d *ContextDetail) list(width, height int) []string {
	sec := d.Section
	mode := "formatted"
	if d.Raw {
		mode = "raw"
	}
	facts := []string{chrome.Text(sec.Source), contextCount(sec.UTF8Bytes, "byte"), mode}
	var rows []string
	var notes []string
	switch {
	case d.Error != "":
		notes = append(notes, chrome.DefaultStyles.Error.Render(d.Error))
	case d.Value == nil:
		notes = append(notes, chrome.DefaultStyles.Faint.Render("loading prepared content…"))
	default:
		if omitted := chrome.Text(d.Value.Omitted); omitted != "" {
			notes = append(notes, chrome.DefaultStyles.Warning.Render("omitted: "+omitted))
		}
		notes = append(notes, "")
	}
	room := max(0, height-1-len(notes))
	d.visible = room
	if d.Value != nil && d.Error == "" {
		rows = d.rowsTo(max(1, width-2), d.Scroll+room)
	}
	d.Scroll = min(d.Scroll, max(0, len(rows)-room))
	if !d.complete() && d.Value != nil {
		facts = append(facts, fmt.Sprintf("loading %d/%d pages", d.loaded, d.Value.PageCount))
	}
	if len(rows) > room || !d.formatted() && d.Value != nil {
		facts = append(facts, fmt.Sprintf("%d%%", d.position(d.Scroll+room)))
	}
	head := append([]string{chrome.DefaultStyles.Faint.Render(strings.Join(facts, " · "))}, notes...)

	out := make([]string, 0, height)
	for _, line := range head {
		out = append(out, "  "+line)
	}
	for _, row := range rows[d.Scroll:min(len(rows), d.Scroll+room)] {
		out = append(out, "  "+row)
	}
	for len(out) < height {
		out = append(out, "")
	}
	return out
}

// contextRetryMsg reads a pending snapshot again.
type contextRetryMsg struct{ Gen int }

// pendingRetry is how often a pending snapshot is read again while the
// inspector shows it.
const pendingRetry = time.Second

// appendPage adds the next page to the document: the content after what came
// before, and any omission not already noted.
func (d *ContextDetail) appendPage(page daemon.ContextPage) {
	if d.Value == nil {
		whole := page
		d.Value = &whole
	} else {
		d.Value.Text += page.Text
		d.Value.PageCount = page.PageCount
		omitted := chrome.Text(d.Value.Omitted)
		for reason := range strings.SplitSeq(chrome.Text(page.Omitted), "; ") {
			if reason != "" && !strings.Contains(omitted, reason) {
				omitted = strings.TrimPrefix(omitted+"; "+reason, "; ")
				d.Value.Omitted = &omitted
			}
		}
	}
	d.loaded++
}

func retryCmd(gen int) tea.Cmd {
	return tea.Tick(pendingRetry, func(time.Time) tea.Msg { return contextRetryMsg{Gen: gen} })
}

// retrySnapshot reads a pending snapshot again while the list shows it.
func (m *Model) retrySnapshot(msg contextRetryMsg) tea.Cmd {
	if msg.Gen != m.Generation || m.Detail != nil || m.Loading || m.Snapshot == nil || m.Snapshot.State != "pending" {
		return nil
	}
	m.Loading = true
	return m.loadSnapshotCmd(m.Generation)
}

// acceptPage appends a page the open reader asked for, and asks for the next
// until the section is whole.
func (m *Model) acceptPage(msg contextPageLoadedMsg) tea.Cmd {
	if msg.Gen != m.Generation || m.Detail == nil || m.Detail.Section.ID != msg.SectionID {
		return nil
	}
	d := m.Detail
	if msg.Err != nil {
		d.Error = msg.Err.Error()
		return nil
	}
	if msg.Page != d.loaded || msg.Data == nil {
		return nil
	}
	d.appendPage(*msg.Data)
	if !d.complete() {
		return m.loadPageCmd(d.Section, d.loaded, m.Generation)
	}
	return nil
}

// readerKey scrolls through a section's content; esc returns to the
// sections.
func (m *Model) readerKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	d := m.Detail
	switch msg.String() {
	case "esc", "ctrl+c", "ctrl+d":
		m.Detail = nil
		m.Generation = screenstate.NextGeneration()
	case "r":
		d.Raw, d.Scroll = !d.Raw, 0
	case "up":
		d.scroll(-1)
	case "down":
		d.scroll(1)
	case "pgup":
		d.scroll(-max(1, d.visible))
	case "pgdown", "space":
		d.scroll(max(1, d.visible))
	case "home", "g":
		d.Scroll = 0
	case "end", "G":
		// The end needs every row: format the rest of what has arrived.
		if d.wrappedWidth > 0 {
			d.rowsTo(d.wrappedWidth, math.MaxInt)
			d.scroll(len(d.wrapped))
		}
	}
	return *m, nil
}

// wrapContextContent wraps untrusted content, stripped of terminal controls
// as upstream strips it.
func wrapContextContent(content string, width int) []string {
	return wrapRows(chrome.PlainText(content), width)
}

// wrapRows wraps text the client styled itself.
func wrapRows(text string, width int) []string {
	width = max(1, width)
	return strings.Split(ansi.Hardwrap(ansi.Wrap(text, width, " "), width, true), "\n")
}
