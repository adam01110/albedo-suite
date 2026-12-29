// Bubble Tea comes from cli/third_party, patched so that a command run with
// tea.Exec (the prompt editor, ssh sign-in) hands its result to the model
// before any key read once the terminal is back (see
// third_party/bubbletea.patch). Upstream sends that result from a goroutine,
// so a key typed as the editor closes could reach the chat first and act on
// the draft from before the edit: ctrl+g then reopened the editor on the old
// text. E2E drives a real terminal but meets this race only now and then.
package tui

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
	"pgregory.net/rapid"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/platform/config"
	"albedo/cli/internal/terminalclient/clipboard"
	"albedo/cli/internal/terminalclient/media"
	"albedo/cli/internal/terminalclient/widgets"
	"albedo/cli/internal/testutil"
	"albedo/cli/internal/testutil/property"
	"albedo/cli/internal/testutil/testwire"
	"albedo/cli/internal/tui/chat/commandmenu"
	"albedo/cli/internal/tui/chat/questions"
	"albedo/cli/internal/tui/screens/pickers/personas"
	"albedo/cli/internal/tui/screens/settings/accounts"
)

// typeAsItExits stands in for an editor the person leaves by typing on: its
// last act writes a key to the terminal input.
type typeAsItExits struct{ input *os.File }

func (c typeAsItExits) Run() error {
	_, err := c.input.WriteString("x")
	return err
}
func (typeAsItExits) SetStdin(io.Reader)  {}
func (typeAsItExits) SetStdout(io.Writer) {}
func (typeAsItExits) SetStderr(io.Writer) {}

type execDoneMsg struct{}

type execOrderModel struct {
	input *os.File
	seen  []string
}

func (m execOrderModel) Init() tea.Cmd {
	return tea.Exec(typeAsItExits{m.input}, func(error) tea.Msg { return execDoneMsg{} })
}

func (m execOrderModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case execDoneMsg:
		m.seen = append(m.seen, "exec")
	case tea.KeyPressMsg:
		m.seen = append(m.seen, msg.String())
	}
	if len(m.seen) == 2 {
		return m, tea.Quit
	}
	return m, nil
}

func (execOrderModel) View() tea.View { return tea.NewView("") }

func TestExecResultArrivesBeforeKeysTypedAsItEnds(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = read.Close(); _ = write.Close() })
	program := tea.NewProgram(execOrderModel{input: write}, tea.WithInput(read), tea.WithOutput(io.Discard))
	done := make(chan tea.Model, 1)
	go func() {
		final, err := program.Run()
		if err != nil {
			t.Error(err)
		}
		done <- final
	}()
	select {
	case final := <-done:
		if seen := final.(execOrderModel).seen; len(seen) != 2 || seen[0] != "exec" || seen[1] != "x" {
			t.Fatalf("the model saw %v, want the exec result before the key", seen)
		}
	case <-time.After(10 * time.Second):
		program.Kill()
		t.Fatal("the program never saw both the exec result and the key")
	}
}

func TestFileTargetBetweenTwoFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if target, ok := fileTargetAt("a b", 1, dir); ok {
		t.Fatalf("click on space opened %q", target.Path)
	}
}

// Ctrl-click opens the file a transcript row names in the editor, at its
// line. The click lands on screen coordinates of the rendered rows, so a
// change to how rows are drawn or how clicks are mapped breaks this test
// rather than the feature.
func TestCtrlClickOpensTheNamedFileInTheEditor(t *testing.T) {
	workspace := t.TempDir()
	file := filepath.Join(workspace, "main.go")
	if err := os.WriteFile(file, []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// albedo runs in Zed's terminal, so the file opens through zed, which
	// here only writes down what it was asked to open.
	bin, opened := t.TempDir(), filepath.Join(t.TempDir(), "opened")
	if err := syscall.Mkfifo(opened, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(filepath.Dir(opened))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	// Opened for both ends, so neither open waits. Go cannot poll a pipe on
	// macOS, so a non-blocking read there fails instead of waiting.
	pipe, err := root.OpenFile("opened", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pipe.Close() }()
	openedPaths := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(pipe)
		for scanner.Scan() {
			openedPaths <- scanner.Text()
		}
	}()
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + opened + "\n"
	testutil.WriteExecutable(t, filepath.Join(bin, "zed"), script)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TERM_PROGRAM", "zed")
	t.Setenv("EDITOR", "false")

	session := daemon.Session{ID: "s", Workspace: workspace}
	app := intentOutcomeWorkspace(t, session)
	app.Client.Update(tea.WindowSizeMsg{Width: 100, Height: 50})
	diff := "--- a/main.go\n+++ b/main.go\n@@ -0,0 +1,3 @@\n+package main\n+\n+func main() {}\n"
	for _, event := range []daemon.StreamEvent{
		{Type: daemon.EventUser, Text: "fix main"},
		{Type: daemon.EventTool, ToolName: "python", ToolStatus: "completed", ToolTrace: &daemon.ToolTrace{Changes: []daemon.FileChange{{Path: file, Kind: "diff", Diff: diff, Added: 3}}}},
		{Type: daemon.EventMessage, Text: "I fixed main.go:3:6 for you."},
	} {
		app.Client.Update(ChatStreamEventMsg{SessionID: "s", Generation: app.Chat.Generation, Event: event})
	}

	view := func() string { return ansi.Strip(app.Client.View().Content) }
	// at is the screen cell of text's third character.
	at := func(text string) (x, y int) {
		t.Helper()
		for y, row := range strings.Split(view(), "\n") {
			if before, _, ok := strings.Cut(row, text); ok {
				return len([]rune(before)) + 2, y
			}
		}
		t.Fatalf("no row shows %q:\n%s", text, view())
		return 0, 0
	}
	ctrlClick := func(text string) string {
		t.Helper()
		x, y := at(text)
		app.Client.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft, Mod: tea.ModCtrl})
		_, cmd := app.Client.Update(tea.MouseReleaseMsg{X: x, Y: y, Button: tea.MouseLeft, Mod: tea.ModCtrl})
		if cmd == nil {
			t.Fatalf("ctrl-click on %q opened nothing:\n%s", text, view())
		}
		if done, ok := cmd().(FileOpenResultMsg); !ok || done.Err != nil {
			t.Fatalf("ctrl-click on %q did not open a file: %#v", text, done)
		}
		select {
		case path := <-openedPaths:
			return path
		case <-time.After(10 * time.Second):
			t.Fatalf("the editor never ran for %q", text)
			return ""
		}
	}

	if got, want := ctrlClick("main.go:3:6"), file+":3:6"; got != want {
		t.Fatalf("a reply's path opened %q, want %q", got, want)
	}
	if got := ctrlClick("edited main.go"); got != file {
		t.Fatalf("the folded edit row opened %q, want %q", got, file)
	}
	// ctrl+j shows diffs, and a diff row names its line. albedo-defaults
	// shows them already, where ctrl+j would hide them.
	if !app.Chat.Flags.Diffs {
		app.Client.Update(tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl})
	}
	if got, want := ctrlClick("func main() {}"), file+":3"; got != want {
		t.Fatalf("a diff row opened %q, want %q", got, want)
	}
}

// Catches tapping that starts taking words, a hold that never does, words
// taken before the hold has lasted, and words taken at the repeat rate.
func TestHeldBackspaceTakesWordsOnlyAfterALongHold(t *testing.T) {
	property.Check(t, func(t *rapid.T) {
		var held heldBackspace
		now := time.Unix(1000, 0)
		for range rapid.IntRange(0, 40).Draw(t, "taps") {
			now = now.Add(holdGap + time.Duration(rapid.IntRange(1, 400).Draw(t, "pause"))*time.Millisecond)
			if step := held.press(now); step != deleteChar {
				t.Fatalf("a tap deleted %v, want a character", step)
			}
		}
		repeat := time.Duration(rapid.IntRange(5, int(holdGap/time.Millisecond)).Draw(t, "repeat ms")) * time.Millisecond
		now = now.Add(holdGap + time.Millisecond)
		start, lastWord, words := now, time.Time{}, 0
		for ; now.Sub(start) < holdChars+time.Second; now = now.Add(repeat) {
			step := held.press(now)
			if (step == deleteChar) != (now.Sub(start) < holdChars) {
				t.Fatalf("%v into the hold deleted %v", now.Sub(start), step)
			}
			if step == deleteWord {
				if now.Sub(lastWord) < holdWordPace {
					t.Fatalf("words %v apart, want at least %v", now.Sub(lastWord), holdWordPace)
				}
				lastWord, words = now, words+1
			}
		}
		if words < 5 {
			t.Fatalf("a second of holding took %d words", words)
		}
	})
}

// Catches a long hold that still deletes one character in the composer.
func TestLongHeldBackspaceDeletesAWordInTheComposer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestChatModel(t, &daemon.Session{ID: "s"})
		m.TextArea.SetValue("one two three")
		now := time.Now()
		m.backspace = heldBackspace{since: now.Add(-2 * holdChars), last: now}
		m.handleInput(tea.KeyPressMsg{Code: tea.KeyBackspace})
		if got := m.TextArea.Value(); got != "one two " {
			t.Fatalf("composer = %q, want the last word gone", got)
		}
	})
}

// Catches ctrl+c quitting with a draft in the composer, leaving its
// attachments behind, or no longer quitting once the composer is empty.
func TestCtrlCClearsTheDraftBeforeQuitting(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.TextArea.SetValue("half a thought ")
	m.TextArea.InsertString(m.Pastes.add("pasted\ntext"))
	ctrlC := tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	if cmd, _ := m.handleInput(ctrlC); cmd != nil || m.TextArea.Value() != "" || m.Pastes.next != 0 {
		t.Fatalf("first ctrl+c left %q, cmd %v", m.TextArea.Value(), cmd)
	}
	cmd, _ := m.handleInput(ctrlC)
	if cmd == nil {
		t.Fatal("ctrl+c on an empty composer did not quit")
	}
	if _, ok := cmd().(ChatQuitMsg); !ok {
		t.Fatal("ctrl+c on an empty composer did not quit")
	}
}

func queuedPending(id, text string) PendingUserTurn {
	return PendingUserTurn{OperationID: id, Text: text, Queued: true}
}

func heldMsg(m ChatModel, id string) ChatQueueHeldMsg {
	return ChatQueueHeldMsg{SessionID: m.SessionID, Generation: m.Generation, ID: id, LeaseMs: 30000}
}

// Catches an edit that loses the draft typed before it, or loads the message
// without its attachments.
func TestEditLoadsQueuedMessageAndKeepsTheDraft(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	image := daemon.ImageAttachment{MimeType: "image/png"}
	m.TextArea.SetValue("my draft")
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first"), queuedPending("b", "second [Image #1]")}
	m.pendingUsers[1].Images = []daemon.ImageAttachment{image}

	if cmd := m.startQueueEdit(""); cmd == nil {
		t.Fatal("Up with a queued message returned no hold")
	}
	m.handleQueueEdit(heldMsg(m, "b"))

	if m.editing == nil || m.editing.id != "b" {
		t.Fatalf("editing = %+v, want message b", m.editing)
	}
	if got := m.TextArea.Value(); got != "second [Image #1]" {
		t.Fatalf("composer = %q, want the message text", got)
	}
	if _, items := m.Images.resolve(m.TextArea.Value()); len(items) != 1 {
		t.Fatalf("composer holds %d images, want 1", len(items))
	}
	if m.editing.stash.text != "my draft" {
		t.Fatalf("stash = %q, want the draft", m.editing.stash.text)
	}
}

// Catches a step to an earlier message that releases the wrong hold or drops
// the draft kept for the edit in progress.
func TestUpStepsToTheMessageBefore(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first"), queuedPending("b", "second")}
	m.handleQueueEdit(heldMsg(m, "b"))
	m.queueHold = false

	if m.startQueueEdit(m.editing.id) == nil {
		t.Fatal("Up on an unchanged edit did not hold the message before")
	}
	m.handleQueueEdit(heldMsg(m, "a"))

	if m.editing.id != "a" || m.TextArea.Value() != "first" {
		t.Fatalf("after step: id %q, composer %q", m.editing.id, m.TextArea.Value())
	}
}

// Catches a second Up that holds the message again while the first hold is in
// flight, which would release the hold the edit depends on.
func TestSecondUpWaitsForTheHoldInFlight(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first")}
	if m.startQueueEdit("") == nil {
		t.Fatal("first Up returned no hold")
	}
	if cmd := m.startQueueEdit(""); cmd != nil {
		t.Fatal("second Up held while the first hold was in flight")
	}
}

// Catches a saved edit that leaves the old text on the message or keeps the
// draft out of the composer.
func TestSavedEditUpdatesTheMessageAndRestoresTheDraft(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.TextArea.SetValue("draft")
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first")}
	m.handleQueueEdit(heldMsg(m, "a"))
	m.TextArea.SetValue("first, fixed")
	if cmd := m.submitQueueEdit(); cmd == nil {
		t.Fatal("submitting an edit returned no save")
	}

	m.handleQueueEdit(ChatQueueEditedMsg{SessionID: "s", Generation: m.Generation, ID: "a", Text: "first, fixed"})

	if m.editing != nil {
		t.Fatal("editing is still set after the save")
	}
	if m.pendingUsers[0].Text != "first, fixed" {
		t.Fatalf("message = %q, want the edited text", m.pendingUsers[0].Text)
	}
	if m.TextArea.Value() != "draft" {
		t.Fatalf("composer = %q, want the draft back", m.TextArea.Value())
	}
}

// Catches an edit the turn read first that drops what was typed: the draft
// should keep both the old draft and the edit.
func TestEditReadByTheTurnKeepsTheTypedText(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.TextArea.SetValue("draft")
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first")}
	m.handleQueueEdit(heldMsg(m, "a"))
	m.TextArea.SetValue("first, fixed")
	m.submitQueueEdit()

	m.handleQueueEdit(ChatQueueEditedMsg{SessionID: "s", Generation: m.Generation, ID: "a", Err: &daemon.APIError{StatusCode: 409, Code: "input_not_waiting"}})

	if m.editing != nil {
		t.Fatal("editing is still set after the turn read the message")
	}
	if got, want := m.TextArea.Value(), "draft\n\nfirst, fixed"; got != want {
		t.Fatalf("composer = %q, want %q", got, want)
	}
}

// Catches an empty submit that does not cancel the message, or that restores
// the draft when the turn had already read the message.
func TestEmptySubmitCancelsTheMessage(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.TextArea.SetValue("draft")
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first")}
	m.handleQueueEdit(heldMsg(m, "a"))
	m.TextArea.SetValue("  ")
	if cmd := m.submitQueueEdit(); cmd == nil {
		t.Fatal("an empty submit returned no cancel")
	}

	m.handleQueueEdit(ChatQueueDroppedMsg{SessionID: "s", Generation: m.Generation, ID: "a"})

	if len(m.pendingUsers) != 0 {
		t.Fatalf("pending = %+v, want the message cancelled", m.pendingUsers)
	}
	if m.TextArea.Value() != "draft" {
		t.Fatalf("composer = %q, want the draft back", m.TextArea.Value())
	}
}

// Catches a hold answered as read that still starts an edit.
func TestHoldAnsweredAsReadChangesNothing(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.TextArea.SetValue("draft")
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first")}

	m.handleQueueEdit(ChatQueueHeldMsg{SessionID: "s", Generation: m.Generation, ID: "a", Err: &daemon.APIError{StatusCode: 409, Code: "input_not_waiting"}})

	if m.editing != nil || m.TextArea.Value() != "draft" {
		t.Fatalf("editing %+v, composer %q; want no edit and the draft kept", m.editing, m.TextArea.Value())
	}
}

// Catches a joined draft that renumbers attachments twice, so one composer
// marker names the wrong image.
func TestJoinDraftsNumbersAttachmentsOnce(t *testing.T) {
	one := daemon.ImageAttachment{MimeType: "image/png", Width: 1}
	two := daemon.ImageAttachment{MimeType: "image/png", Width: 2}
	var first, second editDraft
	first.text = first.images.add(pastedImage{ImageAttachment: one})
	second.text = second.images.add(pastedImage{ImageAttachment: two})

	joined := joinDrafts(first, second)

	_, items := joined.images.resolve(joined.text)
	if len(items) != 2 || items[0].Width != 1 || items[1].Width != 2 {
		t.Fatalf("joined text %q holds %+v, want both images in order", joined.text, items)
	}
}

func TestRenewalDuringSaveKeepsTimerAlive(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first")}
	m.startQueueEdit("")
	held := heldMsg(m, "a")
	held.LeaseMs = 1
	m.handleQueueEdit(held)
	m.submitQueueEdit()
	tick := ChatQueueRenewMsg{SessionID: "s", Generation: m.Generation, ID: "a"}
	cmd, _ := m.handleQueueEdit(tick)
	if cmd == nil || cmd() != tick {
		t.Fatal("renewal during a save must schedule the next check")
	}
}

func TestSavingEditCannotSwitchToEarlierHold(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.pendingUsers = []PendingUserTurn{queuedPending("a", "first"), queuedPending("b", "second")}
	m.handleInput(tea.KeyPressMsg{Code: tea.KeyUp})
	m.handleQueueEdit(heldMsg(m, "b"))
	m.handleInput(tea.KeyPressMsg{Code: tea.KeyEnter})
	cmd, _ := m.handleInput(tea.KeyPressMsg{Code: tea.KeyUp})
	if cmd != nil {
		m.handleQueueEdit(heldMsg(m, "a"))
	}
	m.handleQueueEdit(ChatQueueEditedMsg{SessionID: "s", Generation: m.Generation, ID: "b", Text: "second"})
	if m.editing != nil {
		t.Fatalf("save completed with editor still open: %+v", m.editing)
	}
}

// The composer's command menu completes a $skill mention in place, and decides
// whether a typed slash line is a command or a prompt. Both are pure over the
// draft and the loaded catalog, so they are checked here rather than through a
// daemon turn.

var routingSkills = []daemon.SessionCommand{
	{Name: "/review-patch", SkillName: "review-patch", Description: "Review the patch."},
	{Name: "/release", SkillName: "release", Description: "Cut a release."},
	{Name: "/jobs", Description: "List jobs."},
}

// routingProse draws text that holds no mention and opens no code span, so
// the only mentions in a draft are the ones the property places.
func routingProse(rt *rapid.T, label string) string {
	return strings.Join(rapid.SliceOfN(rapid.SampledFrom([]string{"check", "界", "with", "a.", "on"}), 0, 3).Draw(rt, label), " ")
}

func routingPartial(rt *rapid.T, label string) string {
	skill := rapid.SampledFrom([]string{"review-patch", "release"}).Draw(rt, label+" skill")
	return skill[:rapid.IntRange(0, len(skill)).Draw(rt, label+" typed")]
}

// firstSkillMatch is the completion the menu highlights first: catalog order.
func firstSkillMatch(partial string) string {
	for _, command := range routingSkills {
		if command.SkillName != "" && strings.HasPrefix(command.SkillName, partial) {
			return command.SkillName
		}
	}
	return ""
}

func TestCommandMenuCompletesOnlyTheMentionAtTheCursor(t *testing.T) {
	property.Check(t, func(rt *rapid.T) {
		before := routingProse(rt, "before")
		if before != "" {
			before += " "
		}
		partial := routingPartial(rt, "mention")
		after := ""
		if rapid.Bool().Draw(rt, "text after") {
			after = " " + routingProse(rt, "after") + " $" + firstSkillMatch("")[:1]
		}
		input := before + "$" + partial + after
		cursor := utf8.RuneCountInString(before + "$" + partial)
		menu := func() commandmenu.Model { var m commandmenu.Model; m.SetCatalog(routingSkills); return m }()
		var got string
		var gotCursor int
		consumed := menu.OnKey(tea.KeyPressMsg{Code: tea.KeyTab}, input, cursor, func(text string, at int) { got, gotCursor = text, at }, func(string) { rt.Fatal("tab submitted the draft") })
		name := "$" + firstSkillMatch(partial)
		if after == "" {
			name += " "
		}
		want := before + name + after
		if !consumed || got != want || gotCursor != utf8.RuneCountInString(before+name) {
			rt.Fatalf("tab on %q at %d gave %q at %d, want %q at %d", input, cursor, got, gotCursor, want, utf8.RuneCountInString(before+name))
		}
	})
}

func TestCommandMenuEscapeClosesOnlyTheMentionItWasOn(t *testing.T) {
	property.Check(t, func(rt *rapid.T) {
		first := routingPartial(rt, "first")
		second := routingPartial(rt, "second")
		head := routingProse(rt, "head") + " $" + first
		input := head + " " + routingProse(rt, "middle") + " $" + second
		firstCursor, secondCursor := utf8.RuneCountInString(head), utf8.RuneCountInString(input)
		closed, open := firstCursor, secondCursor
		if rapid.Bool().Draw(rt, "escape the second") {
			closed, open = open, closed
		}
		menu := func() commandmenu.Model { var m commandmenu.Model; m.SetCatalog(routingSkills); return m }()
		if len(menu.Matches(input, closed)) == 0 || len(menu.Matches(input, open)) == 0 {
			rt.Fatalf("draft %q offers no completion at both mentions", input)
		}
		menu.OnKey(tea.KeyPressMsg{Code: tea.KeyEscape}, input, closed, func(string, int) {}, func(string) {})
		if len(menu.Matches(input, closed)) != 0 {
			rt.Fatalf("escape left the menu open at %d in %q", closed, input)
		}
		if len(menu.Matches(input, open)) == 0 {
			rt.Fatalf("escape at %d hid the other mention's menu at %d in %q", closed, open, input)
		}
	})
}

// Text after a command that declares no arguments is a prompt starting with
// that name; only a command that takes arguments runs with typed text.
func TestTypedTextAfterAnArgumentlessCatalogCommandIsAPrompt(t *testing.T) {
	model := newTestChatModel(t, &daemon.Session{ID: "s"})
	catalog := []daemon.SessionCommand{
		{Name: "/jobs", Description: "List jobs."},
		{Name: "/grep", Description: "Search.", Arguments: []daemon.CommandArgument{{Name: "pattern", Type: "string"}}},
	}
	model.CommandMenu.SetCatalog(catalog)
	property.Check(t, func(rt *rapid.T) {
		name := rapid.SampledFrom([]string{"/jobs", "/grep", "/nope"}).Draw(rt, "name")
		typed := rapid.SampledFrom([]string{"", " ", " is broken", " a\tb"}).Draw(rt, "after")
		input := name + typed
		hasText := strings.TrimSpace(typed) != ""
		known := slices.IndexFunc(catalog, func(c daemon.SessionCommand) bool { return c.Name == name })
		want := known >= 0 && (!hasText || len(catalog[known].Arguments) > 0)
		if got := model.isRecognizedCommand(input); got != want {
			rt.Fatalf("isRecognizedCommand(%q) = %v, want %v", input, got, want)
		}
	})
}

func TestPersonaDraftSurvivesBackgroundSessionNavigation(t *testing.T) {
	property.Check(t, func(t *rapid.T) {
		conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
		initial := &daemon.Session{ID: "original", Workspace: "/workspace"}
		app := NewWorkspace(conn, Bootstrap{}, initial, initial.Workspace, false, nil)
		defer app.Chat.Close()
		app.PersonasPage = personas.NewPage(conn, initial.Workspace, false, editorCommand)
		app.State = AppStatePersonasPage
		created := daemon.Session{ID: "new", Workspace: "/workspace"}
		var event tea.Msg = sessionCreatedMsg{Gen: app.CreationGen, Session: created}
		if rapid.Bool().Draw(t, "side question") {
			event = ChatSideQuestionOpenMsg{SessionID: initial.ID, Generation: app.Chat.Generation, Session: created}
		}
		cmd := app.Client.Dispatch(event)
		if cmd != nil || app.State != AppStatePersonasPage || app.ActiveSession.ID != initial.ID {
			t.Fatal("background navigation hid the personas page")
		}
		if !slices.ContainsFunc(app.Sessions, func(session daemon.Session) bool { return session.ID == created.ID }) {
			t.Fatal("background session was lost instead of listed")
		}
	})
}

// A typed command must work even when there is no autocomplete selection.
func TestTypedPersonasOpensManagerWithoutSendingPrompt(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "s", Workspace: "/work"}
	app := NewWorkspace(conn, Bootstrap{}, session, session.Workspace, false, nil)
	defer app.Chat.Close()
	var cmds []tea.Cmd
	app.Chat.submitInput("/personas", &cmds)
	if len(cmds) != 1 || len(app.Chat.pendingUsers) != 0 {
		t.Fatalf("typed /personas should emit one local command, got %d commands and %d pending turns", len(cmds), len(app.Chat.pendingUsers))
	}
	if load := app.Client.Dispatch(cmds[0]()); app.State != AppStatePersonasPage || load == nil {
		t.Fatal("typed /personas did not open the manager and start its catalog load")
	}
}

func TestPersonaPickerWorkspaceTransitions(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	m := NewWorkspace(conn, Bootstrap{}, nil, "/work/project", false, nil)
	m.Client.Dispatch(widgets.PickerSelectMsg{ID: "new"})
	if m.State != AppStatePersonaPicker {
		t.Fatalf("state %v, want persona picker", m.State)
	}
	m.Client.Dispatch(personas.LoadFailedMsg{Gen: m.PersonaPicker.Generation(), Err: errors.New("catalog unavailable")})
	if m.State != AppStateSessionPicker {
		t.Fatalf("state %v after failed catalog, want session picker", m.State)
	}
	session := &daemon.Session{ID: "s", Workspace: "/work/project"}
	session.Status.Idle = true
	chatApp := NewWorkspace(conn, Bootstrap{}, session, session.Workspace, false, nil)
	defer chatApp.Chat.Close()
	chatApp.Client.Dispatch(ChatExecuteCommandMsg{Name: "/persona"})
	if chatApp.State != AppStatePersonaPicker {
		t.Fatalf("state %v, want persona picker", chatApp.State)
	}
	chatApp.Client.Dispatch(personas.LoadFailedMsg{Gen: chatApp.PersonaPicker.Generation(), ForSession: true, Err: errors.New("offline")})
	if chatApp.State != AppStateChat {
		t.Fatalf("state %v after failed session catalog, want chat", chatApp.State)
	}
}

// Mouse mode sends a click on a link to the client, so it must open the
// sign-in page itself. Only the page's own address: text from elsewhere, such
// as an account's label, can hold a link to anywhere.
func TestClickOpensOnlyTheSignInPagesOwnLink(t *testing.T) {
	const page = "https://login.example/authorize?client_id=albedo&state=7f3c"
	var opened []string
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	app := NewLoginWorkspace(conn, Bootstrap{}, "/work", "", func(url string) { opened = append(opened, url) })
	app.Client.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	app.Login.Step, app.Login.SignInURL = accounts.StepOAuth, page
	app.Login.Status = ansi.SetHyperlink("https://evil.example") + "forged" + ansi.ResetHyperlink()
	click := func(text string) {
		t.Helper()
		for y, row := range strings.Split(ansi.Strip(app.Client.View().Content), "\n") {
			before, _, found := strings.Cut(row, text)
			if !found {
				continue
			}
			_, cmd := app.Client.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: ansi.StringWidth(before) + 1, Y: y})
			if cmd != nil {
				cmd()
			}
			return
		}
		t.Fatalf("no %q on the sign-in screen:\n%s", text, ansi.Strip(app.Client.View().Content))
	}
	click("forged")
	if len(opened) != 0 {
		t.Fatalf("a link the screen does not offer opened %q", opened)
	}
	click("https://login.example")
	if !slices.Equal(opened, []string{page}) {
		t.Fatalf("clicking the sign-in link opened %q", opened)
	}
}

func TestClickWrappedComposer(t *testing.T) {
	property.Check(t, func(rt *rapid.T) {
		m := newTestChatModel(t, &daemon.Session{ID: "draft"})
		m.SetSize(rapid.IntRange(46, 88).Draw(rt, "width"), rapid.IntRange(23, 44).Draw(rt, "height"))
		draft := strings.Repeat("across the page ", 7) + "界target"
		m.TextArea.SetValue(draft)
		m.syncLayout()
		for y, line := range strings.Split(ansi.Strip(m.View()), "\n") {
			before, _, ok := strings.Cut(line, "target")
			if !ok {
				continue
			}
			m.handleInput(tea.MouseClickMsg{X: ansi.StringWidth(before), Y: y, Button: tea.MouseLeft})
			m.TextArea.InsertString("!")
			if got := m.TextArea.Value(); got != strings.Replace(draft, "target", "!target", 1) {
				rt.Fatalf("draft after click: %q", got)
			}
			return
		}
		rt.Fatalf("wrapped target missing from composer")
	})
}

// Source switching is a staged keyboard interaction. Daemon E2E cannot verify
// that previewing or cancelling it leaves the session's saved choice intact.

func TestEffortSourceSwitchStagesAndAppliesOnlyOnEnter(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "effort-test", Provider: "work", Model: "reasoner", Effort: "inherit"}
	m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	defer m.Close()
	m.SetSize(70, 20)
	m.effortDefault, m.effortProfile = "medium", "high"
	toggle := tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl}
	m.openEffortSelector([]string{"low", "medium", "high"})
	m, _ = m.Update(toggle)
	if m.selectedEffort() != "default" || m.Effort != "inherit" {
		t.Fatal("previewing a model default must not save it")
	}
	m, cmd := m.Update(keyEsc)
	if cmd != nil || m.Effort != "inherit" {
		t.Fatal("escape must discard the source preview")
	}
	// Escape closes the selector: the next key reaches the composer.
	m, _ = m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if len(m.effortOptions) != 0 || m.TextArea.Value() != "a" {
		t.Fatalf("escape left the selector open: options %q, composer %q", m.effortOptions, m.TextArea.Value())
	}
	m.TextArea.Reset()
	m.openEffortSelector([]string{"low", "medium", "high"})
	m, _ = m.Update(toggle)
	m, cmd = m.Update(keyEnter)
	if cmd == nil {
		t.Fatal("enter must apply the preview")
	}
	result, ok := cmd().(ChatExecuteCommandMsg)
	if !ok || result.Args != "default" {
		t.Fatalf("applied wrong choice: %#v", result)
	}
	// A second toggle restores profile inheritance even on a model with no
	// physical effort controls. This is how users can recover from an override.
	m.openEffortSelector(nil)
	m, _ = m.Update(toggle)
	m, _ = m.Update(toggle)
	_, cmd = m.Update(keyEnter)
	if got := cmd().(ChatExecuteCommandMsg).Args; got != "inherit" {
		t.Fatalf("did not restore profile: %q", got)
	}
}

func TestEffortResetSelectsTheActualDefaultLevel(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "reset-test", Provider: "work", Effort: "medium"}
	m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	defer m.Close()
	m.effortDefault, m.effortProfile = "low", "high"
	m.openEffortSelector([]string{"low", "medium", "high"})
	m, _ = m.Update(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
	if m.effortOptions[m.effortSelected] != "high" {
		t.Fatal("reset must select High itself, not a separate default row")
	}
	_, cmd := m.Update(keyEnter)
	if got := cmd().(ChatExecuteCommandMsg).Args; got != "inherit" {
		t.Fatalf("reset pinned a level rather than following the profile: %q", got)
	}
}

// Invalid profile defaults must remain inspectable without pretending that the
// target model supports them. Rendering and staged recovery belong to the TUI.
func TestUnsupportedInheritedEffortWarnsAndCanBypassProfile(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	chat := NewChatModel(&daemon.Session{ID: "invalid-effort", Provider: "work", Model: "reasoner", Effort: "inherit"}, daemon.NewChatClient(conn, "invalid-effort"))
	defer chat.Close()
	chat.SetSize(80, 24)
	chat.effortDefault, chat.effortProfile = "medium", "high"
	chat.openEffortSelector([]string{"low", "medium"})
	if !strings.Contains(chat.effortSelectorView(), "Unsupported") || !strings.Contains(chat.effortSelectorDescription(), "Unsupported") {
		t.Fatal("selector concealed unsupported inherited effort")
	}
	chat, _ = chat.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	if chat.selectedEffort() != "default" || chat.Effort != "inherit" || strings.Contains(chat.effortSelectorDescription(), "Unsupported") {
		t.Fatal("model default bypass failed or mutated saved intent")
	}
}

// The selector opens on the tier the session uses, so Enter without a move
// keeps it. The end-to-end flow checks that a move commits through the daemon.
func TestEffortSelectorOpensOnTheSessionsTier(t *testing.T) {
	levels := []string{"low", "medium", "high"}
	for _, tier := range levels {
		conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
		session := &daemon.Session{ID: "effort-test", Provider: "work", Model: "reasoner", Effort: tier}
		m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
		m.SetSize(70, 20)
		m.openEffortSelector(levels)
		if got := m.selectedEffort(); got != tier {
			t.Errorf("session at %q opened the selector on %q", tier, got)
		}
		m.Close()
	}
}

func TestTierSelectorOpensOnTheSessionsTierAndAppliesOnEnter(t *testing.T) {
	available := []daemon.TierOption{
		{ID: "standard", Label: "standard"},
		{ID: "fast", Label: "fast"},
		{ID: "ultrafast", Label: "ultrafast"},
	}
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "tier-test", Provider: "nexus", Model: "m", Tier: "ultrafast"}
	m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	defer m.Close()
	m.SetSize(70, 20)
	m.openCommandTier(&daemon.TierResult{Session: "ultrafast", Default: "standard", Source: "the endpoint's /models list", Status: "supported", Available: available})
	if len(m.tierOptions) != 4 || m.tierOptions[m.tierSelected].Value != "ultrafast" {
		t.Fatalf("selector opened on %#v", m.tierOptions[m.tierSelected])
	}
	if view := ansi.Strip(m.View()); strings.Contains(view, "/models list") || !strings.Contains(view, "tier · ultrafast") {
		t.Fatalf("selector view:\n%s", view)
	}
	m, cmd := m.Update(keyEnter)
	if cmd == nil {
		t.Fatal("enter must apply the choice")
	}
	if result, ok := cmd().(ChatExecuteCommandMsg); !ok || result.Name != "/tier" || result.Args != "ultrafast" {
		t.Fatalf("applied wrong choice: %#v", cmd())
	}
	m.openCommandTier(&daemon.TierResult{Session: "ultrafast", Default: "standard", Status: "supported", Available: available})
	if _, cmd = m.Update(keyEsc); cmd != nil || len(m.tierOptions) != 0 {
		t.Fatal("escape must close the selector without applying it")
	}
	m, _ = m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if m.TextArea.Value() != "a" {
		t.Fatalf("escape left the selector open: composer %q", m.TextArea.Value())
	}
	m.openCommandTier(&daemon.TierResult{Session: "", Default: "standard", Status: "supported", Available: available})
	if m.tierSelected != 0 {
		t.Fatalf("an unset tier opened on %#v", m.tierOptions[m.tierSelected])
	}
	_, cmd = m.Update(keyEnter)
	if got := cmd().(ChatExecuteCommandMsg).Args; got != "default" {
		t.Fatalf("default row sent %q", got)
	}
	m.openCommandTier(&daemon.TierResult{Session: "", Default: "standard", Status: "supported", Available: available})
	m, _ = m.Update(keyDown)
	_, cmd = m.Update(keyEnter)
	if got := cmd().(ChatExecuteCommandMsg).Args; got != "standard" {
		t.Fatalf("down then enter sent %q", got)
	}
}

func TestTierSelectorFillsTheFrameAndTakesClicks(t *testing.T) {
	available := []daemon.TierOption{
		{ID: "standard", Label: "standard"},
		{ID: "fast", Label: "fast"},
		{ID: "ultrafast", Label: "ultrafast"},
		{ID: "spot", Label: "spot"},
	}
	for _, height := range []int{20, 12} {
		conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
		session := &daemon.Session{ID: "tier-rows", Provider: "nexus", Model: "m"}
		m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
		m.SetSize(70, height)
		m.openCommandTier(&daemon.TierResult{Default: "standard", Status: "supported", Available: available})
		m.syncLayout()
		lines := strings.Split(ansi.Strip(m.View()), "\n")
		if len(lines) != height {
			t.Fatalf("height %d drew %d rows:\n%s", height, len(lines), strings.Join(lines, "\n"))
		}
		clicked := 0
		for y, line := range lines {
			label := strings.TrimPrefix(strings.TrimPrefix(line, "● "), "  ")
			i := slices.IndexFunc(m.tierOptions, func(option tierChoice) bool {
				return label == option.Label || label == option.Label+" · "+option.Note
			})
			if i < 0 {
				continue
			}
			m.handleInput(tea.MouseClickMsg{X: 3, Y: y, Button: tea.MouseLeft})
			if m.tierSelected != i {
				t.Fatalf("height %d: a click on %q selected %q", height, label, m.tierOptions[m.tierSelected].Label)
			}
			clicked++
		}
		if clicked != m.tierVisibleRows() {
			t.Fatalf("height %d: clicked %d of %d rows", height, clicked, m.tierVisibleRows())
		}
		m.Close()
	}
}

func TestSessionFactsAndModelSwitchCarryTheTier(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := daemon.Session{ID: "s", Workspace: "/work", Provider: "nexus", Model: "a", Tier: "ultrafast"}
	app := NewWorkspace(conn, Bootstrap{Sessions: []daemon.Session{session}}, &session, "/work", false, nil)
	defer app.Chat.Close()
	if app.Chat.Tier != "ultrafast" {
		t.Fatalf("chat opened on tier %q", app.Chat.Tier)
	}
	app.applyModelSelection(&daemon.ModelSelection{Provider: "nexus", Model: "b", Effort: "inherit", Tier: "", ETag: `"e2"`})
	if app.ActiveSession.Tier != "" || app.Chat.Tier != "" {
		t.Fatalf("model switch kept tier %q/%q", app.ActiveSession.Tier, app.Chat.Tier)
	}
	read := session
	read.Model, read.Tier = "b", "fast"
	app.applySessionFacts(sessionFactsMsg{SessionID: "s", Session: read})
	if app.ActiveSession.Tier != "fast" || app.Chat.Tier != "fast" {
		t.Fatalf("facts read left tier %q/%q", app.ActiveSession.Tier, app.Chat.Tier)
	}
}

// The saved default can reach the client as a settings refresh before the
// change is answered, so the notice compares with the default before it.
func TestModelSwitchSaysWhenNewSessionsStartElsewhere(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := daemon.Session{ID: "s", Workspace: "/work", Provider: "nexus", Model: "a"}
	app := NewWorkspace(conn, Bootstrap{Sessions: []daemon.Session{session}}, &session, "/work", false, nil)
	defer app.Chat.Close()
	saved := config.Profiles{Active: "nexus", ETag: `"p2"`, Providers: map[string]config.Settings{"nexus": {Model: "b"}}}
	app.Profiles = saved
	for startedOn, want := range map[string]int{"nexus/a": 1, "nexus/b": 0} {
		selection := daemon.ModelSelection{Profiles: &saved, Provider: "nexus", Model: "b", Effort: "inherit", ETag: `"e2"`}
		app.handleModelChangedMsg(modelChangedMsg{Selection: &selection, StartedOn: startedOn, SessionID: "s", Gen: app.ModelGen})
		if len(app.Chat.Notices) != want || want == 1 && app.Chat.Notices[0].Message != "new sessions now start on nexus/b" {
			t.Fatalf("from %s: notices = %+v, want %d", startedOn, app.Chat.Notices, want)
		}
	}
}

// A choice made in a busy session shows beside the value it replaces until the
// daemon reports it applied, and the selectors open on it.
func TestAChoiceInABusySessionShowsAsPendingUntilItApplies(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := daemon.Session{ID: "s", Workspace: "/work", Provider: "nexus", Model: "a", Tier: "fast", Effort: "low"}
	app := NewWorkspace(conn, Bootstrap{Sessions: []daemon.Session{session}}, &session, "/work", false, nil)
	defer app.Chat.Close()
	app.State = AppStateChat
	app.Chat.Status = daemon.AgentStatus{Running: true}
	available := []daemon.TierOption{{ID: "fast", Label: "fast"}, {ID: "slow", Label: "slow"}}
	app.handleCommandExecutedMsg(commandExecutedMsg{Name: "/tier", SessionID: "s", TierResult: &daemon.TierResult{Session: "fast", Status: "supported", Available: available}})
	if len(app.Chat.tierOptions) != 3 {
		t.Fatalf("a busy session refused the tier selector: %#v", app.Chat.tierOptions)
	}
	app.Chat.tierOptions = nil

	pending := &daemon.PendingSwitch{Tier: &protocol.PendingChoice{Value: new("slow")}}
	app.handleCommandExecutedMsg(buildCommandExecutedMsg("/tier", "slow", "s", 0, daemon.CommandResult{Tier: &daemon.TierResult{Session: "fast", Pending: pending}}, ""))
	pending = &daemon.PendingSwitch{Tier: &protocol.PendingChoice{Value: new("slow")}, Effort: &protocol.PendingChoice{Value: new("high")}}
	app.handleCommandExecutedMsg(buildCommandExecutedMsg("/effort", "high", "s", 0, daemon.CommandResult{Effort: &daemon.EffortResult{Effort: "low", Pending: pending}}, ""))
	if header := ansi.Strip(app.Chat.header(100)); !strings.Contains(header, "fast") || !strings.Contains(strings.ToLower(header), "low → slow") || !strings.Contains(strings.ToLower(header), "high") {
		t.Fatalf("header %q", header)
	}
	app.Chat.openEffortSelector([]string{"low", "high"})
	if got := app.Chat.selectedEffort(); got != "high" {
		t.Fatalf("effort selector opened on %q", got)
	}
	app.Chat.effortOptions = nil
	app.Chat.openCommandTier(&daemon.TierResult{Session: "fast", Status: "supported", Available: available})
	if got := app.Chat.tierOptions[app.Chat.tierSelected].Value; got != "slow" {
		t.Fatalf("tier selector opened on %q", got)
	}
	app.Chat.tierOptions = nil

	read := session
	read.Tier, read.Effort = "slow", "high"
	app.applySessionFacts(sessionFactsMsg{SessionID: "s", Session: read})
	if header := ansi.Strip(app.Chat.header(100)); strings.Contains(header, "→") {
		t.Fatalf("an applied choice still shows as pending: %q", header)
	}
}

// terminalStyle is how a terminal words an OSC 5522 read reply.
type terminalStyle struct {
	// id names the request's id as kitty and ghostty echo it; foot leaves it out.
	id string
	// chunk is the raw bytes of each DATA packet; the protocol says 4096.
	chunk int
	// okPerMime opens each requested mime type with its own OK and ends the
	// run with an empty section for the second, as foot does.
	okPerMime bool
}

// pasteReply plays a terminal answering an image read with data: the reply
// packets as the terminal writes them.
func pasteReply(style terminalStyle, data []byte) []uv.UnknownOscEvent {
	b64 := base64.StdEncoding.EncodeToString
	packet := func(meta, payload string) uv.UnknownOscEvent {
		if style.id != "" {
			meta += ":id=" + style.id
		}
		return uv.UnknownOscEvent("\x1b]5522;" + meta + ";" + payload + "\x1b\\")
	}
	mime := func(name string) string { return "type=read:status=DATA:mime=" + b64([]byte(name)) }
	events := []uv.UnknownOscEvent{packet("type=read:status=OK", "")}
	for len(data) > 0 {
		n := min(len(data), style.chunk)
		events = append(events, packet(mime("image/png"), b64(data[:n])))
		data = data[n:]
	}
	if style.okPerMime {
		events = append(events, packet("type=read:status=OK", ""), packet(mime("image/jpeg"), ""))
	}
	return append(events, packet("type=read:status=DONE", ""))
}

func TestTerminalClipboardReadAnswers(t *testing.T) {
	// noise keeps the PNG past one 4096-byte chunk
	noise := image.NewRGBA(image.Rect(0, 0, 64, 64))
	state := uint64(1)
	for i := range noise.Pix {
		noise.Pix[i] = nextNoiseByte(&state)
	}
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, noise); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		style   func(pending string) terminalStyle
		name    string
		wantImg bool
	}{
		{name: "echoed id", style: func(pending string) terminalStyle { return terminalStyle{id: pending, chunk: 4096} }, wantImg: true},
		{name: "foot", style: func(string) terminalStyle { return terminalStyle{chunk: 4099, okPerMime: true} }, wantImg: true},
		{name: "another client's id", style: func(string) terminalStyle { return terminalStyle{id: "someone-else", chunk: 4096} }, wantImg: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestChatModel(t, &daemon.Session{ID: "s"})
			m.terminalClipboard.Reset()
			m.readTerminalClipboard()
			pending := "test-id"
			m.terminalClipboard.Reset()
			m.terminalClipboard.Begin(pending, false)
			var done *ClipboardImagePastedMsg
			for _, event := range pasteReply(tc.style(pending), pngBytes.Bytes()) {
				cmd, handled := m.handleTerminalClipboard(event)
				if !handled {
					t.Fatalf("%q was not handled", event)
				}
				if cmd != nil {
					msg := cmd().(ClipboardImagePastedMsg)
					done = &msg
				}
			}
			if !tc.wantImg {
				if done != nil || !m.terminalClipboard.Active() {
					t.Fatalf("a reply to another request ended the read: %+v", done)
				}
				return
			}
			if done == nil || done.Err != nil || done.Image == nil {
				t.Fatalf("read did not yield an image: %+v", done)
			}
		})
	}
}

// FuzzWindowTitle checks OSC title sanitization against untrusted text.
func FuzzWindowTitle(f *testing.F) {
	f.Add("hello world", "sess-1", 120, []byte("«data PNGf89504e47»"))
	f.Add("\x1b]2;injected\x07\x1b[31mred\x1b[0m\x1b_APC\x1b\\\x1bPDCS\x1b\\", "\x1b]0;bad\a", 20, []byte("  «data JPEGffd8ffe0» \n"))
	f.Add("bidi\u202eoverride\u2066zero\u200bwidth\u2028sep\u2029para\x00\x07\x7f\u009b", "id", 10, []byte("«data PNGf»"))
	f.Add("\xff\xfe\x80\xc0\xaf日本語テスト👨‍👩‍👧‍👦", "\xff\xfe", 5, []byte("«data \xff\xfe\x80\x81abcd»"))
	f.Add(strings.Repeat("界", 200), "full-id", 0, []byte("«data PNGf0»"))
	f.Add("   \t\r\n   ", "", -1, []byte("not applescript"))

	f.Fuzz(func(t *testing.T, title, id string, limit int, appleRaw []byte) {
		if len(title) > 4*1024 || len(id) > 1024 || len(appleRaw) > 8*1024 {
			return
		}

		// 1. titleText invariants: valid UTF-8, trimmed, printable-only, bounded.
		got := titleText(title, limit)
		if !utf8.ValidString(got) {
			t.Fatalf("titleText produced invalid UTF-8: %q", got)
		}
		if strings.TrimSpace(got) != got {
			t.Fatalf("titleText was not trimmed: %q", got)
		}
		if limit > 0 && utf8.RuneCountInString(got) > limit {
			t.Fatalf("titleText rune count %d exceeded limit %d: %q", utf8.RuneCountInString(got), limit, got)
		}
		for _, r := range got {
			if !unicode.IsPrint(r) {
				t.Fatalf("titleText leaked non-printable rune %U in %q", r, got)
			}
		}

		// 2. windowTitle invariants across all modes.
		session := &daemon.Session{ID: id, Title: title}
		if off := windowTitle(titleOff, session); off != "" {
			t.Fatalf("titleOff returned non-empty %q", off)
		}
		for _, mode := range []titleMode{titleName, titleWithID} {
			wt := windowTitle(mode, session)
			if !utf8.ValidString(wt) {
				t.Fatalf("windowTitle produced invalid UTF-8: %q", wt)
			}
			for _, r := range wt {
				if !unicode.IsPrint(r) {
					t.Fatalf("windowTitle leaked non-printable rune %U in %q", r, wt)
				}
			}
		}
	})
}

// FuzzClipboardModeReport ignores unrelated modes and accepts any mode value.
func FuzzClipboardModeReport(f *testing.F) {
	f.Add(true, uint8(1))
	f.Add(false, uint8(255))
	f.Fuzz(func(t *testing.T, probing bool, modeVal uint8) {
		m := ChatModel{SessionID: "s", Generation: 1}
		m.terminalClipboard.Begin("fuzz-1", probing)
		cmd, handled := m.handleTerminalClipboard(tea.ModeReportMsg{Mode: ansi.DECMode(5521), Value: ansi.ModeSetting(modeVal)})
		if handled || cmd != nil {
			t.Fatal("unrelated mode was handled")
		}
		_, handled = m.handleTerminalClipboard(tea.ModeReportMsg{Mode: kittyClipboardMode, Value: ansi.ModeSetting(modeVal)})
		if !handled {
			t.Fatal("clipboard mode was not handled")
		}
	})
}

func pastedLog(label string, count int) string {
	lines := make([]string, count)
	for i := range lines {
		lines[i] = fmt.Sprintf("%s line %d", label, i)
	}
	return strings.Join(lines, "\n")
}

// Long pastes collapse into markers, one backspace removes a whole marker and
// its paste, and the submission carries each kept paste beside the marker
// that places it, which the daemon expands for the model.
func TestPasteMarkersTravelWithTheirPastes(t *testing.T) {
	var mu sync.Mutex
	var admitted map[string]any
	conn := commandTestConnection(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/sessions/test/inputs/") {
			testwire.WriteProblem(w, http.StatusNotFound, "not_found", r.URL.Path)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(body, &admitted)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(testwire.Input("test", strings.TrimPrefix(r.URL.Path, "/sessions/test/inputs/"), "message", "pending"))
	})
	m := NewChatModel(&daemon.Session{ID: "test", Workspace: "/work"}, daemon.NewChatClient(conn, "test"))
	t.Cleanup(m.Close)
	m.SetSize(100, 40)
	typeText := func(s string) {
		for _, r := range s {
			m, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	logs := pastedLog("log", 30)
	typeText("first ")
	m, _ = m.Update(tea.PasteMsg{Content: logs})
	m, _ = m.Update(tea.PasteMsg{Content: pastedLog("dropped", 12)})
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	typeText(" end")

	var cmds []tea.Cmd
	m.submitPrompt(m.TextArea.Value(), &cmds)
	var sent *ChatTurnSentMsg
	for _, cmd := range cmds {
		if cmd == nil {
			continue
		}
		if msg, ok := cmd().(ChatTurnSentMsg); ok {
			sent = &msg
		}
	}
	if sent == nil || sent.Err != nil {
		t.Fatalf("the submission failed: %+v", sent)
	}
	mu.Lock()
	defer mu.Unlock()
	text, _ := admitted["text"].(string)
	var pastes []string
	raw, _ := admitted["pastes"].([]any)
	for _, paste := range raw {
		value, _ := paste.(string)
		pastes = append(pastes, value)
	}
	if text != "first [Paste #1, +30 lines] end" || !slices.Equal(pastes, []string{logs}) {
		t.Fatalf("admitted %q with pastes %d; want the first paste in place and the removed one gone", text, len(pastes))
	}
}

func nextNoiseByte(state *uint64) byte {
	*state += 0x9e3779b97f4a7c15
	z := *state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return byte((z ^ (z >> 31)) & 0xff)
}

func TestOnePromptSharesTheWebBudget(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	one := pastedImage{Bytes: media.MaxImageBytes}
	if !m.fitsOneMessage([]pastedImage{one, one, one, one}) {
		t.Fatal("four pictures at the byte budget were refused")
	}
	if m.fitsOneMessage([]pastedImage{one, one, one, one, one}) {
		t.Fatal("five pictures at the byte budget were allowed")
	}
	if len(m.Notices) != 1 || !strings.Contains(m.Notices[0].Message, "20 MiB") {
		t.Fatalf("notices = %+v, want one naming the budget", m.Notices)
	}
}

// a chunk may end on an odd size, whose pad byte the file does not hold.
func TestPictureReadsAWebpThatEndsOnAnOddChunk(t *testing.T) {
	chunk := append([]byte("XXXX"), 3, 0, 0, 0)
	chunk = append(chunk, 1, 2, 3)
	data := append([]byte("RIFF"), byte((4+len(chunk))&0xff), 0, 0, 0)
	data = append(data, "WEBP"...)
	data = append(data, chunk...)
	if _, err := clipboard.DecodeImage(data); err == nil || !strings.Contains(err.Error(), "is invalid or incomplete") {
		t.Fatalf("error = %v, want a webp without dimensions named", err)
	}
}

func TestPictureSaysWhenAWebpCannotBeFitted(t *testing.T) {
	// a VP8X header alone: 30000x10, past the edge.
	data, err := base64.StdEncoding.DecodeString("UklGRhYAAABXRUJQVlA4WAoAAAAAAAAAL3UACQAA")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clipboard.DecodeImage(data); err == nil || !strings.Contains(err.Error(), "webp cannot be re-encoded") {
		t.Fatalf("error = %v, want a webp it cannot fit named", err)
	}
}

func makeFuzzPNG(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 17 & 0xff), G: uint8(y * 31 & 0xff), B: 0x80, A: 0xff})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func makeFuzzPNGHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	_ = binary.Write(&buf, binary.BigEndian, uint32(13))
	buf.WriteString("IHDR")
	_ = binary.Write(&buf, binary.BigEndian, w)
	_ = binary.Write(&buf, binary.BigEndian, h)
	buf.Write([]byte{8, 6, 0, 0, 0})
	_ = binary.Write(&buf, binary.BigEndian, uint32(0))
	return buf.Bytes()
}

// FuzzThumbnails covers Kitty thumbnail transmission and placeholder grids.
func FuzzThumbnails(f *testing.F) {
	vp8x, _ := base64.StdEncoding.DecodeString("UklGRhYAAABXRUJQVlA4WAoAAAAAAAAAtwsAEwAA")
	vp8l, _ := base64.StdEncoding.DecodeString("UklGRhIAAABXRUJQVlA4TAYAAAAvAMgDAAA=")
	vp8, _ := base64.StdEncoding.DecodeString("UklGRhYAAABXRUJQVlA4IAoAAAAAAACdASqABzgE")

	f.Add(makeFuzzPNG(4, 3), 4, 3, uint8(16), false)
	f.Add(makeFuzzPNG(300, 100), 300, 100, uint8(255), true)
	f.Add(makeFuzzPNGHeader(0x7fffffff, 0x7fffffff), math.MaxInt, 1, uint8(0), false)
	f.Add(makeFuzzPNGHeader(0, 0), 1, math.MaxInt, uint8(42), true)
	f.Add(vp8x, 3000, 20, uint8(17), false)
	f.Add(vp8l, 2049, 16, uint8(18), false)
	f.Add(vp8, 1920, 1080, uint8(19), false)
	f.Add([]byte("RIFF\x10\x00\x00\x00WEBPVP8 \x00\x00"), 0, 0, uint8(20), false)
	f.Add([]byte("RIFF\xff\xff\xff\xffWEBPVP8X\xff\xff\xff\xff"), -5, -5, uint8(21), true)
	f.Add([]byte("RIFF\x0f\x00\x00\x00WEBPXXXX\x03\x00\x00\x00\x01\x02\x03"), 16384, 16384, uint8(22), false)
	f.Add([]byte{}, 20000, 20000, uint8(23), false)

	f.Fuzz(func(t *testing.T, raw []byte, w, h int, id uint8, wrapped bool) {
		if len(raw) > 64*1024 {
			return
		}

		// 3. thumbnailCells must always fit within [1..thumbCols] x [1..thumbRows].
		cols, rows := thumbnailCells(w, h)
		if cols < 1 || cols > thumbCols || rows < 1 || rows > thumbRows {
			t.Fatalf("thumbnailCells(%d, %d) = (%d, %d) out of bounds", w, h, cols, rows)
		}

		// 4. placeholderRows invariants.
		grid := placeholderRows(thumbnail{id: int(id), cols: cols, rows: rows})
		if len(grid) != rows {
			t.Fatalf("placeholderRows returned %d rows, want %d", len(grid), rows)
		}
		for r, line := range grid {
			if gotW := ansi.StringWidth(line); gotW != cols {
				t.Fatalf("placeholder row %d width=%d want %d", r, gotW, cols)
			}
			runes := []rune(ansi.Strip(line))
			if len(runes) != cols*3 {
				t.Fatalf("placeholder row %d rune count=%d want %d", r, len(runes), cols*3)
			}
			for c := range cols {
				if runes[c*3] != kitty.Placeholder || runes[c*3+1] != kitty.Diacritic(r) || runes[c*3+2] != kitty.Diacritic(c) {
					t.Fatalf("placeholder cell (%d,%d) mismatch", r, c)
				}
			}
		}

		// 5. transmitThumbnail on raw bytes (only when decodable by stdlib image
		// with bounded pixel budget so crafted PNG bombs don't OOM during fuzzing).
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(raw)); err == nil &&
			cfg.Width > 0 && cfg.Height > 0 && int64(cfg.Width)*int64(cfg.Height) <= 1_000_000 {
			thumb, seq, ok := transmitThumbnail(
				graphics{supported: true, wrapped: wrapped},
				daemon.ImageAttachment{Data: base64.StdEncoding.EncodeToString(raw)},
			)
			if ok {
				if thumb.id < 16 || thumb.id > 255 {
					t.Fatalf("transmitThumbnail id=%d out of [16,255]", thumb.id)
				}
				if thumb.cols < 1 || thumb.cols > thumbCols || thumb.rows < 1 || thumb.rows > thumbRows {
					t.Fatalf("transmitThumbnail size %dx%d out of bounds", thumb.cols, thumb.rows)
				}
				if seq == "" || !strings.HasSuffix(seq, "\x1b\\") {
					t.Fatalf("transmitThumbnail sequence missing ST terminator")
				}
			}
		}
	})
}

// An idle chat polls its started sessions rarely, so a session started from a
// suggestion went missing from it until the next poll.
func TestAStartedSuggestionListsItsSessionAtOnce(t *testing.T) {
	m := startedChat(t)
	m.artifactConn = daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	settle := func(msg ChatQuestionsSettledMsg) bool {
		msg.SessionID, msg.Generation = m.SessionID, m.Generation
		before := m.startedPoll
		m.handleQuestionsSettledMsg(msg)
		return m.startedPoll != before
	}
	decision := questions.Decision{SetID: "q", Index: 1}
	if !settle(ChatQuestionsSettledMsg{Decision: decision}) {
		t.Error("a started suggestion did not read the started sessions")
	}
	if settle(ChatQuestionsSettledMsg{Decision: decision, Err: errors.New("refused")}) || settle(ChatQuestionsSettledMsg{}) {
		t.Error("read the started sessions when nothing could have started")
	}
}
