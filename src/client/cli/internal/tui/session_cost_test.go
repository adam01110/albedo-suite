package tui

import (
	"math"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
)

// The cost rides with the context stat, which the footer drops before the
// keys when both do not fit.
func TestVimFooterSessionCost(t *testing.T) {
	for _, width := range []int{60, 80, 120} {
		m := newTestChatModel(t, &daemon.Session{ID: "s", Provider: "openai"})
		m.SetSize(width, 24)
		prompt, cached, cost := int64(396000), int64(392000), 1.234
		m.Usage = &daemon.Usage{Model: new("old-model"), PromptTokens: &prompt, CachedPromptTokens: &cached, SessionCostUsd: &cost}
		m.Model = "new-model"
		footer := ansi.Strip(m.footerLine(chrome.FooterLine))
		if !strings.Contains(footer, "$1.23") || ansi.StringWidth(footer) > m.chatWidth() {
			t.Fatalf("width=%d footer=%q", width, footer)
		}
		if strings.Index(footer, "$") < strings.Index(footer, "—/—") {
			t.Fatal(footer)
		}
	}
}

func TestVimFooterCostFormatting(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	if got := m.costStat(); got != "cost n/a" {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		cost float64
		want string
	}{
		{0, "$0"},
		{0.001, "$0.0010"},
		{0.01, "$0.010"},
		{1234.567, "$1234.57"},
		{-1, "cost n/a"},
		{math.NaN(), "cost n/a"},
		{math.Inf(1), "cost n/a"},
	} {
		m.Usage = &daemon.Usage{SessionCostUsd: &tc.cost}
		if got := m.costStat(); got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
	}
}
