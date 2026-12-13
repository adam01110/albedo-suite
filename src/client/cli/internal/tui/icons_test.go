package tui

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/tui/chrome"

	"github.com/charmbracelet/x/ansi"
)

func TestCallGlyphFollowsIcons(t *testing.T) {
	saved := chrome.Icon
	t.Cleanup(func() { chrome.UseIcons(saved) })
	icons := chrome.DefaultIcons
	icons.CallSucceeded, icons.CallFailed, icons.CallPending = "Y", "N", "?"
	chrome.UseIcons(icons)
	ok, failed := true, false
	for _, c := range []struct {
		act  daemon.ToolActivity
		want string
	}{{daemon.ToolActivity{OK: &ok}, "Y"}, {daemon.ToolActivity{OK: &failed}, "N"}, {daemon.ToolActivity{}, "?"}} {
		if got := callGlyph(c.act); !strings.Contains(got, c.want) {
			t.Errorf("callGlyph = %q, want %q", got, c.want)
		}
	}
}

// TestIconsDrawSuiteMarks overrides every status mark the suite draws and
// finds each override where it is drawn.
func TestIconsDrawSuiteMarks(t *testing.T) {
	saved := chrome.Icon
	t.Cleanup(func() { chrome.UseIcons(saved) })
	icons := chrome.DefaultIcons
	icons.StatusReady, icons.StatusOff, icons.StatusFailed = "R", "O", "F"
	icons.StatusLimited, icons.StatusDone, icons.Changed = "L", "D", "C"
	chrome.UseIcons(icons)
	limited := time.Now().Add(time.Hour).Format(time.RFC3339)
	for _, c := range []struct {
		name, got, want string
	}{
		{"ready account", first(accountState(daemon.Account{})), "R"},
		{"disabled account", first(accountState(daemon.Account{Disabled: true})), "O"},
		{"signed-out account", first(accountState(daemon.Account{NeedsSignIn: true})), "F"},
		{"limited account", first(accountState(daemon.Account{LimitedUntil: limited})), "L"},
		{"account lead", accountLead(daemon.Account{NeedsSignIn: true}), "F"},
		{"ready lead", accountLead(daemon.Account{}), "R"},
	} {
		if !strings.Contains(c.got, c.want) {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	m := &ChatModel{}
	rows := m.glanceRows(sidebarGlance{Title: "activity", Rows: []PageRow{
		{Text: "a", Tone: ToneActive}, {Text: "b", Tone: ToneMuted}, {Text: "c"},
	}}, 4)
	if got := ansi.Strip(strings.Join(rows, "\n")); !strings.Contains(got, "R a") || !strings.Contains(got, "D b") || !strings.Contains(got, "O c") {
		t.Errorf("sidebar marks = %q", got)
	}
}

func first(s ...string) string { return s[0] }

// TestIconsAvoidPrivateUse keeps Nerd Font glyphs out of the source: a glyph
// a terminal may lack belongs in chrome.Icons, where icons.json can set it.
func TestIconsAvoidPrivateUse(t *testing.T) {
	privateUse := &unicode.RangeTable{
		R16: []unicode.Range16{{Lo: 0xe000, Hi: 0xf8ff, Stride: 1}},
		R32: []unicode.Range32{{Lo: 0xf0000, Hi: 0x10fffd, Stride: 1}},
	}
	for _, dir := range []string{".", "chrome", "agents"} {
		paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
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
