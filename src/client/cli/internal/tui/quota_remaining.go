package tui

// quotaLeft is the share of a limit left, clamped to 0-100%: the suite shows
// what remains where upstream shows what was used (albedo-suite).
func quotaLeft(used float64) float64 { return max(0, min(100, 100-used)) }
