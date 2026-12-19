package transcript

import (
	"fmt"
	"strings"
	"testing"

	"albedo/cli/internal/terminalclient/chrome"

	"github.com/alecthomas/chroma/v2/lexers"
)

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

func TestBase16HighlightKeepsTrueColor(t *testing.T) {
	saveBase16State(t)
	p := base16Fixture()
	chrome.UseBase16Theme(p)
	lines := highlightLines([]string{"var x = 1"}, lexers.Get("go"), nil)
	if !strings.Contains(lines[0], "38;2;") || strings.Contains(lines[0], "38;5;") {
		t.Fatalf("highlight quantized: %q", lines)
	}
}
