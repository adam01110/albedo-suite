package tui

import (
	"math"
	"strings"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/tui/chrome"
)

// sessionCost formats the daemon's session cost, billed where the provider
// reported it and estimated at catalog rates otherwise, as upstream's
// FormatCharge writes charges (albedo-suite); false means it is unknown.
func sessionCost(cost *float64) (string, bool) {
	if cost == nil || *cost < 0 || math.IsNaN(*cost) || math.IsInf(*cost, 0) {
		return "", false
	}
	return daemon.FormatCharge(*cost), true
}

// costCell is a session's cost in a list column of width cells, its cents
// dropped when they do not fit.
func costCell(cost *float64, width int) (string, bool) {
	text, ok := sessionCost(cost)
	if whole, _, cut := strings.Cut(text, "."); cut && len(text) > width {
		text = whole
	}
	return text, ok
}

// costStat is the footer's session cost.
func (m *ChatModel) costStat() string {
	if m.Usage == nil {
		return "cost n/a"
	}
	if cost, ok := sessionCost(m.Usage.SessionCostUSD); ok {
		return cost
	}
	return "cost n/a"
}

// totalCost is the title rule's right end: what every stored session cost,
// marked as a lower bound when some sessions could not be priced.
func (m *SessionViewer) totalCost() string {
	if m.TotalCost == nil {
		return ""
	}
	cost, known := sessionCost(&m.TotalCost.USD)
	if !known {
		return ""
	}
	if m.TotalCost.Partial {
		cost = "≥" + cost
	}
	return chrome.DefaultStyles.Faint.Render("total ") + chrome.DefaultStyles.Muted.Render(cost)
}
