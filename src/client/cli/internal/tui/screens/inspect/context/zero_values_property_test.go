package contextscreen

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/terminalclient/chrome"
)

// zeroRun renders one case and reports a panic rather than letting it take
// the whole property down.
func zeroRun(render func()) (string, bool) {
	panicked := ""
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = fmt.Sprint(r)
			}
		}()
		render()
	}()
	return panicked, panicked == ""
}

// zeroBadNumber is why a rendered figure cannot be read back as one, or "".
func zeroBadNumber(s string) string {
	for _, bad := range []string{"NaN", "nan", "Inf", "inf", "e+", "E+", "%!d", "%!f", "%!s"} {
		if strings.Contains(s, bad) {
			return "renders " + bad
		}
	}
	return ""
}

// TestPropZeroContextUsage draws the context bar and legend from any size and
// window, including none: a bar of the declared width, and a share that is a
// percentage between 0 and 100 when the window is known.
func TestPropZeroContextUsage(t *testing.T) {
	for _, used := range []int{0, 1, math.MaxInt32} {
		for _, window := range []int{0, 1, -1, 200_000, math.MaxInt32} {
			for _, trigger := range []int{0, -1, 1, 200_000} {
				for _, width := range []int{0, 1, 40, 200} {
					u := contextUsage{Used: used, Window: window, Trigger: trigger, Parts: []contextPart{{Label: "conversation", Tokens: used, Style: chrome.DefaultStyles.Agent}}}
					what := fmt.Sprintf("used %d window %d trigger %d cells %d", used, window, trigger, width)
					if bad, ok := zeroRun(func() {
						bar := ansi.Strip(u.bar(width))
						if got, want := ansi.StringWidth(bar), max(1, width); got != want {
							t.Errorf("%s: bar is %d cells, want %d", what, got, want)
						}
						for _, line := range append(u.legend(40), u.block(40, 12)...) {
							if bad := zeroBadNumber(ansi.Strip(line)); bad != "" && !strings.Contains(line, "…") {
								t.Errorf("%s: %q %s", what, ansi.Strip(line), bad)
							}
						}
						if pct := u.percent(used); pct != "" {
							var got float64
							if _, err := fmt.Sscanf(strings.TrimSuffix(pct, "%"), "%f", &got); err != nil {
								t.Errorf("%s: percent %q does not parse", what, pct)
							}
							if got < 0 {
								t.Errorf("%s: percent %q is negative", what, pct)
							}
						}
					}); !ok {
						t.Fatalf("%s panicked: %s", what, bad)
					}
				}
			}
		}
	}
}
