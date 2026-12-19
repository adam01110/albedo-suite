package tui

import "albedo/cli/internal/daemon"

// costStat is the footer's session cost (albedo-suite).
func (m *ChatModel) costStat() string {
	if m.Usage == nil {
		return "cost n/a"
	}
	if cost, ok := daemon.FormatSessionCost(m.Usage.SessionCostUSD); ok {
		return cost
	}
	return "cost n/a"
}
