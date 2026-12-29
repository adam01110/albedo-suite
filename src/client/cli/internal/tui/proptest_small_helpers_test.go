package tui

// Property tests for the small suite-owned helpers: activity counting and
// labels, zoxide row merging, tool image cell fitting, cost formatting and
// notification text.

import (
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/tui/chat/transcript"
)

func propConfig(seed int64, count int) *quick.Config {
	return &quick.Config{MaxCount: count, Rand: propsSeed(seed)}
}

// --- activityLabel -------------------------------------------------------

// propLabelText composes a label from pieces a stream can carry: prose,
// escape sequences, whitespace and control runes.
func propLabelText(seed uint64, parts int) string {
	var b strings.Builder
	for i := range parts {
		switch (seed >> (4 * i)) % 8 {
		case 0:
			b.WriteString("cell title")
		case 1:
			b.WriteString(" ")
		case 2:
			b.WriteString("\t")
		case 3:
			b.WriteString("\x1b[31m")
		case 4:
			b.WriteString("\x1b]0;title\x07")
		case 5:
			b.WriteString("\n")
		case 6:
			b.WriteString("\u00e9")
		case 7:
			b.WriteString("\u0000")
		}
	}
	return b.String()
}

func TestPropActivityLabel(t *testing.T) {
	f := func(seed uint64) bool {
		parts := int(seed%5 + 1)
		name, title := propLabelText(seed, parts), propLabelText(seed>>8, parts)
		// A blank title currently yields a blank label; the deterministic
		// regression test for that finding lives with the fix.
		label := activityLabel(name, title)
		if w := ansi.StringWidth(label); w > 160 {
			return false
		}
		for _, r := range label {
			if r == '\n' || r == '\r' || unicode.IsControl(r) {
				return false
			}
		}
		return true
	}
	if err := quick.Check(f, propConfig(1, 800)); err != nil {
		t.Fatal(err)
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// --- activityCount -------------------------------------------------------

// TestPropActivityRowsBounded keeps the display at most six nonempty rows
// however many calls a session produced.
func TestPropActivityRowsBounded(t *testing.T) {
	f := func(calls int) bool {
		m := activityChat(t)
		calls = abs(calls) % 40
		for i := range calls {
			activityFinish(&m, strconv.Itoa(i), "", `{"status":"ok"}`)
		}
		rows := m.activityRows()
		if len(rows) > activityLimit {
			return false
		}
		for _, row := range rows {
			if row.Text == "" || ansi.StringWidth(row.Text) > 160 {
				return false
			}
		}
		return m.activityCount() >= len(rows)
	}
	if err := quick.Check(f, propConfig(5, 60)); err != nil {
		t.Fatal(err)
	}
}

// TestPropActivityRowsStayBoundedWhileLive keeps the six-row display while
// concurrent calls run beside a long history, newest call first.
func TestPropActivityRowsStayBoundedWhileLive(t *testing.T) {
	f := func(finished, live int) bool {
		m := activityChat(t)
		finished, live = abs(finished)%40, abs(live)%8
		for i := range finished {
			activityFinish(&m, fmt.Sprint("old", i), "done work", `{"status":"ok"}`)
		}
		for i := range live {
			activityStart(&m, fmt.Sprint("live", i), "live work")
		}
		rows := m.activityRows()
		if len(rows) > activityLimit {
			return false
		}
		// The live calls own the top rows, and the counter never undercounts them.
		shown := min(live, 3)
		for i := range shown {
			if rows[i].Text != "live work" || rows[i].Tone != ToneActive {
				t.Logf("finished=%d live=%d rows=%#v", finished, live, rows)
				return false
			}
		}
		if live > 0 && m.activityCount() < live {
			return false
		}
		return true
	}
	if err := quick.Check(f, propConfig(10, 120)); err != nil {
		t.Fatal(err)
	}
}

// --- toolImageCells ------------------------------------------------------

func TestPropToolImageCells(t *testing.T) {
	f := func(width, height, cols, rows int) bool {
		width, height = abs(width)%4000+1, abs(height)%4000+1
		cols, rows = abs(cols)%200+1, abs(rows)%40+1
		c, r := toolImageCells(width, height, cols, rows)
		if c < 1 || r < 1 || c > cols || r > rows {
			return false
		}
		// A cell is about twice as tall as wide, so c cells show c*h/(2w) rows.
		fitRows := func(c int) int {
			return max(1, (c*height+width)/(2*width))
		}
		if fitRows(cols) <= rows {
			// The whole width fits: the image keeps every column.
			return c == cols && r == fitRows(cols)
		}
		// Otherwise the image fills the box height, and the column count is
		// the pixel aspect rounded to the nearest cell.
		if r != rows {
			return false
		}
		exact := 2 * float64(r) * float64(width) / float64(height)
		return c == 1 || math.Abs(float64(c)-exact) <= 0.5+1e-9
	}
	if err := quick.Check(f, propConfig(6, 2000)); err != nil {
		t.Fatal(err)
	}
}

// --- notifyText ----------------------------------------------------------

// propNotifyText composes untrusted text from the pieces a notification
// carries: prose, OSC field separators, markup, escapes and long runs.
func propNotifyText(seed uint64, parts int) string {
	var b strings.Builder
	for i := range parts {
		switch (seed >> (3 * i)) % 9 {
		case 0:
			b.WriteString("reply done")
		case 1:
			b.WriteString(";")
		case 2:
			b.WriteString("&<>")
		case 3:
			b.WriteString("&amp;")
		case 4:
			b.WriteString("\x1b[31mred\x1b[0m")
		case 5:
			b.WriteString("\n")
		case 6:
			b.WriteString("\u00e9\u4e16")
		case 7:
			b.WriteString(strings.Repeat("wide ", 40))
		case 8:
			b.WriteString("\x00\x07")
		}
	}
	return b.String()
}

// modelNotifyText independently expresses one safe OSC 777 field: printable
// single-line text, no separator or markup characters, cut to limit cells.
func modelNotifyText(text string, limit int) string {
	text = ansi.Strip(text)
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	// Separator and markup characters become lookalikes before the cut.
	var b strings.Builder
	for _, r := range text {
		switch r {
		case ';':
			r = ','
		case '&':
			r = '\uff06'
		case '<':
			r = '\u2039'
		case '>':
			r = '\u203a'
		}
		b.WriteRune(r)
	}
	return ansi.Truncate(b.String(), limit, "…")
}

func TestPropNotifyTextIsOneSafeField(t *testing.T) {
	f := func(seed uint64, parts, limit int) bool {
		text := propNotifyText(seed, int(seed%6+1))
		limit = abs(limit)%120 + 1
		out := notifyText(text, limit)
		if out != modelNotifyText(text, limit) {
			t.Logf("text=%q limit=%d out=%q want=%q", text, limit, out, modelNotifyText(text, limit))
			return false
		}
		for _, r := range out {
			if unicode.IsControl(r) {
				return false
			}
		}
		if strings.Contains(out, "\x1b") {
			return false
		}
		if strings.ContainsAny(out, ";&<>") {
			return false
		}
		return ansi.StringWidth(out) <= limit
	}
	if err := quick.Check(f, propConfig(8, 800)); err != nil {
		t.Fatal(err)
	}
}

// --- thumbnails ----------------------------------------------------------

var propSGR = regexp.MustCompile(`^\x1b\[([0-9;]*)m`)

// propDiacriticIndex inverts kitty's row/column diacritics, so a placeholder
// grid can be read back without the writer's own ordering.
var propDiacriticIndex = func() map[rune]int {
	out := map[rune]int{}
	for i := range 512 {
		if _, ok := out[kitty.Diacritic(i)]; !ok {
			out[kitty.Diacritic(i)] = i
		}
	}
	return out
}()

// propDecodeThumbnail reads the image id and the placeholder grid back out of
// one row of placeholders.
func propDecodeThumbnail(t *testing.T, row string) (id int, cells []int, ok bool) {
	t.Helper()
	match := propSGR.FindStringSubmatch(row)
	if match == nil {
		t.Logf("no colour in %q", row)
		return 0, nil, false
	}
	var params []int
	for field := range strings.SplitSeq(match[1], ";") {
		n, err := strconv.Atoi(field)
		if err != nil {
			return 0, nil, false
		}
		params = append(params, n)
	}
	switch {
	case len(params) == 3 && params[0] == 38 && params[1] == 5:
		id = params[2]
	case len(params) == 5 && params[0] == 38 && params[1] == 2:
		id = params[2]<<16 | params[3]<<8 | params[4]
	default:
		t.Logf("unexpected colour params %v", params)
		return 0, nil, false
	}
	runes := []rune(row[len(match[0]):])
	runes = runes[:len(runes)-len([]rune(ansi.Style{}.ForegroundColor(nil).String()))]
	for i := 0; i+2 < len(runes); i += 3 {
		if runes[i] != kitty.Placeholder {
			return 0, nil, false
		}
		r, okr := propDiacriticIndex[runes[i+1]]
		c, okc := propDiacriticIndex[runes[i+2]]
		if !okr || !okc {
			return 0, nil, false
		}
		cells = append(cells, r<<8|c)
	}
	return id, cells, true
}

// TestPropPlaceholderRowsEncodeImage keeps every placeholder row pointing at
// the thumbnail's own id, with one placeholder per cell.
func TestPropPlaceholderRowsEncodeImage(t *testing.T) {
	f := func(id, cols, rows int) bool {
		cols, rows = abs(cols)%6+1, abs(rows)%5+1
		id = abs(id)%0xffffff + 1
		thumb := thumbnail{id: id, cols: cols, rows: rows}
		out := placeholderRows(thumb)
		if len(out) != rows {
			return false
		}
		for r, row := range out {
			gotID, cells, ok := propDecodeThumbnail(t, row)
			if !ok || gotID != id {
				t.Logf("id=%d cols=%d rows=%d row=%q decoded=%d ok=%v", id, cols, rows, row, gotID, ok)
				return false
			}
			if len(cells) != cols {
				t.Logf("id=%d cols=%d row %d has %d cells", id, cols, r, len(cells))
				return false
			}
			for c, cell := range cells {
				if cell != r<<8|c {
					t.Logf("id=%d row %d cell %d decodes as %#x", id, r, c, cell)
					return false
				}
			}
		}
		return true
	}
	if err := quick.Check(f, propConfig(17, 400)); err != nil {
		t.Fatal(err)
	}
}

// --- Compact -------------------------------------------------------------

// TestPropCompactKeepsImageTools keeps a tool call that carried images in the
// transcript, whatever the display flags say.
func TestPropCompactKeepsImageTools(t *testing.T) {
	kinds := []transcript.EntryKind{transcript.EntryTool, transcript.EntryUser, transcript.EntryAssistant, transcript.EntryNote, transcript.EntryShell, transcript.EntryThinking}
	f := func(kindIndex, images int, tools, other bool) bool {
		entry := transcript.Entry{Kind: kinds[abs(kindIndex)%len(kinds)]}
		for i := range abs(images) % 4 {
			entry.Images = append(entry.Images, daemon.ImageMetadata{Reference: fmt.Sprint("/sessions/s/history/e/image-", i+1)})
		}
		flags := transcript.DisplayFlags{Tools: tools}
		_ = other
		compact := transcript.Compact(entry, flags)
		if entry.Kind == transcript.EntryTool && len(entry.Images) > 0 && compact {
			t.Logf("tool entry with %d images compacted", len(entry.Images))
			return false
		}
		if entry.Kind == transcript.EntryTool && len(entry.Images) == 0 && compact != !tools {
			t.Logf("image-free tool entry: compact=%v tools=%v", compact, tools)
			return false
		}
		return true
	}
	if err := quick.Check(f, propConfig(18, 400)); err != nil {
		t.Fatal(err)
	}
}

// --- stream images -------------------------------------------------------

func propImages(seed uint64) []daemon.ImageMetadata {
	var images []daemon.ImageMetadata
	for i := range seed % 4 {
		images = append(images, daemon.ImageMetadata{
			MimeType: fmt.Sprint("image/", seed%2),
			Width:    int(seed%97) + 1, Height: int((seed>>7)%89) + 1, Bytes: int((seed>>13)%1000) + 1,
			Reference: fmt.Sprint("/sessions/s/history/entry", i, "/image-", i+1),
		})
	}
	return images
}

// TestPropStreamImagesReachEntries keeps a call's images on its entry, in
// order, and keeps a replayed event from disturbing live status.
func TestPropStreamImagesReachEntries(t *testing.T) {
	f := func(seed uint64) bool {
		m := activityChat(t)
		userImages := propImages(seed)
		activityEvent(&m, daemon.StreamEvent{Type: daemon.EventUser, EntryID: "user", Source: "chat", Text: "go", Images: userImages})
		toolImages := propImages(seed >> 3)
		activityFinish2(&m, "call", toolImages)
		var user, tool *transcript.Entry
		for i := range m.History.Entries() {
			entry := &m.History.Entries()[i]
			switch entry.Kind {
			case transcript.EntryUser:
				user = entry
			case transcript.EntryTool:
				tool = entry
			case transcript.EntryAssistant, transcript.EntryThinking, transcript.EntryShell, transcript.EntryNote, transcript.EntryError, transcript.EntryCompacted, transcript.EntryTurnEnd, transcript.EntryStarted:
			}
		}
		if user == nil || tool == nil {
			return false
		}
		if !reflect.DeepEqual(user.Images, userImages) || !reflect.DeepEqual(tool.Images, toolImages) {
			t.Logf("user %v want %v, tool %v want %v", user.Images, userImages, tool.Images, toolImages)
			return false
		}
		// A replayed event for the same entry replaces its images.
		replayed := propImages(seed >> 6)
		activityEvent(&m, daemon.StreamEvent{
			Type: daemon.EventTool, EntryID: tool.ID, ToolName: tool.ToolName,
			ToolResult: tool.ToolResult, Images: replayed, Replayed: true,
		})
		if !reflect.DeepEqual(m.History.Entries()[m.History.Find(tool.ID)].Images, replayed) {
			t.Logf("replayed images not applied")
			return false
		}
		// Replayed events elsewhere in the stream leave the live turn alone.
		activityStart(&m, "live", "live work")
		m.Stopped, m.Stopping, m.TurnFailed = true, true, true
		m.settledToolLabel, m.ThoughtProgressText = "settled", "thinking"
		before := struct {
			status   daemon.AgentStatus
			order    []string
			stopped  bool
			stopping bool
			failed   bool
			label    string
			thought  string
		}{m.Status, append([]string{}, m.progressOrder...), m.Stopped, m.Stopping, m.TurnFailed, m.settledToolLabel, m.ThoughtProgressText}
		old := []daemon.StreamEvent{
			{Type: daemon.EventTurnCompleted, Outcome: daemon.OutcomeFailed},
			{Type: daemon.EventError, Text: "boom"},
			{Type: daemon.EventInterrupted},
			{Type: daemon.EventMessage, Text: "reply"},
			{Type: daemon.EventUser, Source: "chat", Text: "more"},
			{Type: daemon.EventToolProgress},
		}
		event := old[int(seed>>9)%len(old)]
		event.Replayed = true
		activityEvent(&m, event)
		if !reflect.DeepEqual(m.Status, before.status) || !slices.Equal(m.progressOrder, before.order) ||
			m.Stopped != before.stopped || m.Stopping != before.stopping || m.TurnFailed != before.failed ||
			m.settledToolLabel != before.label || m.ThoughtProgressText != before.thought {
			t.Logf("replayed %s disturbed live state: %+v vs %+v", event.Type, m.Status, before.status)
			return false
		}
		return true
	}
	if err := quick.Check(f, propConfig(19, 200)); err != nil {
		t.Fatal(err)
	}
}

// activityFinish2 is activityFinish with images.
func activityFinish2(m *ChatModel, id string, images []daemon.ImageMetadata) {
	activityEvent(m, daemon.StreamEvent{
		Type: daemon.EventTool, EntryID: "tool-" + id, ProgressCallID: id, ToolName: "python",
		ToolTitle: "work", ToolResult: `{"status":"ok"}`, Images: images,
	})
}

// --- tool image selection ------------------------------------------------

// propToolImages builds a history from the generated kinds and image counts.
func propToolImages(kinds, counts []int, seed uint64) *transcript.BoundedHistory {
	history := transcript.NewBoundedHistory(500, 1<<20)
	kindsOf := []transcript.EntryKind{transcript.EntryTool, transcript.EntryUser, transcript.EntryAssistant, transcript.EntryNote}
	for i, count := range counts {
		entry := transcript.Entry{ID: fmt.Sprint("entry-", i), Kind: kindsOf[abs(kinds[i%len(kinds)])%len(kindsOf)]}
		for j := range abs(count) % 4 {
			ref := ""
			if (seed>>uint(i+j))%5 != 0 {
				// A small ref domain makes duplicates and ordering observable.
				ref = fmt.Sprint("/sessions/s/history/entry", (i+j)%6, "/image-", (i*j)%3+1)
			}
			entry.Images = append(entry.Images, daemon.ImageMetadata{
				Reference: ref,
				Width:     int((seed>>uint(i*2+j))%90) + 1, Height: int((seed>>uint(i*3+j))%70) + 1,
			})
		}
		history.Append(entry)
	}
	return history
}

// propSelectModel is the model: expanded entries newest first, then the rest
// newest first, each image once, empty references skipped, at most 24.
func propSelectModel(history *transcript.BoundedHistory, open map[string]bool) []string {
	var order []string
	seen := map[string]bool{}
	entries := history.Entries()
	add := func(entry transcript.Entry) {
		if entry.Kind != transcript.EntryTool && entry.Kind != transcript.EntryUser {
			return
		}
		for _, image := range entry.Images {
			if image.Reference == "" || len(order) >= maxToolImagePreviews || seen[image.Reference] {
				continue
			}
			seen[image.Reference] = true
			order = append(order, image.Reference)
		}
	}
	for _, entrie := range slices.Backward(entries) {
		if len(entrie.Images) > 0 && open[transcript.EntryKey(entrie)] {
			add(entrie)
		}
	}
	for _, entrie := range slices.Backward(entries) {
		add(entrie)
	}
	return order
}

func propSelect(t *testing.T, history *transcript.BoundedHistory, open map[string]bool, width int) []string {
	t.Helper()
	m := activityChat(t)
	m.History = history
	for key, expanded := range open {
		if expanded {
			m.Renderer = m.Renderer.Toggle(key)
		}
	}
	m.Renderer, _ = m.Renderer.FitBody(width)
	selection := m.selectToolImages()
	refs := make([]string, len(selection.order))
	copy(refs, selection.order)
	if len(selection.wanted) != len(selection.order) {
		t.Fatalf("wanted %d refs but order lists %d", len(selection.wanted), len(selection.order))
	}
	for _, ref := range selection.order {
		if _, ok := selection.wanted[ref]; !ok {
			t.Fatalf("order names %q that wanted lacks", ref)
		}
	}
	return refs
}

// TestPropToolImageSelection keeps the retained previews equal to the model.
func TestPropToolImageSelection(t *testing.T) {
	f := func(seed uint64, expanded []int) bool {
		counts := make([]int, int(seed%6)+1)
		kinds := make([]int, len(counts))
		for i := range counts {
			counts[i] = int((seed >> uint(2*i)) % 4)
			kinds[i] = int((seed >> uint(2*i+1)) % 4)
		}
		history := propToolImages(kinds, counts, seed)
		open := map[string]bool{}
		for i, entry := range history.Entries() {
			if i < len(expanded) && abs(expanded[i])%2 == 0 {
				open[transcript.EntryKey(entry)] = true
			}
		}
		got := propSelect(t, history, open, 80)
		want := propSelectModel(history, open)
		if !slices.Equal(got, want) {
			t.Logf("expanded=%v entries=%d got=%v want=%v", open, len(history.Entries()), got, want)
			return false
		}
		return true
	}
	if err := quick.Check(f, propConfig(20, 300)); err != nil {
		t.Fatal(err)
	}
}

// TestPropToolImageSelectionCap keeps the selection at 24 previews, in visit
// order.
func TestPropToolImageSelectionCap(t *testing.T) {
	f := func(perEntry, entries int) bool {
		// Counts differ per entry so the 24th preview lands inside an entry
		// with images to spare, where the in-entry guard is what stops it.
		entries = abs(entries)%6 + 5
		history := transcript.NewBoundedHistory(500, 1<<20)
		for i := range entries {
			entry := transcript.Entry{ID: fmt.Sprint("entry-", i), Kind: transcript.EntryTool}
			for j := range abs(perEntry+i)%4 + 1 {
				entry.Images = append(entry.Images, daemon.ImageMetadata{Reference: fmt.Sprint("/sessions/s/history/entry", i, "/image-", j+1)})
			}
			history.Append(entry)
		}
		got := propSelect(t, history, map[string]bool{}, 80)
		want := propSelectModel(history, map[string]bool{})
		if len(got) > maxToolImagePreviews || !slices.Equal(got, want) {
			t.Logf("entries=%d perEntry=%d got %d want %d", entries, perEntry, len(got), len(want))
			return false
		}
		return true
	}
	if err := quick.Check(f, propConfig(21, 200)); err != nil {
		t.Fatal(err)
	}
}

// TestPropToolImageSelectionCache keeps the cached selection in step with the
// history and the open set, including in-place edits of that set.
func TestPropToolImageSelectionCache(t *testing.T) {
	f := func(seed uint64, prepend, expand bool) bool {
		history := propToolImages([]int{0, 1, 0}, []int{2, 2, 2}, seed)
		open := map[string]bool{}
		m := activityChat(t)
		m.History = history
		m.Renderer, _ = m.Renderer.FitBody(80)
		selection := m.selectToolImages()
		if again := m.selectToolImages(); again != selection {
			t.Logf("unchanged history rebuilt the selection")
			return false
		}
		check := func(step string) bool {
			selection := m.selectToolImages()
			want := propSelectModel(history, open)
			if !slices.Equal(selection.order, want) || len(selection.wanted) != len(want) {
				t.Logf("%s: got %v want %v", step, selection.order, want)
				return false
			}
			return true
		}
		if prepend {
			older := transcript.Entry{ID: "older", Kind: transcript.EntryTool}
			for j := range 2 {
				older.Images = append(older.Images, daemon.ImageMetadata{Reference: fmt.Sprint("/sessions/s/history/older/image-", j+1)})
			}
			history.Prepend([]transcript.Entry{older})
			if !check("prepend") {
				return false
			}
		}
		if expand {
			// Expanding an entry replaces the renderer's open set, which must
			// invalidate the cached selection.
			for _, entry := range history.Entries() {
				if entry.Kind == transcript.EntryTool && !open[transcript.EntryKey(entry)] {
					open[transcript.EntryKey(entry)] = true
					m.Renderer = m.Renderer.Toggle(transcript.EntryKey(entry))
					break
				}
			}
			if !check("expand") {
				return false
			}
		}
		return true
	}
	if err := quick.Check(f, propConfig(22, 150)); err != nil {
		t.Fatal(err)
	}
}
