package tui

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/tui/chat/transcript"
)

func toolPreviewPNG(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewRGBA(image.Rect(0, 0, 120, 80))); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func mockToolGraphics(t *testing.T, supported bool) {
	t.Helper()
	saved := terminalGraphics
	terminalGraphics = func() graphics { return graphics{supported: supported} }
	t.Cleanup(func() { terminalGraphics = saved })
}

func TestToolImagesEncodeSafeDistinctPlaceholdersAndTmux(t *testing.T) {
	data := toolPreviewPNG(t)
	for _, wrapped := range []bool{false, true} {
		preview, seq := prepareToolPreview(data, graphics{supported: true, wrapped: wrapped}, 60)
		if preview.Small == nil || preview.Large == nil || thumbOf(preview.Small).id == thumbOf(preview.Large).id || seq == "" {
			t.Fatal("no distinct small and enlarged previews")
		}
		if thumbOf(preview.Small).cols > 32 || thumbOf(preview.Small).rows > 8 || thumbOf(preview.Large).cols > 60 || thumbOf(preview.Large).rows > 22 {
			t.Fatal("preview exceeds layout bounds")
		}
		rows := placeholderRows(thumbOf(preview.Small))
		if !strings.Contains(rows[0], "\x1b[38;2;") || !strings.ContainsRune(rows[0], kitty.Placeholder) || ansi.StringWidth(rows[0]) != thumbOf(preview.Small).cols {
			t.Fatalf("incorrect placeholder row %q", rows[0])
		}
		if wrapped != strings.Contains(seq, "\x1bPtmux;") {
			t.Fatal("wrong passthrough")
		}
		deleted := deleteToolPreview(preview, graphics{supported: true, wrapped: wrapped})
		if !strings.Contains(deleted, fmt.Sprintf("d=I,i=%d", thumbOf(preview.Small).id)) || !strings.Contains(deleted, fmt.Sprintf("d=I,i=%d", thumbOf(preview.Large).id)) {
			t.Fatal("does not free both owned images")
		}
	}
	if preview, seq := prepareToolPreview(data, graphics{}, 60); preview.Small != nil || seq != "" {
		t.Fatal("unsupported terminal received graphics")
	}
	if preview, seq := prepareToolPreview([]byte("invalid image"), graphics{supported: true}, 60); preview.Small != nil || seq != "" {
		t.Fatal("invalid image received graphics")
	}
	// A valid header with a huge pixel area must fail before full decoding.
	huge := bytes.Clone(data)
	binary.BigEndian.PutUint32(huge[16:20], 1<<20)
	binary.BigEndian.PutUint32(huge[29:33], crc32.ChecksumIEEE(huge[12:29]))
	if preview, seq := prepareToolPreview(huge, graphics{supported: true}, 60); preview.Small != nil || seq != "" {
		t.Fatal("huge pixel area accepted")
	}
}

func TestToolImagesInlineFoldWidthAndCopy(t *testing.T) {
	mockToolGraphics(t, true)
	preview, _ := prepareToolPreview(toolPreviewPNG(t), graphics{supported: true}, 72)
	entry := transcript.Entry{
		Kind: transcript.EntryTool, ID: "42", ToolName: "python", Timestamp: 42, ToolResult: "attached image",
		Images: []daemon.ImageMetadata{{Reference: "/sessions/s/history/42/image-0", Width: 120, Height: 80, MimeType: daemon.ImagePNG}},
	}
	for _, flags := range []transcript.DisplayFlags{{}, {Tools: true}} {
		m := newTestChatModel(t, &daemon.Session{ID: "s"})
		m.SetSize(90, 40)
		m.Flags = flags
		m.Renderer.ToolImages = map[string]transcript.ImagePreview{entry.Images[0].Reference: preview}
		m.appendSettledEntry(entry)
		m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryAssistant, Text: "I see the image.", Timestamp: 43})
		m.refreshViewportContent()
		if transcript.Compact(entry, flags) {
			t.Fatal("image hidden in tool burst")
		}
		row := rowWith(t, m.frameLines, "click to expand")
		before := len(m.frameLines)
		m.actAtCol(row, 0)
		if !m.Renderer.Expanded(transcript.EntryKey(entry)) || len(m.frameLines) <= before {
			t.Fatal("click did not enlarge inline image")
		}
		row = rowWith(t, m.frameLines, "show less")
		m.actAtCol(row, 0)
		if m.Renderer.Expanded(transcript.EntryKey(entry)) || len(m.frameLines) != before {
			t.Fatal("click did not restore compact preview")
		}
		traced := entry
		traced.ToolTrace = &daemon.ToolTrace{Activities: []daemon.ToolActivity{{Kind: "read", Target: "example.go"}}}
		m.appendSettledEntry(traced)
		m.refreshViewportContent()
		before = len(m.frameLines)
		for _, label := range []string{"enlarge images", "show less"} {
			m.actAtCol(rowWith(t, m.frameLines, label), 0)
			if !strings.ContainsRune(strings.Join(m.frameLines, "\n"), kitty.Placeholder) {
				t.Fatal("trace card toggle hid image preview")
			}
		}
		if m.Renderer.Expanded(transcript.EntryKey(traced)) || len(m.frameLines) != before {
			t.Fatal("card fold did not restore original block")
		}
		copied := transcript.SelectedText(m.frameLines, transcript.Selection{Anchor: transcript.Point{Row: 0, Col: 0}, Head: transcript.Point{Row: len(m.frameLines) - 1, Col: 90}, Gutter: m.Renderer.RailWidth()})
		if strings.ContainsRune(copied, kitty.Placeholder) || strings.Contains(copied, "click to expand") {
			t.Fatalf("graphics leaked into text copy: %s", copied)
		}
		m.SetSize(20, 18)
		for _, row := range m.frameLines {
			if ansi.StringWidth(row) > m.Renderer.TextWidth()+m.Renderer.RailWidth() {
				t.Fatalf("narrow row overflows: %d > %d", ansi.StringWidth(row), m.Renderer.TextWidth()+m.Renderer.RailWidth())
			}
		}
		_ = m.View()
	}
}

func TestToolImagesUnsupportedTerminalShowsMetadataWithoutFetch(t *testing.T) {
	mockToolGraphics(t, false)
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.SetSize(80, 30)
	m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryTool, ToolName: "python", Images: []daemon.ImageMetadata{{Width: 120, Height: 80, MimeType: daemon.ImageWEBP, Reference: "/sessions/s/history/42/image-0"}}})
	m.refreshViewportContent()
	if m.loadToolImage() != nil || !strings.Contains(ansi.Strip(m.View()), "120×80") || strings.ContainsRune(m.View(), kitty.Placeholder) {
		t.Fatal("unsupported terminal did not stay text-only")
	}
}

func TestToolImagesFetchSeriallyCacheBoundReplayAndStaleResults(t *testing.T) {
	mockToolGraphics(t, true)
	data := toolPreviewPNG(t)
	reads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads++
		_, _ = w.Write(data)
	}))
	t.Cleanup(server.Close)
	client := daemon.NewChatClient(daemon.NewConnection(daemon.ConnectionSnapshot{Port: server.Listener.Addr().(*net.TCPAddr).Port, Token: "token"}, nil), "s")
	m := NewChatModel(&daemon.Session{ID: "s"}, client)
	t.Cleanup(m.Close)
	m.SetSize(90, 40)
	for i := range 30 {
		kind := transcript.EntryTool
		if i%2 == 0 {
			kind = transcript.EntryUser
		}
		m.appendSettledEntry(transcript.Entry{Kind: kind, ID: strconv.Itoa(i), Timestamp: int64(i + 1), ToolName: "python", Images: []daemon.ImageMetadata{{Reference: fmt.Sprintf("/sessions/s/history/%d/image-0", i), Bytes: len(data), Width: 120, Height: 80, MimeType: daemon.ImagePNG}}})
	}
	queue := []tea.Cmd{m.loadToolImage()}
	steps := 0
	for len(queue) > 0 {
		steps++
		if steps > 200 {
			t.Fatal("preview command loop did not settle")
		}
		cmd := queue[0]
		queue = queue[1:]
		if cmd == nil {
			continue
		}
		msg := cmd()
		if loaded, ok := msg.(toolImageLoadedMsg); ok {
			if m.loadToolImage() != nil {
				t.Fatal("parallel image fetches")
			}
			var next tea.Cmd
			m, next = m.acceptToolImage(loaded)
			queue = append(queue, next)
			continue
		}
		commands := reflect.ValueOf(msg)
		if commands.Kind() == reflect.Slice {
			for i := range commands.Len() {
				queue = append(queue, commands.Index(i).Interface().(tea.Cmd))
			}
		}
	}
	if !strings.ContainsRune(m.View(), kitty.Placeholder) {
		t.Fatal("completed preview did not repaint the frame")
	}
	if len(m.Renderer.ToolImages) != maxToolImagePreviews || reads != maxToolImagePreviews {
		t.Fatalf("unbounded cache or fetches: %d %d", len(m.Renderer.ToolImages), reads)
	}
	for ref, state := range m.Renderer.ToolImages {
		if state.Small == nil {
			t.Fatal("missing thumbnail")
		}
		if strings.HasSuffix(ref, "/0/image-0") {
			t.Fatal("old image displaced latest previews")
		}
	}
	if m.loadToolImage() != nil {
		t.Fatal("replay re-fetched cached previews")
	}
	if next, cmd := m.acceptToolImage(toolImageLoadedMsg{SessionID: "other", Generation: m.Generation, Reference: "x"}); cmd != nil || len(next.Renderer.ToolImages) != maxToolImagePreviews {
		t.Fatal("stale image changed session")
	}
	// A resized cache frees old placements and starts one bounded replacement.
	m.SetSize(35, 25)
	if m.loadToolImage() == nil || len(m.Renderer.ToolImages) > 1 {
		t.Fatal("resize retained stale image placements")
	}
}

func TestToolImagesReplayReplacesLiveWithoutLosingAttachments(t *testing.T) {
	mockToolGraphics(t, false)
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.SetSize(80, 30)
	event := daemon.StreamEvent{Type: daemon.EventTool, EntryID: "42", ToolName: "python", ToolResult: "attached", Images: []daemon.ImageMetadata{{Width: 120, Height: 80, Reference: "/sessions/s/history/42/image-0"}}}
	m.handleStreamEvent(event)
	event.Replayed = true
	m.handleStreamEvent(event)
	images := slices.DeleteFunc(slices.Clone(m.History.Entries()), func(e transcript.Entry) bool { return len(e.Images) == 0 })
	if len(images) != 1 {
		t.Fatalf("replay duplicated or lost live images: %+v", images)
	}
}

func TestToolImagesAsyncResultForwardedWhileModalOpen(t *testing.T) {
	mockToolGraphics(t, false)
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.SetSize(80, 30)
	ref := "/sessions/s/history/42/image-0"
	m.Renderer.ToolImages = map[string]transcript.ImagePreview{ref: {Pending: true}}
	app := &Workspace{Chat: m, ActiveSession: &daemon.Session{ID: "s"}, State: AppStateContextInspector}
	_, handled := app.handleChatLifecycle(toolImageLoadedMsg{SessionID: "s", Generation: m.Generation, Reference: ref, Preview: transcript.ImagePreview{Failed: true}})
	if !handled || !app.Chat.Renderer.ToolImages[ref].Failed {
		t.Fatal("modal swallowed preview completion")
	}
}

func TestToolImagesCloseFreesPlacementsBeforeQuit(t *testing.T) {
	mockToolGraphics(t, true)
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	preview, _ := prepareToolPreview(toolPreviewPNG(t), graphics{supported: true}, 60)
	m.Renderer.ToolImages = map[string]transcript.ImagePreview{"image": preview}
	app := &Workspace{Chat: m, ActiveSession: &daemon.Session{ID: "s"}, State: AppStateChat}
	_, cmd := app.Receive(ChatQuitMsg{})
	if cmd == nil || m.streamCtx.Err() == nil || len(app.Chat.Renderer.ToolImages) != 0 {
		t.Fatal("quit retained images or live fetch context")
	}
	var freed []string
	var walk func(tea.Msg)
	walk = func(msg tea.Msg) {
		commands := reflect.ValueOf(msg)
		if commands.Kind() == reflect.Slice {
			for i := range commands.Len() {
				walk(commands.Index(i).Interface().(tea.Cmd)())
			}
		}
		freed = append(freed, fmt.Sprint(msg))
	}
	walk(cmd())
	if !strings.Contains(fmt.Sprint(freed), fmt.Sprintf("d=I,i=%d", thumbOf(preview.Small).id)) {
		t.Fatal("quit did not free owned image data")
	}
	late := toolImageLoadedMsg{SessionID: "s", Generation: m.Generation, Reference: "image", Preview: preview, transmit: "do not write"}
	_, cmd = app.Chat.acceptToolImage(late)
	if cmd != nil {
		t.Fatal("closed session accepted late image upload")
	}
}

func TestToolImagesSentUserAttachmentsKeepLiveReplayAndFoldPreview(t *testing.T) {
	mockToolGraphics(t, true)
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.SetSize(90, 40)
	ref := "/sessions/s/history/42/image-0"
	preview, _ := prepareToolPreview(toolPreviewPNG(t), graphics{supported: true}, 72)
	event := daemon.StreamEvent{
		Type: daemon.EventUser, EntryID: "42", Source: "chat", Text: "Inspect this [Image #1]",
		Images: []daemon.ImageMetadata{{Reference: ref, Width: 120, Height: 80, MimeType: daemon.ImagePNG}},
	}
	m.handleStreamEvent(event)
	if m.History.Len() != 1 || len(m.History.Entries()[0].Images) != 1 {
		t.Fatal("sent image metadata lost")
	}
	m.Renderer.ToolImages = map[string]transcript.ImagePreview{ref: preview}
	// Sending clears the composer's strip; the admitted message must retain its own preview.
	m.Images.restore(nil)
	m.rebuildSettledLines()
	m.refreshViewportContent()
	if !strings.ContainsRune(m.View(), kitty.Placeholder) {
		t.Fatal("sent image disappeared with composer")
	}
	event.Replayed = true
	m.handleStreamEvent(event)
	m.refreshViewportContent()
	if m.History.Len() != 1 || len(m.History.Entries()[0].Images) != 1 || !strings.ContainsRune(m.View(), kitty.Placeholder) {
		t.Fatal("replayed sent image lost its preview")
	}
	event.Images = append(event.Images, daemon.ImageMetadata{Reference: "/sessions/s/history/42/image-1", Width: 12, Height: 8})
	m.handleStreamEvent(event)
	if len(m.History.Entries()[0].Images) != 2 {
		t.Fatal("user entry replacement dropped new attachment metadata")
	}
}

// thumbOf is the thumbnail a preview draws.
func thumbOf(t transcript.Thumb) thumbnail { return *t.(*thumbnail) }
