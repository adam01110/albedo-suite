package tui

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"albedo/cli/internal/terminalclient/chrome"

	"github.com/charmbracelet/x/ansi"
)

// TestIconsDrawSidebarMarks overrides the sidebar's status marks and finds
// each override where it is drawn.
func TestIconsDrawSidebarMarks(t *testing.T) {
	saved := chrome.Icon
	t.Cleanup(func() { chrome.UseIcons(saved) })
	icons := chrome.DefaultIcons
	icons.StatusReady, icons.StatusOff, icons.StatusDone = "R", "O", "D"
	chrome.UseIcons(icons)
	m := &ChatModel{}
	rows := m.glanceRows(sidebarGlance{Title: "activity", Rows: []PageRow{
		{Text: "a", Tone: ToneActive}, {Text: "b", Tone: ToneMuted}, {Text: "c"},
	}}, 4)
	if got := ansi.Strip(strings.Join(rows, "\n")); !strings.Contains(got, "R a") || !strings.Contains(got, "D b") || !strings.Contains(got, "O c") {
		t.Errorf("sidebar marks = %q", got)
	}
}

// TestIconsAvoidPrivateUse keeps Nerd Font glyphs out of the source: a glyph
// a terminal may lack belongs in chrome.Icons, where icons.json can set it.
func TestIconsAvoidPrivateUse(t *testing.T) {
	privateUse := &unicode.RangeTable{
		R16: []unicode.Range16{{Lo: 0xe000, Hi: 0xf8ff, Stride: 1}},
		R32: []unicode.Range32{{Lo: 0xf0000, Hi: 0x10fffd, Stride: 1}},
	}
	// The TUI's packages and the shared chrome, whose Icons hold the glyphs.
	for _, root := range []string{".", "../terminalclient/chrome"} {
		var paths []string
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
				paths = append(paths, path)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			data, err := os.ReadFile(path) //nolint:gosec // G304: package sources
			if err != nil {
				t.Fatal(err)
			}
			// Unquote escapes such as \U000F14FB so they count as the glyph.
			text := string(data)
			for _, field := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' }) {
				if strings.ContainsFunc(field, func(r rune) bool { return unicode.Is(privateUse, r) }) {
					t.Errorf("%s: private-use glyph in %q", path, field)
				}
				for _, lit := range quoted(field) {
					if s, err := strconv.Unquote(lit); err == nil && strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(privateUse, r) }) {
						t.Errorf("%s: private-use escape in %q", path, field)
					}
				}
			}
		}
	}
}

// quoted is the double-quoted literals on a source line.
func quoted(line string) []string {
	var out []string
	for {
		start := strings.IndexByte(line, '"')
		if start < 0 {
			return out
		}
		end := start + 1
		for end < len(line) && line[end] != '"' {
			if line[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(line) {
			return out
		}
		out = append(out, line[start:end+1])
		line = line[end+1:]
	}
}
