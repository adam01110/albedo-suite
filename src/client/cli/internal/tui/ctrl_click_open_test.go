package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"albedo/cli/internal/daemon"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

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
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + opened + ".tmp && mv " + opened + ".tmp " + opened + "\n"
	if err := os.WriteFile(filepath.Join(bin, "zed"), []byte(script), 0o700); err != nil { //nolint:gosec // executable test stub script in TempDir
		t.Fatal(err)
	}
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
		_ = os.Remove(opened)
		app.Client.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft, Mod: tea.ModCtrl})
		_, cmd := app.Client.Update(tea.MouseReleaseMsg{X: x, Y: y, Button: tea.MouseLeft, Mod: tea.ModCtrl})
		if cmd == nil {
			t.Fatalf("ctrl-click on %q opened nothing:\n%s", text, view())
		}
		if done, ok := cmd().(FileOpenResultMsg); !ok || done.Err != nil {
			t.Fatalf("ctrl-click on %q did not open a file: %#v", text, done)
		}
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got, err := os.ReadFile(opened); err == nil { //nolint:gosec // reads output file written by test stub in TempDir
				return strings.TrimSpace(string(got))
			}
		}
		t.Fatalf("the editor never ran for %q", text)
		return ""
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
