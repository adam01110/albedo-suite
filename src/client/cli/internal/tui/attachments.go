package tui

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/platform/component"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/terminalclient/clipboard"
	"albedo/cli/internal/terminalclient/media"
	"albedo/cli/internal/tui/chat/transcript"
	"albedo/cli/internal/tui/screens/screenstate"
	"albedo/cli/internal/webui"
)

const (
	// MaxPromptImages is how many images one prompt may attach.
	MaxPromptImages = 10
	// MaxMessageBytes is what one prompt's attachments may carry together.
	MaxMessageBytes = 20 * 1024 * 1024
	// A paste longer than either collapses into a marker.
	collapseLines = 10
	collapseChars = 1000
)

var (
	imageMarker = regexp.MustCompile(`\[(?:Image|Audio|Video) #(\d+)\]`)
	pasteMarker = regexp.MustCompile(`\[Paste #(\d+)(?:, [^\]\n]*)?\]`)
	// anyMarker is what one backspace or delete removes whole.
	anyMarker = regexp.MustCompile(`\[(?:Image|Audio|Video|Paste) #\d+(?:, [^\]\n]*)?\]`)
)

// markerKind says how one kind of attachment is marked in the prompt.
type markerKind[T pastedImage | string] interface {
	pattern() *regexp.Regexp
	marker(n int, item T) string
}

// pastedImage is an image in the composer and, when the terminal shows
// them, its thumbnail.
type pastedImage struct {
	daemon.ImageAttachment

	thumb *thumbnail
}

// unseen wraps images restored from a sent prompt, whose thumbnails the
// terminal may no longer hold.
func unseen(images []daemon.ImageAttachment) []pastedImage {
	pasted := make([]pastedImage, len(images))
	for i, image := range images {
		pasted[i] = pastedImage{ImageAttachment: image}
	}
	return pasted
}

type imageKind struct{}

func (imageKind) pattern() *regexp.Regexp { return imageMarker }

func (imageKind) marker(n int, image pastedImage) string {
	word := "Image"
	switch kind, _, _ := strings.Cut(string(image.MimeType), "/"); kind {
	case "audio":
		word = "Audio"
	case "video":
		word = "Video"
	}
	return "[" + word + " #" + strconv.Itoa(n) + "]"
}

type pasteKind struct{}

func (pasteKind) pattern() *regexp.Regexp { return pasteMarker }

func (pasteKind) marker(n int, text string) string {
	if lines := strings.Count(text, "\n") + 1; lines > collapseLines {
		return "[Paste #" + strconv.Itoa(n) + ", +" + strconv.Itoa(lines) + " lines]"
	}
	return "[Paste #" + strconv.Itoa(n) + ", " + strconv.Itoa(len([]rune(text))) + " chars]"
}

// attachments holds what was pasted into the composer under the number its
// marker carries. Deleting a marker drops its item from the prompt.
type attachments[T pastedImage | string, K markerKind[T]] struct {
	byNumber map[int]T
	next     int
	kind     K
}

type (
	promptImages = attachments[pastedImage, imageKind]
	promptPastes = attachments[string, pasteKind]
)

// attachmentBytes is what the prompt's pictures and clips carry together.
func attachmentBytes(images []pastedImage) int {
	total := 0
	for _, image := range images {
		total += image.Bytes
	}
	return total
}

// collapses reports whether pasted text is long enough to become a marker.
func collapses(text string) bool {
	return strings.Count(text, "\n") >= collapseLines || len([]rune(text)) > collapseChars
}

// add keeps item and returns the marker to insert at the cursor.
func (a *attachments[T, K]) add(item T) string {
	if a.byNumber == nil {
		a.byNumber = make(map[int]T)
	}
	a.next++
	a.byNumber[a.next] = item
	return a.kind.marker(a.next, item)
}

// restore replaces the items with ones numbered 1..n, as a resolved prompt
// marks them.
func (a *attachments[T, K]) restore(items []T) {
	a.byNumber, a.next = nil, 0
	for _, item := range items {
		a.add(item)
	}
}

// adopt keeps items numbered after the ones held and returns text, whose
// markers number them 1..n, renumbered to match.
func (a *attachments[T, K]) adopt(text string, items []T) string {
	offset := a.next
	for _, item := range items {
		a.add(item)
	}
	pattern := a.kind.pattern()
	return pattern.ReplaceAllStringFunc(text, func(marker string) string {
		n, _ := strconv.Atoi(pattern.FindStringSubmatch(marker)[1])
		if n < 1 || n > len(items) {
			return marker
		}
		return a.kind.marker(offset+n, items[n-1])
	})
}

// referenced returns the numbers of the items text still marks, in reading
// order, each once.
func (a attachments[T, K]) referenced(text string) []int {
	var numbers []int
	seen := make(map[int]bool)
	for _, match := range a.kind.pattern().FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(match[1])
		if _, ok := a.byNumber[n]; ok && !seen[n] {
			seen[n] = true
			numbers = append(numbers, n)
		}
	}
	return numbers
}

// resolve numbers the marked items 1..n in reading order and returns the
// text with its markers renumbered to match, and the items in that order.
// Markers for numbers never pasted stay as typed.
func (a attachments[T, K]) resolve(text string) (string, []T) {
	numbers := a.referenced(text)
	renumbered := make(map[int]int, len(numbers))
	items := make([]T, len(numbers))
	for i, n := range numbers {
		renumbered[n] = i + 1
		items[i] = a.byNumber[n]
	}
	pattern := a.kind.pattern()
	text = pattern.ReplaceAllStringFunc(text, func(marker string) string {
		n, _ := strconv.Atoi(pattern.FindStringSubmatch(marker)[1])
		if to, ok := renumbered[n]; ok {
			return a.kind.marker(to, a.byNumber[n])
		}
		return marker
	})
	return text, items
}

// markerSpan returns the rune span of the marker in line that a backspace at
// col (backward) or a delete at col (forward) would cut into.
func markerSpan(line []rune, col int, backward bool) (int, int, bool) {
	text := string(line)
	for _, span := range anyMarker.FindAllStringIndex(text, -1) {
		start := len([]rune(text[:span[0]]))
		end := start + len([]rune(text[span[0]:span[1]]))
		if backward && start < col && col <= end || !backward && start <= col && col < end {
			return start, end, true
		}
	}
	return 0, 0, false
}

// chipRows is the height of the strip of cards above the composer: the
// thumbnail area and a border above and below it.
const chipRows = thumbRows + 2

// chip is one card of the strip: a title naming its marker, up to thumbRows
// lines of content, and a caption.
type chip struct {
	title, caption string
	content        []string
}

// chips are the attachments the composer still marks, in reading order.
func (m *ChatModel) chips() []chip {
	var chips []chip
	seen := make(map[string]bool)
	for _, match := range anyMarker.FindAllString(m.TextArea.Value(), -1) {
		if seen[match] {
			continue
		}
		seen[match] = true
		if found := imageMarker.FindStringSubmatch(match); found != nil {
			n, _ := strconv.Atoi(found[1])
			if image, ok := m.Images.byNumber[n]; ok {
				chips = append(chips, m.imageChip(n, image))
			}
		} else if found := pasteMarker.FindStringSubmatch(match); found != nil {
			n, _ := strconv.Atoi(found[1])
			if text, ok := m.Pastes.byNumber[n]; ok {
				chips = append(chips, m.pasteChip(n, text))
			}
		}
	}
	return chips
}

func (m *ChatModel) imageChip(n int, image pastedImage) chip {
	kind, caption := "image", fmt.Sprintf("%d×%d", image.Width, image.Height)
	// a clip has no picture or dimensions. it shows its mime type.
	if clip, _, found := strings.Cut(string(image.MimeType), "/"); found && clip != "image" {
		kind, caption = clip, string(image.MimeType)
	}
	content := []string{"", chrome.DefaultStyles.Faint.Render(kind)}
	if image.thumb != nil {
		content = placeholderRows(*image.thumb)
	}
	return chip{
		title:   kind + " #" + strconv.Itoa(n),
		caption: caption,
		content: content,
	}
}

func (m *ChatModel) pasteChip(n int, text string) chip {
	lines := strings.Split(text, "\n")
	caption := "+" + strconv.Itoa(len(lines)) + " lines"
	if len(lines) <= collapseLines {
		caption = strconv.Itoa(len([]rune(text))) + " chars"
	}
	content := make([]string, 0, thumbRows)
	for _, line := range lines[:min(len(lines), thumbRows)] {
		line = ansi.Truncate(strings.ReplaceAll(line, "\t", "  "), thumbCols, "")
		// padded to the full width, so the card keeps the lines left-aligned
		content = append(content, chrome.DefaultStyles.Faint.Render(line+strings.Repeat(" ", thumbCols-ansi.StringWidth(line))))
	}
	return chip{title: "paste #" + strconv.Itoa(n), caption: caption, content: content}
}

// chipStrip lays the chips out side by side within width, chipRows rows
// high, or returns nil when there are none. Cards that do not fit are
// counted at the end instead.
func (m *ChatModel) chipStrip(width int) []string {
	chips := m.chips()
	if len(chips) == 0 {
		return nil
	}
	const cardWidth = thumbCols + 2
	shown := min(len(chips), (width+1)/(cardWidth+1))
	if shown < len(chips) && shown*(cardWidth+1)+len("+99") > width {
		shown-- // room for the count of the rest
	}
	rows := make([]string, chipRows)
	for i, c := range chips[:max(0, shown)] {
		for r, line := range m.card(c) {
			rows[r] += strings.Repeat(" ", min(i, 1)) + line
		}
	}
	if hidden := len(chips) - max(0, shown); hidden > 0 {
		rows[chipRows/2] += chrome.DefaultStyles.Faint.Render(" +" + strconv.Itoa(hidden))
	}
	return rows
}

// card draws c in a rounded border thumbCols+2 cells wide, its content
// centred, its title on the top edge and its caption on the bottom one.
func (m *ChatModel) card(c chip) []string {
	edge := func(left, label, right string) string {
		label = ansi.Truncate(label, thumbCols-2, "…")
		fill := thumbCols - ansi.StringWidth(label) - 2
		return chrome.DefaultStyles.Decor.Render(left+strings.Repeat("─", fill-fill/2)+" ") +
			chrome.DefaultStyles.Muted.Render(label) +
			chrome.DefaultStyles.Decor.Render(" "+strings.Repeat("─", fill/2)+right)
	}
	side := chrome.DefaultStyles.Decor.Render("│")
	rows := []string{edge("╭", c.title, "╮")}
	top := (thumbRows - len(c.content)) / 2
	for r := range thumbRows {
		line := ""
		if r >= top && r-top < len(c.content) {
			line = c.content[r-top]
		}
		pad := thumbCols - ansi.StringWidth(line)
		rows = append(rows, side+strings.Repeat(" ", pad/2)+line+strings.Repeat(" ", pad-pad/2)+side)
	}
	return append(rows, edge("╰", c.caption, "╯"))
}

// A chip's thumbnail area, in cells. Cells are taken to be twice as tall as
// they are wide.
const (
	thumbCols = 12
	thumbRows = 4
	// thumbPixels bounds the longer edge of what is sent to the terminal.
	thumbPixels = 240
)

// thumbnail is an image the terminal holds under id, shown in cols x rows
// cells by writing its Unicode placeholders.
type thumbnail struct {
	id, cols, rows int
}

// graphics is how kitty images reach this terminal: supported when it shows
// them through Unicode placeholders, wrapped when tmux sits in between.
type graphics struct {
	supported, wrapped bool
	// hint explains why a terminal that could show thumbnails does not.
	hint string
}

type tmuxProbe struct {
	clientTerm  func() string
	passthrough func() string
}

var terminalGraphics = sync.OnceValue(func() graphics {
	run := func(cmd *exec.Cmd) string {
		out, _ := cmd.Output()
		return strings.TrimSpace(string(out))
	}
	return detectGraphics(os.Getenv, tmuxProbe{
		clientTerm: func() string {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			return run(exec.CommandContext(ctx, "tmux", "display-message", "-p", "#{client_termname}"))
		},
		passthrough: func() string {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			return run(exec.CommandContext(ctx, "tmux", "show-options", "-gv", "allow-passthrough"))
		},
	})
})

// detectGraphics reads the terminal from the environment, and through tmux
// the terminal of the client attached to it.
func detectGraphics(getenv func(string) string, tmux tmuxProbe) graphics {
	if getenv("TMUX") == "" {
		return graphics{supported: placeholderTerminal(getenv("TERM"), getenv("TERM_PROGRAM")) || getenv("KITTY_WINDOW_ID") != ""}
	}
	if !placeholderTerminal(tmux.clientTerm(), "") {
		return graphics{}
	}
	switch tmux.passthrough() {
	case "on", "all":
		return graphics{supported: true, wrapped: true}
	}
	return graphics{hint: "image thumbnails need tmux's allow-passthrough: set -g allow-passthrough on"}
}

// placeholderTerminal reports a terminal known to draw kitty images through
// Unicode placeholders.
func placeholderTerminal(term, program string) bool {
	return strings.Contains(term, "kitty") || strings.Contains(term, "ghostty") || program == "ghostty"
}

// thumbnailIDs numbers transmitted images 16..255: the id travels as a
// placeholder's 256-colour foreground, and the renderer may rewrite the first
// sixteen as basic colours. A reused id replaces a long-gone image.
var thumbnailIDs atomic.Uint32

// transmitThumbnail decodes image, scales it down, and returns the escape
// sequence that hands it to the terminal, with where it will be shown. It
// returns false for a terminal without placeholders or an image it cannot
// decode (WebP).
func transmitThumbnail(g graphics, attachment daemon.ImageAttachment) (thumbnail, string, bool) {
	if !g.supported {
		return thumbnail{}, "", false
	}
	data, err := base64.StdEncoding.DecodeString(attachment.Data)
	if err != nil {
		return thumbnail{}, "", false
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return thumbnail{}, "", false
	}
	cols, rows := thumbnailCells(decoded.Bounds().Dx(), decoded.Bounds().Dy())
	thumb := thumbnail{id: 16 + int(thumbnailIDs.Add(1)-1)%240, cols: cols, rows: rows}
	options := &kitty.Options{
		Action: kitty.TransmitAndPut, Transmission: kitty.Direct, Format: kitty.PNG, Quiet: 2,
		ID: thumb.id, VirtualPlacement: true, Columns: cols, Rows: rows, Chunk: true,
	}
	if g.wrapped {
		options.ChunkFormatter = ansi.TmuxPassthrough
	}
	var seq strings.Builder
	if err := kitty.EncodeGraphics(&seq, shrink(decoded, thumbPixels), options); err != nil {
		return thumbnail{}, "", false
	}
	return thumb, seq.String(), true
}

// thumbnailCells fits a width x height pixel image into the thumbnail area.
func thumbnailCells(width, height int) (int, int) {
	if width <= 0 || height <= 0 {
		return thumbCols, thumbRows
	}
	// a cell is about twice as tall as wide: rows = cols * height / width / 2
	rows := max(1, (thumbCols*height+width)/(2*width))
	if rows <= thumbRows {
		return thumbCols, rows
	}
	return max(1, min(thumbCols, (2*thumbRows*width+height/2)/height)), thumbRows
}

// shrink scales img so its longer edge is at most edge pixels, sampling the
// nearest source pixel.
func shrink(img image.Image, edge int) image.Image {
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= edge && height <= edge {
		return img
	}
	scaledW, scaledH := edge, max(1, height*edge/width)
	if height > width {
		scaledW, scaledH = max(1, width*edge/height), edge
	}
	out := image.NewRGBA(image.Rect(0, 0, scaledW, scaledH))
	for y := range scaledH {
		for x := range scaledW {
			out.Set(x, y, img.At(bounds.Min.X+x*width/scaledW, bounds.Min.Y+y*height/scaledH))
		}
	}
	return out
}

// placeholderRows are the cells that draw thumb: each one the placeholder
// character with its row and column as diacritics. Their foreground names
// the image rather than a colour, so it comes from the id, not the theme.
func placeholderRows(thumb thumbnail) []string {
	image := ansi.Style{}.ForegroundColor(ansi.IndexedColor(uint8(thumb.id & 0xff))).String()
	if thumb.id >= 256 {
		image = ansi.Style{}.ForegroundColor(ansi.RGBColor{R: uint8(thumb.id >> 16 & 0xff), G: uint8(thumb.id >> 8 & 0xff), B: uint8(thumb.id & 0xff)}).String()
	}
	reset := ansi.Style{}.ForegroundColor(nil).String()
	rows := make([]string, thumb.rows)
	for r := range rows {
		var row strings.Builder
		row.WriteString(image)
		for c := range thumb.cols {
			row.WriteRune(kitty.Placeholder)
			row.WriteRune(kitty.Diacritic(r))
			row.WriteRune(kitty.Diacritic(c))
		}
		row.WriteString(reset)
		rows[r] = row.String()
	}
	return rows
}

type ClipboardImagePastedMsg struct {
	Err        error
	Image      *daemon.ImageAttachment
	SessionID  string
	Generation int64
	// thumb is set once transmit has handed the image to the terminal.
	thumb    *thumbnail
	transmit string
	// hint says why the terminal shows no thumbnail when a setting would fix it.
	hint string
}

func PasteClipboardImageCmd(sessionID string, gen int64) tea.Cmd {
	return func() tea.Msg {
		if pasted, ok := pasteClipboardFile(sessionID, gen); ok {
			return pasted
		}
		if !clipboard.HasImage() {
			return ClipboardImagePastedMsg{SessionID: sessionID, Generation: gen}
		}
		img, err := clipboard.ReadImage()
		return clipboardImagePasted(sessionID, gen, img, err)
	}
}

// over ssh this reads the host's clipboard, not the one you copied on.
func pasteClipboardFile(sessionID string, gen int64) (ClipboardImagePastedMsg, bool) {
	if clipboard.IsRemote() {
		return ClipboardImagePastedMsg{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	path := clipboard.File(ctx)
	if path == "" {
		return ClipboardImagePastedMsg{}, false
	}
	img, err := media.ReadFile(path)
	return clipboardImagePasted(sessionID, gen, img, err), true
}

func clipboardImagePasted(sessionID string, gen int64, img *daemon.ImageAttachment, err error) ClipboardImagePastedMsg {
	msg := ClipboardImagePastedMsg{SessionID: sessionID, Generation: gen, Image: img, Err: err}
	// a clip has width 0 and no picture to thumbnail.
	if img != nil && img.Width > 0 {
		g := terminalGraphics()
		if thumb, transmit, ok := transmitThumbnail(g, *img); ok {
			msg.thumb, msg.transmit = &thumb, transmit
		}
		msg.hint = g.hint
	}
	return msg
}

// kittyClipboardMode is the DEC private mode a terminal reports (DECRQM) when it
// implements the kitty clipboard protocol and its paste events.
const kittyClipboardMode ansi.DECMode = 5522

// A local terminal answers the probe within milliseconds. Terminals that never
// answer fall back to the environment, so waiting longer buys nothing.
const clipboardProbeTimeout = 500 * time.Millisecond

type terminalClipboardProbeTimeoutMsg struct {
	SessionID  string
	ID         string
	Generation int64
}

// pasteImage asks the terminal whether it can hand over its clipboard, because
// that terminal, not this machine, holds what the user copied: over ssh, mosh,
// or an attach from another device the two differ. A terminal that does not
// answer is trusted to be local unless the environment says otherwise.
func (m *ChatModel) pasteImage() tea.Cmd {
	id := newClipboardID()
	if !m.terminalClipboard.Begin(id, true) {
		return nil
	}
	timeout := terminalClipboardProbeTimeoutMsg{m.SessionID, id, m.Generation}
	return tea.Batch(
		terminalRaw(ansi.RequestMode(kittyClipboardMode)),
		tea.Tick(clipboardProbeTimeout, func(time.Time) tea.Msg { return timeout }),
	)
}

func (m *ChatModel) finishClipboardProbe(supported bool) tea.Cmd {
	m.terminalClipboard.Reset()
	if supported || clipboard.IsRemote() {
		return m.readTerminalClipboard()
	}
	return PasteClipboardImageCmd(m.SessionID, m.Generation)
}

func newClipboardID() string { return fmt.Sprintf("albedo-%d", screenstate.NextGeneration()) }

func terminalRaw(sequence string) tea.Cmd {
	if os.Getenv("TMUX") != "" {
		sequence = ansi.TmuxPassthrough(sequence)
	}
	return tea.Raw(sequence)
}

type terminalClipboardTimeoutMsg struct {
	SessionID  string
	ID         string
	Generation int64
}

func (m *ChatModel) readTerminalClipboard() tea.Cmd {
	id := newClipboardID()
	if !m.terminalClipboard.Begin(id, false) {
		return nil
	}
	request := "\x1b]5522;type=read:id=" + id + ";" +
		base64.StdEncoding.EncodeToString([]byte("image/png image/jpeg")) + "\x1b\\"
	timeout := terminalClipboardTimeoutMsg{m.SessionID, id, m.Generation}
	return tea.Batch(terminalRaw(request), tea.Tick(30*time.Second, func(time.Time) tea.Msg { return timeout }))
}

func (m *ChatModel) handleTerminalClipboard(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case terminalClipboardProbeTimeoutMsg:
		return m.handleClipboardProbeTimeout(msg), true
	case tea.ModeReportMsg:
		return m.handleClipboardModeReport(msg)
	case terminalClipboardTimeoutMsg:
		return m.handleClipboardReadTimeout(msg), true
	case uv.UnknownOscEvent:
		return m.handleTerminalClipboardOSC(msg)
	}
	return nil, false
}

func (m *ChatModel) handleClipboardProbeTimeout(msg terminalClipboardProbeTimeoutMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation || !m.terminalClipboard.Matches(msg.ID) || !m.terminalClipboard.Probing() {
		return nil
	}
	return m.finishClipboardProbe(false)
}

func (m *ChatModel) handleClipboardModeReport(msg tea.ModeReportMsg) (tea.Cmd, bool) {
	if msg.Mode != kittyClipboardMode {
		return nil, false
	}
	if !m.terminalClipboard.Probing() {
		return nil, true
	}
	switch msg.Value {
	case ansi.ModeSet, ansi.ModeReset, ansi.ModePermanentlySet:
		return m.finishClipboardProbe(true), true
	case ansi.ModeNotRecognized, ansi.ModePermanentlyReset:
		return m.finishClipboardProbe(false), true
	}
	return m.finishClipboardProbe(false), true
}

func (m *ChatModel) handleClipboardReadTimeout(msg terminalClipboardTimeoutMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation || !m.terminalClipboard.Matches(msg.ID) {
		return nil
	}
	err := errors.New("image paste timed out; use a terminal with OSC 5522 support (such as kitty) " +
		"and allow clipboard reads; in tmux, set -g allow-passthrough on")
	return m.finishTerminalClipboard(err)
}

func (m *ChatModel) handleTerminalClipboardOSC(msg uv.UnknownOscEvent) (tea.Cmd, bool) {
	handled, done, err := m.terminalClipboard.Accept(string(msg))
	if done {
		return m.finishTerminalClipboard(err), handled
	}
	return nil, handled
}

func (m *ChatModel) finishTerminalClipboard(err error) tea.Cmd {
	data := m.terminalClipboard.Take()
	sessionID, gen := m.SessionID, m.Generation
	return func() tea.Msg {
		if err != nil {
			return clipboardImagePasted(sessionID, gen, nil, err)
		}
		if len(data) == 0 {
			// a file copied on this machine never reaches the terminal. read it from disk
			if pasted, ok := pasteClipboardFile(sessionID, gen); ok {
				return pasted
			}
			return clipboardImagePasted(sessionID, gen, nil, errors.New("the local clipboard has no PNG or JPEG image"))
		}
		img, err := clipboard.DecodeImage(data)
		return clipboardImagePasted(sessionID, gen, img, err)
	}
}

func editorCommand(bin string, args ...string) *exec.Cmd {
	//nolint:gosec // G204: spawns user-configured $EDITOR/$VISUAL or detected editor command.
	return exec.CommandContext(context.Background(), bin, args...)
}

func (m *ChatModel) openEditorCmd() tea.Cmd {
	args := strings.Fields(cmp.Or(os.Getenv("EDITOR"), os.Getenv("VISUAL"), "nano"))
	if len(args) == 0 {
		args = []string{"nano"}
	}
	process := &promptEditorProcess{
		editorProcess: editorProcess{editorCommand(args[0], args[1:]...), m.graphemes},
		prompt:        m.TextArea.Value(),
	}
	sessionID, generation := m.SessionID, m.Generation
	return tea.Exec(process, func(err error) tea.Msg {
		return ChatEditorFinishedMsg{SessionID: sessionID, Generation: generation, Text: process.text, Edited: process.edited, Err: err}
	})
}

// promptEditorProcess owns the prompt file for the complete editor operation.
// Its completion message carries text even when the UI no longer owns the session.
type promptEditorProcess struct {
	editorProcess

	prompt string
	text   string
	edited bool
}

func (p *promptEditorProcess) Run() error {
	file, err := os.CreateTemp("", "albedo-prompt-*.md")
	if err != nil {
		return fmt.Errorf("could not create temporary file: %w", err)
	}
	path := file.Name()
	defer func() { _ = os.Remove(path) }()
	if _, err = file.WriteString(p.prompt); err != nil {
		_ = file.Close()
		return fmt.Errorf("could not write to temporary file: %w", err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("could not close temporary file: %w", err)
	}

	p.Args = append(p.Args, path)
	commandErr, restoreErr := p.runAndRestore()
	if commandErr != nil {
		return errors.Join(commandErr, restoreErr)
	}
	edited, err := os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return errors.Join(fmt.Errorf("could not read the edited prompt: %w", err), restoreErr)
	}
	data, err := io.ReadAll(edited)
	_ = edited.Close()
	if err != nil {
		return errors.Join(fmt.Errorf("could not read the edited prompt: %w", err), restoreErr)
	}
	p.text = string(data)
	p.edited = true
	return restoreErr
}

// editorProcess runs the editor on the terminal, then hands the terminal back
// the way Bubble Tea left it. Bubble Tea repaints from where it left the
// cursor and trusts the column, but leaving the alternate screen puts the
// cursor back wherever the editor found it, and a terminal reply echoed
// before the editor took raw mode can have moved it along the row; the
// repaint then starts mid-row, wraps the header and scrolls it off the top.
// Bubble Tea also turns grapheme widths off for the editor and never turns
// them back on, while it keeps measuring by grapheme.
type editorProcess struct {
	*exec.Cmd

	graphemes bool
}

func (p editorProcess) SetStdin(r io.Reader)  { p.Stdin = r }
func (p editorProcess) SetStdout(w io.Writer) { p.Stdout = w }
func (p editorProcess) SetStderr(w io.Writer) { p.Stderr = w }

func (p editorProcess) Run() error {
	return errors.Join(p.runAndRestore())
}

func (p editorProcess) runAndRestore() (commandErr, restoreErr error) {
	commandErr = p.Cmd.Run()
	restore := "\r"
	if p.graphemes {
		restore += ansi.SetModeUnicodeCore
	}
	written, err := io.WriteString(p.Stdout, restore)
	if err == nil && written != len(restore) {
		err = io.ErrShortWrite
	}
	if err != nil {
		restoreErr = fmt.Errorf("could not restore terminal output after the editor: %w", err)
	}
	return commandErr, restoreErr
}

// FileTarget is a file location clicked in the transcript.
type FileTarget struct {
	Path      string
	Line, Col int
}

var (
	// pathToken is a run of text that quotes, brackets, and spaces end.
	pathToken = regexp.MustCompile("[^\\s\"'`()\\[\\]{}<>]+")
	// position is a trailing :line[:col] or #Lline.
	position   = regexp.MustCompile(`(?::(\d+)(?::(\d+))?|#L(\d+))$`)
	diffGutter = regexp.MustCompile(`^\s*(\d+) [+\- ] `)
)

// openFileAt opens the file named at transcript position (row, col).
func (m *ChatModel) openFileAt(row, col int) tea.Cmd {
	if row < 0 || row >= len(m.frameLines) {
		return nil
	}
	target, ok := fileTargetAt(ansi.Strip(m.frameLines[row]), col, m.Workspace)
	if !ok {
		target, ok = m.diffTargetAt(row)
	}
	if !ok {
		return nil
	}
	return m.openFileCmd(target)
}

// diffTargetAt names the line of a diff row: the path is the first row above
// it that is neither a numbered row nor a hunk header.
func (m *ChatModel) diffTargetAt(row int) (FileTarget, bool) {
	gutter := diffGutter.FindStringSubmatch(m.Renderer.RowBody(m.frameLines[row]))
	if gutter == nil {
		return FileTarget{}, false
	}
	for prev := row - 1; prev >= 0; prev-- {
		above := m.Renderer.RowBody(m.frameLines[prev])
		if diffGutter.MatchString(above) || strings.Contains(above, "@@") {
			continue
		}
		target, ok := fileTargetAt(above, 0, m.Workspace)
		target.Line, _ = strconv.Atoi(gutter[1])
		target.Col = 0
		return target, ok
	}
	return FileTarget{}, false
}

// fileTargetAt is the existing file named by the token under column col of
// plain, else the only existing file plain names.
func fileTargetAt(plain string, col int, workspace string) (FileTarget, bool) {
	at := len(ansi.Truncate(plain, col, ""))
	var found []FileTarget
	for _, span := range pathToken.FindAllStringIndex(plain, -1) {
		target, ok := parseTarget(plain[span[0]:span[1]], workspace)
		if !ok {
			continue
		}
		if span[0] <= at && at < span[1] {
			return target, true
		}
		found = append(found, target)
	}
	if len(found) == 1 {
		return found[0], true
	}
	return FileTarget{}, false
}

// parseTarget reads a token such as path=a/x.go:12:3 or file://x.go#L4,
// keeping it only when it names a file that exists.
func parseTarget(token, workspace string) (FileTarget, bool) {
	token = strings.TrimRight(token, ".,;:")
	if strings.Contains(token, "://") && !strings.HasPrefix(token, "file://") {
		return FileTarget{}, false
	}
	token = strings.TrimPrefix(token, "file://")
	if _, after, ok := strings.Cut(token, "="); ok {
		token = after
	}
	var target FileTarget
	if loc := position.FindStringSubmatchIndex(token); loc != nil {
		groups := position.FindStringSubmatch(token)
		target.Line, _ = strconv.Atoi(groups[1] + groups[3])
		target.Col, _ = strconv.Atoi(groups[2])
		token = token[:loc[0]]
	}
	if token == "" {
		return FileTarget{}, false
	}
	home, _ := os.UserHomeDir()
	_, root := daemon.SplitLocation(workspace)
	paths := []string{token}
	// a diff's a/ and b/ prefixes
	if rest, ok := strings.CutPrefix(token, "a/"); ok {
		paths = append(paths, rest)
	} else if rest, ok := strings.CutPrefix(token, "b/"); ok {
		paths = append(paths, rest)
	}
	for _, p := range paths {
		p = transcript.ExpandHome(p, home)
		if !filepath.IsAbs(p) {
			p = filepath.Join(cmp.Or(root, "."), p)
		}
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			target.Path, _ = filepath.Abs(p)
			return target, true
		}
	}
	return FileTarget{}, false
}

func (m *ChatModel) openFileCmd(target FileTarget) tea.Cmd {
	bin, args, terminal := detectEditor(target)
	sessionID := m.SessionID
	if terminal {
		process := editorProcess{editorCommand(bin, args...), m.graphemes}
		return tea.Exec(process, func(err error) tea.Msg {
			return FileOpenResultMsg{SessionID: sessionID, Target: target, Err: err}
		})
	}
	return func() tea.Msg {
		cmd := editorCommand(bin, args...)
		err := cmd.Start()
		if err == nil {
			go func() { _ = cmd.Wait() }()
		}
		return FileOpenResultMsg{SessionID: sessionID, Target: target, Err: err}
	}
}

// guiEditors open a file in a window of their own and return at once; how
// each takes a line is in editorArgs.
var guiEditors = []string{"code", "cursor", "windsurf", "codium", "zed", "subl"}

// detectEditor picks the IDE whose terminal albedo runs in, else $EDITOR,
// and says whether the editor needs this terminal.
func detectEditor(target FileTarget) (bin string, args []string, terminal bool) {
	if ide := terminalIDE(); ide != "" {
		if path, err := exec.LookPath(ide); err == nil {
			return path, editorArgs(ide, target), false
		}
	}
	fields := strings.Fields(cmp.Or(os.Getenv("EDITOR"), os.Getenv("VISUAL"), "nano"))
	base := filepath.Base(fields[0])
	return fields[0], append(fields[1:], editorArgs(base, target)...), !slices.Contains(guiEditors, base)
}

// terminalIDE names the CLI of the editor whose integrated terminal this is.
func terminalIDE() string {
	env := os.Getenv
	switch {
	case env("TERM_PROGRAM") == "zed" || env("ZED_TERM") != "":
		return "zed"
	case env("TERM_PROGRAM") != "vscode" && env("VSCODE_PID") == "":
		return ""
	case env("CURSOR_TRACE_ID") != "" || env("CURSOR_VERSION") != "":
		return "cursor"
	case env("WINDSURF_VERSION") != "":
		return "windsurf"
	}
	return "code"
}

func editorArgs(editor string, t FileTarget) []string {
	at := t.Path
	if t.Line > 0 {
		at += ":" + strconv.Itoa(t.Line)
		if t.Col > 0 {
			at += ":" + strconv.Itoa(t.Col)
		}
	}
	switch {
	case t.Line == 0:
		return []string{t.Path}
	case editor == "code" || editor == "cursor" || editor == "windsurf" || editor == "codium":
		return []string{"-g", at}
	case editor == "zed" || editor == "subl" || editor == "hx":
		return []string{at}
	}
	// vi, nano, emacs, and most others
	return []string{"+" + strconv.Itoa(t.Line), t.Path}
}

type artifactOpenResult struct {
	Err    error
	Notice string
	Copied string
}

// openArtifactAction opens or copies the version a row names. The first
// version's row names none, so it uses the address that follows the newest,
// and a tab reloads itself as the agent revises the page.
func (m *ChatModel) openArtifactAction(key string, copyURL bool) tea.Cmd {
	id, versionText, ok := strings.Cut(key, ".")
	version, err := strconv.ParseInt(versionText, 10, 64)
	if !ok || id == "" || err != nil || version < 1 || m.artifactConn == nil {
		return func() tea.Msg { return artifactOpenResult{Err: errors.New("artifact details are unavailable")} }
	}
	return openArtifactCmd(m.artifactConn, m.openBrowser, id, version, copyURL)
}

func openArtifactCmd(conn *daemon.Connection, openBrowser func(string), id string, version int64, copyURL bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		artifact, err := daemon.GetArtifact(ctx, conn, id)
		if err != nil {
			var api *daemon.APIError
			if errors.As(err, &api) && api.StatusCode == http.StatusNotFound {
				return artifactOpenResult{Err: errors.New("this artifact was deleted")}
			}
			return artifactOpenResult{Err: fmt.Errorf("could not read artifact: %w", err)}
		}
		key := artifact.Key
		if key == "" {
			return artifactOpenResult{Err: errors.New("this artifact can't be opened in the browser")}
		}
		base, err := findOrStartWeb(ctx)
		if err != nil {
			return artifactOpenResult{Err: err}
		}
		shown := "latest"
		if version > 1 {
			shown = strconv.FormatInt(version, 10)
		}
		target := strings.TrimRight(base, "/") + "/frame/" + id + "." + key + "/" + shown + "/"
		if copyURL {
			return artifactOpenResult{Copied: target}
		}
		if openBrowser != nil {
			openBrowser(target)
		}
		return artifactOpenResult{Notice: "opened " + artifact.Title + " in your browser"}
	}
}

func findOrStartWeb(ctx context.Context) (string, error) {
	path := webui.ManifestPath()
	if manifest, err := webui.ReadManifest(path); err == nil && webui.ManifestAliveContext(ctx, manifest) {
		return manifest.URL, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	executable, err := component.Path("web")
	if err != nil {
		return "", fmt.Errorf("cannot find albedo web: %w", err)
	}
	return startWeb(ctx, executable, path)
}

// startWeb starts albedo web on its usual port, so the link people know stays
// put. If that child dies at once (the port is taken) any free port will do:
// artifacts open on whatever server runs.
func startWeb(ctx context.Context, executable, path string) (string, error) {
	base, err := launchWeb(ctx, executable, path)
	if err == nil || ctx.Err() != nil {
		return base, err
	}
	return launchWeb(ctx, executable, path, "--port", "0")
}

func launchWeb(ctx context.Context, executable, path string, extra ...string) (string, error) {
	dir := filepath.Dir(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", fmt.Errorf("cannot start albedo web: %w", err)
	}
	defer func() { _ = root.Close() }()
	log, err := root.OpenFile("web.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", fmt.Errorf("cannot start albedo web: %w", err)
	}
	//nolint:gosec // G204: executable is the resolved albedo web binary.
	command := exec.CommandContext(context.WithoutCancel(ctx), executable, append([]string{"--no-open"}, extra...)...)
	command.Stdout, command.Stderr, command.Env = log, log, os.Environ()
	component.Detach(command)
	if err := command.Start(); err != nil {
		_ = log.Close()
		return "", fmt.Errorf("cannot start albedo web: %w", err)
	}
	_ = log.Close()
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }() // also reaps it when it stops
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", errors.New("albedo web did not start within 8 seconds")
		case err := <-exited:
			if err != nil {
				return "", webFailure(root, err)
			}
			exited = nil // it started its background server and left
		case <-ticker.C:
			if manifest, err := webui.ReadManifest(path); err == nil && webui.ManifestAliveContext(ctx, manifest) {
				return manifest.URL, nil
			}
		}
	}
}

// webFailure is the last line the server logged, which says why it stopped.
func webFailure(root *os.Root, err error) error {
	output, _ := root.ReadFile("web.log")
	text := strings.TrimSpace(string(output))
	if text == "" {
		text = err.Error()
	}
	return errors.New(text[strings.LastIndex(text, "\n")+1:])
}
