package tui

import (
	"os"
	"testing"

	"albedo/cli/internal/daemon"
)

// TestMain opens composers in INSERT, as upstream's do, so upstream's tests
// type without entering it first, and shows amounts in dollars. Suite tests of the NORMAL default opt back
// in with normalComposer.
func TestMain(m *testing.M) {
	startsNormal = composerStartsNormal
	composerStartsNormal = false
	// Amounts are asserted in dollars whatever currency the developer set.
	_ = os.Unsetenv("ALBEDO_CURRENCY")
	os.Exit(m.Run())
}

// normalComposer opens the test's composers in NORMAL, the suite's default.
func normalComposer(t *testing.T) {
	t.Helper()
	composerStartsNormal = true
	t.Cleanup(func() { composerStartsNormal = false })
}

// startsNormal is composerStartsNormal as the program sets it.
var startsNormal bool

func TestVimComposerStartsNormal(t *testing.T) {
	if !startsNormal {
		t.Fatal("the composer no longer opens in NORMAL")
	}
	normalComposer(t)
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	if !m.vim.normal {
		t.Fatal("a new chat opened in INSERT")
	}
}
