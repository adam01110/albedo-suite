package quota

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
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

// TestPropZeroQuotaReadings draws every quota reading the wire can carry: no
// percent, a percent outside the range, a zero or unparseable stamp, and no
// reset. The share it draws is a percentage of the limit.
func TestPropZeroQuotaReadings(t *testing.T) {
	at := zeroStamps[4]
	var failed []string
	for _, percent := range []float64{0, math.Copysign(0, -1), 1, -1, 0.5, 50, 100, 101, -100, 1e9, -1e9, math.MaxFloat64, math.SmallestNonzeroFloat64} {
		for _, seen := range []string{"", "not a stamp", "2026-11-21T00:00:00Z", "0001-01-01T00:00:00Z", "9999-12-31T23:59:59Z"} {
			for _, resets := range []*string{nil, new(""), new("0001-01-01T00:00:00Z"), new("9999-12-31T23:59:59Z")} {
				r := daemon.QuotaObservation{Provider: "p", AccountID: "a", LimitID: "l", ObservedAt: seen, ResetsAt: resets, UsedPercent: &percent}
				what := fmt.Sprintf("%v%% seen %q resets %v", percent, seen, resets != nil)
				check := func(where, text string) {
					if bad := zeroBadNumber(text); bad != "" {
						failed = append(failed, fmt.Sprintf("%s %s = %q: %s", where, what, text, bad))
					}
					if got := strings.Count(text, "%"); got > 1 {
						failed = append(failed, fmt.Sprintf("%s %s = %q states two shares", where, what, text))
					}
				}
				if bad, ok := zeroRun(func() { check("quotaTag", ansi.Strip(quotaTag(r, at))) }); !ok {
					failed = append(failed, "quotaTag "+what+" panicked: "+bad)
				}
				if bad, ok := zeroRun(func() {
					var m Model
					m.at = at
					check("summary", ansi.Strip(m.summary(r)))
				}); !ok {
					failed = append(failed, "quota summary "+what+" panicked: "+bad)
				}
				if bad, ok := zeroRun(func() {
					var m Model
					m.at = at
					for _, line := range m.details(r, 60) {
						if bad := zeroBadNumber(ansi.Strip(line)); bad != "" {
							failed = append(failed, fmt.Sprintf("details %s = %q: %s", what, ansi.Strip(line), bad))
						}
					}
				}); !ok {
					failed = append(failed, "quota details "+what+" panicked: "+bad)
				}
			}
		}
	}
	for _, f := range failed[:min(len(failed), 20)] {
		t.Errorf("%s", f)
	}
}

// TestPropZeroQuotaSpark draws a trail of any shape: no readings, one, ties,
// a span of none, and readings before the picture starts.
func TestPropZeroQuotaSpark(t *testing.T) {
	at := zeroStamps[4]
	for _, points := range [][]quotaPoint{
		nil,
		{{At: at, Percent: 0}},
		{{At: at, Percent: 55}},
		{{At: at, Percent: 100}},
		{{At: at.Add(-time.Hour), Percent: 10}, {At: at, Percent: 90}},
		{{At: at, Percent: 10}, {At: at, Percent: 90}},
		{{At: time.Time{}, Percent: 10}, {At: at, Percent: 90}},
		{{At: at.Add(-48 * time.Hour), Percent: 10}, {At: at.Add(48 * time.Hour), Percent: 90}},
		{{At: at.Add(-time.Hour), Percent: -50}, {At: at, Percent: 500}},
	} {
		for _, width := range []int{1, 2, 40} {
			for _, from := range []time.Time{at, at.Add(-24 * time.Hour), at.Add(time.Hour), {}} {
				what := fmt.Sprintf("%d points width %d from %v", len(points), width, from)
				if bad, ok := zeroRun(func() {
					for _, line := range quotaSpark(points, from, at, width) {
						if got := ansi.StringWidth(line); got != width {
							t.Errorf("%s: row of %d cells", what, got)
						}
						if bad := zeroBadNumber(ansi.Strip(line)); bad != "" {
							t.Errorf("%s: row %q %s", what, ansi.Strip(line), bad)
						}
					}
				}); !ok {
					t.Fatalf("quotaSpark %s panicked: %s", what, bad)
				}
			}
		}
	}
}

// TestPropZeroQuotaPace states where a limit is going from any recent points
// the trail can hold, and says nothing rather than a figure it cannot stand.
func TestPropZeroQuotaPace(t *testing.T) {
	at := zeroStamps[4]
	for _, points := range [][]quotaPoint{
		nil,
		{{At: at, Percent: 50}},
		{{At: at.Add(-time.Hour), Percent: 50}, {At: at, Percent: 50}},
		{{At: at.Add(-time.Hour), Percent: 10}, {At: at, Percent: 60}},
		{{At: at.Add(-time.Hour), Percent: 60}, {At: at, Percent: 10}},
		{{At: at.Add(-time.Hour), Percent: 0}, {At: at, Percent: 100}},
		{{At: at.Add(-2 * time.Hour), Percent: 0}, {At: at, Percent: 100}},
	} {
		for _, percent := range []float64{0, 50, 100, -100, 1e9} {
			r := daemon.QuotaObservation{Provider: "p", AccountID: "a", LimitID: "l", UsedPercent: &percent}
			for _, resets := range []*string{nil, new(at.Add(time.Hour).Format(time.RFC3339)), new("not a stamp")} {
				r.ResetsAt = resets
				what := fmt.Sprintf("points %+v percent %v resets %v", points, percent, resets != nil)
				if bad, ok := zeroRun(func() {
					pace := ansi.Strip(quotaPace(points, r, at))
					if bad := zeroBadNumber(pace); bad != "" {
						t.Errorf("%s: pace %q: %s", what, pace, bad)
					}
				}); !ok {
					t.Fatalf("quotaPace %s panicked: %s", what, bad)
				}
			}
		}
	}
}
