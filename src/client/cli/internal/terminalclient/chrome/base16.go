package chrome

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"charm.land/lipgloss/v2"
)

// Base16 themes (albedo-suite): an explicit palette file colors every screen
// in place of the ramp mixed from the terminal's colors.

var base16Hex = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// hintKeyStyle draws a hint's key. A Base16 palette keeps keys in its
// foreground text, as before upstream moved them to the bold accent, so
// footers stay quiet beside the palette's own accents (albedo-suite).
func hintKeyStyle() lipgloss.Style {
	if CurrentInk.Base16() {
		return DefaultStyles.Muted
	}
	return DefaultStyles.Prompt.Bold(true)
}

// Background is the terminal's background color, empty when unknown.
func (c Ink) Background() string { return c.bg }

// Base16 reports whether the ink came from an explicit Base16 palette.
func (c Ink) Base16() bool { return c.base16[0] != "" }

// base16Hues are a palette's identity hues, in the order identityHues sets.
func base16Hues(p [16]string) [8]string {
	return [...]string{p[14], p[12], p[8], p[10], p[11], p[13], p[9], p[15]}
}

// An explicit palette bypasses terminal queries, including unreliable multiplexer replies.
func loadBase16Theme() (bool, error) {
	data, path, err := readOverride("ALBEDO_THEME_FILE", "theme.json", "theme")
	if data == nil || err != nil {
		return false, err
	}
	palette, err := parseBase16Theme(data)
	if err != nil {
		return false, fmt.Errorf("parse Albedo theme %s: %w", path, err)
	}
	UseBase16Theme(palette)
	return true, nil
}

func parseBase16Theme(data []byte) ([16]string, error) {
	var values map[string]string
	var palette [16]string
	if err := json.Unmarshal(data, &values); err != nil {
		return palette, err
	}
	for i := range palette {
		key := fmt.Sprintf("base%02X", i)
		value := values[key]
		if !base16Hex.MatchString(value) {
			return palette, fmt.Errorf("%s must be #RRGGBB", key)
		}
		palette[i] = strings.ToLower(value)
	}
	if len(values) != len(palette) {
		return palette, errors.New("expected exactly 16 Base16 colors")
	}
	return palette, nil
}

// UseBase16Theme colors every screen from p alone. The orchestrator's palette
// takes the slots as they are rather than adapting them to the background.
func UseBase16Theme(p [16]string) {
	UseInk(Ink{
		Code: p[5], Secondary: p[4], Decor: p[3], busy: p[14], codeBg: p[1],
		surface: p[2], added: p[1], removed: p[1], BrandFrom: p[12], BrandTo: p[14],
		success: p[11], warning: p[10], failure: p[8],
		bg: p[0], Heading: p[13], Strong: p[10], InlineCode: p[11], Link: p[13], Math: p[12],
		base16: p,
	})
	hues := base16Hues(p)
	agents := &agentPalette{Hues: make([]RGB, len(hues)), You: *ParseHex(p[12]), Mail: *ParseHex(p[10]), Faint: *ParseHex(p[4]), Decor: *ParseHex(p[3]), Hi: *ParseHex(p[5])}
	for i, hue := range hues {
		agents.Hues[i] = *ParseHex(hue)
	}
	CurrentInk.agents = agents
	fg := func(c string) lipgloss.Style { return lipgloss.NewStyle().Foreground(lipgloss.Color(c)) }
	DefaultStyles.You = fg(p[12])
	DefaultStyles.Agent = fg(p[14])
}

// File labels keep their hue family without introducing colors outside the configured palette.
func base16Nearest(hex string) string {
	p := CurrentInk.base16
	c := ParseHex(hex)
	if c == nil {
		return p[5]
	}
	best, distance := p[8], math.Inf(1)
	for _, value := range p[8:] {
		slot := ParseHex(value)
		d := (c.r-slot.r)*(c.r-slot.r) + (c.g-slot.g)*(c.g-slot.g) + (c.b-slot.b)*(c.b-slot.b)
		if d < distance {
			best, distance = value, d
		}
	}
	return best
}
