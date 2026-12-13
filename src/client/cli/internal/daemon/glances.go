package daemon

import (
	"cmp"
	"strings"
)

// compareGlances orders glances by title, except that the mcp list follows
// skills directly (albedo-suite).
func compareGlances(first, second PageGlance) int {
	key := func(title string) (string, int) {
		if title == "mcp" {
			return "skills", 1
		}
		return title, 0
	}
	firstTitle, firstRank := key(first.Title)
	secondTitle, secondRank := key(second.Title)
	return cmp.Or(strings.Compare(firstTitle, secondTitle), cmp.Compare(firstRank, secondRank))
}
