package quota

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/widgets"
)

func TestPropQuotaBarAndSpark(t *testing.T) {
	r := propsSeed(5)
	for range 5000 {
		p := float64(r.Intn(10001)) / 100
		bar := ansi.Strip(quotaBar(p, r.Intn(2) == 0))
		filled := strings.Count(bar, "▰")
		want := int(math.Floor(p/10 + 0.5))
		if p > 0 {
			want = max(1, want)
		}
		if filled != want || filled+strings.Count(bar, "▱") != quotaBarSlots {
			t.Fatalf("quotaBar(%v) = %q", p, bar)
		}
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for range 5000 {
		var points []quotaPoint
		at := base.Add(-time.Duration(r.Intn(3)) * time.Hour)
		for range r.Intn(12) {
			at = at.Add(time.Duration(r.Intn(90)) * time.Minute)
			points = append(points, quotaPoint{At: at, Percent: float64(r.Intn(120))})
		}
		from := base
		to := base.Add(time.Duration(1+r.Intn(48)) * time.Hour)
		width := 1 + r.Intn(50)
		rows := quotaSpark(points, from, to, width)
		top, bottom := []rune(ansi.Strip(rows[0])), []rune(ansi.Strip(rows[1]))
		if len(top) != width || len(bottom) != width {
			t.Fatalf("spark widths %d/%d want %d", len(top), len(bottom), width)
		}
		step := to.Sub(from) / time.Duration(width)
		for col := range width {
			end := from.Add(step * time.Duration(col+1))
			// Independent scan: the last reading at or before the column's end.
			idx := -1
			for i, p := range points {
				if !p.At.After(end) {
					idx = i
				}
			}
			blank := idx < 0 || end.Sub(points[idx].At) > quotaStale
			if blank != (bottom[col] == ' ') {
				t.Fatalf("col %d blank=%v got %q (points %v)", col, blank, string(bottom[col]), points)
			}
			if blank {
				continue
			}
			used := max(0, min(100, points[idx].Percent))
			level := int(math.Floor(used/100*16 + 0.5))
			if used > 0 {
				level = max(1, level)
			}
			wantTop := ' '
			if level > 8 {
				wantTop = []rune("▁▂▃▄▅▆▇█")[level-9]
			}
			if top[col] != wantTop {
				t.Fatalf("col %d level %d top %q want %q", col, level, string(top[col]), string(wantTop))
			}
		}
	}
}

func TestPropQuotaPace(t *testing.T) {
	r := propsSeed(6)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for range 20000 {
		// A steady climb at rate percent an hour over the last span.
		rate := float64(r.Intn(400)) / 10
		if rate == 0.5 {
			// Exactly the threshold: truncated point times decide either way.
			rate = 0.6
		}
		start := float64(r.Intn(90))
		span := time.Duration(20+r.Intn(70)) * time.Minute
		var points []quotaPoint
		if r.Intn(2) == 0 {
			// Readings from before a window reset, still inside the lookback.
			span = min(span, 70*time.Minute)
			points = append(points, quotaPoint{At: now.Add(-span - 15*time.Minute), Percent: start + 5}, quotaPoint{At: now.Add(-span - 5*time.Minute), Percent: start + 9})
		}
		for k := range 7 {
			at := now.Add(-span + span*time.Duration(k)/6)
			points = append(points, quotaPoint{At: at, Percent: start + rate*span.Hours()*float64(k)/6})
		}
		resets := now.Add(time.Duration(1+r.Intn(600)) * time.Minute).Format(time.RFC3339)
		obs := daemon.QuotaObservation{ResetsAt: &resets}
		got := quotaPace(points, obs, now)
		last := points[len(points)-1].Percent
		left, _ := time.Parse(time.RFC3339, resets)
		hours := left.Sub(now).Hours()
		switch {
		case rate >= 0.5 && math.Abs(last+rate*hours-100) < 0.01:
			// Filling exactly at the reset may read either way.
		case rate < 0.5:
			if got != "holding steady" {
				t.Fatalf("rate %v: %q", rate, got)
			}
		case last+rate*hours >= 100:
			// Fills before the reset: the projection says when, near (100-last)/rate.
			want := time.Duration((100 - last) / rate * float64(time.Hour))
			if !strings.HasPrefix(got, "full in ~") {
				t.Fatalf("rate %v last %v hours %v: %q", rate, last, hours, got)
			}
			// Point times are whole nanoseconds, so allow a minute of truncation.
			near := strings.HasSuffix(got, "~"+widgets.DurationSpan(want)) || strings.HasSuffix(got, "~"+widgets.DurationSpan(want-time.Minute)) || strings.HasSuffix(got, "~"+widgets.DurationSpan(want+time.Minute))
			if !near && math.Abs((100-last)/rate-hours) > 0.01 {
				t.Fatalf("rate %v last %v: %q want ~%s", rate, last, got, widgets.DurationSpan(want))
			}
		default:
			want := last + rate*hours
			var v float64
			if _, err := fmt.Sscanf(got, "ends near %f%%", &v); err != nil || math.Abs(v-want) > 1 {
				t.Fatalf("rate %v last %v hours %v: %q want ~%.1f%%", rate, last, hours, got, want)
			}
		}
	}
}
