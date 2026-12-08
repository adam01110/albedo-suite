package tui

import (
	"testing"
	"time"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/property"

	tea "charm.land/bubbletea/v2"
	"pgregory.net/rapid"
)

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
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.TextArea.SetValue("one two three")
	// The suite's composer starts in NORMAL; A appends at the end of the line.
	m.handleInput(tea.KeyPressMsg{Code: 'A', Text: "A"})
	now := time.Now()
	m.backspace = heldBackspace{since: now.Add(-2 * holdChars), last: now}
	m.handleInput(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if got := m.TextArea.Value(); got != "one two " {
		t.Fatalf("composer = %q, want the last word gone", got)
	}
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
