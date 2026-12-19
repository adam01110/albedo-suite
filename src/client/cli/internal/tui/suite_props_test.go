package tui

import (
	"fmt"
	"math/rand"
	"testing"

	"albedo/cli/internal/terminalclient/chrome"
)

// propsSeed keeps generated cases the same from run to run.
func propsSeed(n int64) *rand.Rand {
	return rand.New(rand.NewSource(n)) //nolint:gosec // G404: deterministic PRNG for reproducible property tests
}

func base16Fixture() [16]string {
	var p [16]string
	for i := range p {
		p[i] = fmt.Sprintf("#%02x%02x%02x", i*13+1, i*11+2, i*7+3)
	}
	return p
}

func saveBase16State(t *testing.T) {
	t.Helper()
	ink, styles := chrome.CurrentInk, chrome.DefaultStyles
	t.Cleanup(func() { chrome.CurrentInk, chrome.DefaultStyles = ink, styles })
}
