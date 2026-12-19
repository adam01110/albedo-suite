package sessions

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalui/presentation"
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

// zeroStamps are the times a wire field can name: none, the epoch, the far
// past and future, and a zero stamp a client renders as the year 1.
var zeroStamps = []time.Time{
	{},
	time.Unix(0, 0).UTC(), time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
	time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC),
	time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC),
	time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
	time.Unix(math.MaxInt64, 0), time.Unix(math.MinInt64, 0),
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

// TestPropZeroSessionListRun draws the session list at every width from
// sessions that carry no age, no cost, and an age from the far past or future.
func TestPropZeroSessionListRun(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	var sessions []daemon.Session
	for _, ts := range []*int64{nil, new(int64(0)), new(int64(-1)), new(int64(math.MaxInt64)), new(int64(math.MinInt64)), new(now.Unix())} {
		for _, cost := range []*float64{nil, new(float64(0)), new(float64(-1)), new(float64(math.NaN())), new(float64(math.Inf(1))), new(math.MaxFloat64)} {
			sessions = append(sessions, daemon.Session{ID: fmt.Sprintf("s%d", len(sessions)), Title: "t", LastAssistantAt: ts, SessionCostUSD: cost})
		}
	}
	for _, width := range []int{1, 4, 20, 31, 39, 47, 89, 200} {
		what := fmt.Sprintf("session list width %d", width)
		m := viewerAt(now)
		m.SetSize(width, 20)
		m.SetSessions(sessions, nil)
		m.Init()
		if bad, ok := zeroRun(func() {
			for _, line := range m.column(width, 12, now) {
				if got := ansi.StringWidth(line); got != width {
					t.Errorf("%s: row of %d cells: %q", what, got, ansi.Strip(line))
				}
				if bad := zeroBadNumber(ansi.Strip(line)); bad != "" {
					t.Errorf("%s: %q %s", what, ansi.Strip(line), bad)
				}
			}
		}); !ok {
			t.Fatalf("%s panicked: %s", what, bad)
		}
	}
	for _, now := range zeroStamps {
		for _, ts := range []int64{0, 1, -1, math.MaxInt64, math.MinInt64, now.Unix(), now.Unix() + 86400, now.Unix() - 86400} {
			got := presentation.CompactAge(&ts, now)
			if bad := zeroBadNumber(got); bad != "" || got == "" {
				t.Fatalf("presentation.CompactAge(%d, %v) = %q %s", ts, now, got, bad)
			}
		}
	}
}
