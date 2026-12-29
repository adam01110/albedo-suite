// Zero-value and degenerate-input property tests for the suite's Go TUI
// renders: a year, a day, a reading or a cost that carries a zero stamp, a
// negative or overflowing count, an empty series or a single one must still
// draw, never panic, and never invent a figure it cannot read back.
//
// The counters here are wire types (int64, no lower bound) and the stamps are
// RFC3339 strings, so every value below can reach a render from the daemon.
package tui

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
)

// zeroBadNumber is why a rendered figure cannot be read back as one, or "".
func zeroBadNumber(s string) string {
	for _, bad := range []string{"NaN", "nan", "Inf", "inf", "e+", "E+", "%!d", "%!f", "%!s"} {
		if strings.Contains(s, bad) {
			return "renders " + bad
		}
	}
	return ""
}

// TestPropZeroChatFooterShare keeps the footer's context share a whole
// percentage of a window the client knows.
func TestPropZeroChatFooterShare(t *testing.T) {
	for _, window := range []int{1, 200_000, math.MaxInt32} {
		for _, prompt := range []int64{0, 1, 999, 200_000, math.MaxInt32} {
			m := ChatModel{Usage: &daemon.Usage{Model: new("m"), PromptTokens: &prompt}}
			w, model := window, "m"
			m.window, m.windowModel = &w, &model
			_, short := m.contextStat()
			text := ansi.Strip(short)
			if bad := zeroBadNumber(text); bad != "" {
				t.Errorf("window %d prompt %d: footer %q: %s", window, prompt, text, bad)
			}
			if i := strings.LastIndex(text, "("); i >= 0 {
				var pct int
				if _, err := fmt.Sscanf(strings.TrimSuffix(text[i:], "%)"), "(%d", &pct); err == nil && pct < 0 {
					t.Errorf("window %d prompt %d: share %q is not a percentage", window, prompt, text[i:])
				}
			}
		}
	}
}
