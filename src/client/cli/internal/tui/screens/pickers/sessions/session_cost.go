package sessions

import (
	"strings"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
)

// costCell is a session's cost in a list column of width cells, its cents
// dropped when they do not fit (albedo-suite).
func costCell(cost *float64, width int) (string, bool) {
	text, ok := daemon.FormatSessionCost(cost)
	if whole, _, cut := strings.Cut(text, "."); cut && len(text) > width {
		text = whole
	}
	return text, ok
}

// totalCost is the title rule's right end: what every stored session cost,
// marked as a lower bound when some sessions could not be priced.
func (m *Viewer) totalCost() string {
	if m.TotalCost == nil {
		return ""
	}
	cost, known := daemon.FormatSessionCost(&m.TotalCost.USD)
	if !known {
		return ""
	}
	if m.TotalCost.Partial {
		cost = "≥" + cost
	}
	return chrome.DefaultStyles.Faint.Render("total ") + chrome.DefaultStyles.Muted.Render(cost)
}
