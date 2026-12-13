// Quota screen unit tests verify boundary durations, stale/failed standing
// classifications, bar fill and heat styling thresholds, sparkline column
// gaps, trend pace projection, and asynchronous generation-guarded state
// transitions. These catch arithmetic, rounding, and race-ordering bugs that
// the daemon end-to-end suite cannot drive or inspect.
package tui

import (
	"strings"
	"testing"
	"time"

	"albedo/cli/internal/tui/chrome"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/daemon/protocol"

	"github.com/charmbracelet/x/ansi"
)

func TestQuotaTagAndBar(t *testing.T) {
	at := quotaNow

	t.Run("zero percent leaves all slots empty", func(t *testing.T) {
		bar := quotaBar(0, true)
		stripped := ansi.Strip(bar)
		if stripped != strings.Repeat("▱", quotaBarSlots) {
			t.Fatalf("quotaBar(0, true) = %q, want ten empty slots", stripped)
		}
		if width := ansi.StringWidth(stripped); width != quotaBarSlots {
			t.Fatalf("bar width = %d, want %d", width, quotaBarSlots)
		}
	})

	t.Run("four percent fills at least one slot minimum", func(t *testing.T) {
		bar := quotaBar(4, true)
		stripped := ansi.Strip(bar)
		want := "▰" + strings.Repeat("▱", quotaBarSlots-1)
		if stripped != want {
			t.Fatalf("quotaBar(4, true) = %q, want %q", stripped, want)
		}
	})

	t.Run("seventy nine point nine percent uses normal brand styling", func(t *testing.T) {
		bar := quotaBar(79.9, true)
		if strings.Contains(bar, chrome.DefaultStyles.Warning.Render("▰")) {
			t.Fatal("79.9% should not have warning style")
		}
		if strings.Contains(bar, chrome.DefaultStyles.Error.Render("▰")) {
			t.Fatal("79.9% should not have error style")
		}
		stripped := ansi.Strip(bar)
		if strings.Count(stripped, "▰") != 8 {
			t.Fatalf("slot fill count = %d, want 8", strings.Count(stripped, "▰"))
		}
	})

	t.Run("twenty percent remaining switches bar fill to warm warning style", func(t *testing.T) {
		bar := quotaBar(20.0, true)
		if !strings.Contains(bar, chrome.DefaultStyles.Warning.Render("▰")) {
			t.Fatal("80% should contain warning styled fill")
		}
		if strings.Contains(bar, chrome.DefaultStyles.Error.Render("▰")) {
			t.Fatal("80% should not contain error style")
		}
		stripped := ansi.Strip(bar)
		if strings.Count(stripped, "▰") != 2 {
			t.Fatalf("slot fill count = %d, want 2", strings.Count(stripped, "▰"))
		}
	})

	t.Run("five percent remaining switches bar fill to hot error style", func(t *testing.T) {
		bar := quotaBar(5.0, true)
		if !strings.Contains(bar, chrome.DefaultStyles.Error.Render("▰")) {
			t.Fatal("95% should contain error styled fill")
		}
		if strings.Contains(bar, chrome.DefaultStyles.Warning.Render("▰")) {
			t.Fatal("95% should not contain warning style")
		}
		stripped := ansi.Strip(bar)
		if strings.Count(stripped, "▰") != 1 {
			t.Fatalf("slot fill count = %d, want 1", strings.Count(stripped, "▰"))
		}
	})

	t.Run("rendered bar width is exactly ten cells across percentages and states", func(t *testing.T) {
		percents := []float64{0, 4, 15, 50, 79.9, 80, 94.9, 95, 100}
		for _, p := range percents {
			for _, current := range []bool{true, false} {
				bar := quotaBar(p, current)
				width := ansi.StringWidth(ansi.Strip(bar))
				if width != quotaBarSlots {
					t.Fatalf("quotaBar(%v, %v) width = %d, want %d", p, current, width, quotaBarSlots)
				}
			}
		}
	})

	t.Run("stale observation tag shows seen duration and omits reset countdown", func(t *testing.T) {
		r := quotaReading("anthropic", "user", "limit", "Limit", 50, "1 hour", 3600, time.Hour, 2*time.Hour)
		tag := quotaTag(r, at)
		stripped := ansi.Strip(tag)
		if !strings.Contains(stripped, "seen 2h") {
			t.Fatalf("stale tag %q should contain seen duration", stripped)
		}
		if strings.Contains(stripped, "in ") {
			t.Fatalf("stale tag %q should not contain countdown", stripped)
		}
	})

	t.Run("failed observation tag shows no reading text", func(t *testing.T) {
		r := quotaReading("anthropic", "user", "limit", "Limit", 50, "1 hour", 3600, time.Hour, 5*time.Minute)
		r.Error = &protocol.SafeReason{Code: "failed", Detail: "rejected"}
		tag := quotaTag(r, at)
		stripped := ansi.Strip(tag)
		if stripped != "no reading" {
			t.Fatalf("failed tag = %q, want 'no reading'", stripped)
		}
	})
}

func TestQuotaPace(t *testing.T) {
	at := quotaNow
	ref := quotaReading("anthropic", "user", "limit", "Limit", 50, "5 hour", 5*3600, 2*time.Hour, 5*time.Minute)

	t.Run("empty history produces no pace projection", func(t *testing.T) {
		if pace := quotaPace(nil, ref, at); pace != "" {
			t.Fatalf("pace = %q, want empty", pace)
		}
	})

	t.Run("points spanning less than twenty minutes produce no pace projection", func(t *testing.T) {
		points := []quotaPoint{
			{At: at.Add(-19 * time.Minute), Percent: 20},
			{At: at, Percent: 30},
		}
		if pace := quotaPace(points, ref, at); pace != "" {
			t.Fatalf("pace = %q, want empty", pace)
		}
	})

	t.Run("rate below half a percent an hour reports holding steady", func(t *testing.T) {
		points := []quotaPoint{
			{At: at.Add(-60 * time.Minute), Percent: 20.0},
			{At: at, Percent: 20.2}, // 0.2% in 1 hour < 0.5%/h
		}
		if pace := quotaPace(points, ref, at); pace != "holding steady" {
			t.Fatalf("pace = %q, want 'holding steady'", pace)
		}
	})

	t.Run("climb that fills before reset projects full duration", func(t *testing.T) {
		// climb from 60% to 80% over 30 minutes: rate = 20% / 0.5h = 40%/h.
		// remaining to 100% is 20%. Time until full is 20 / 40 = 0.5h = 30m.
		// resets in 2 hours -> fills before reset (30m < 2h).
		points := []quotaPoint{
			{At: at.Add(-30 * time.Minute), Percent: 60},
			{At: at, Percent: 80},
		}
		r := quotaReading("anthropic", "user", "limit", "Limit", 80, "5 hour", 5*3600, 2*time.Hour, 0)
		if pace := quotaPace(points, r, at); pace != "empty in ~30m" {
			t.Fatalf("pace = %q, want 'empty in ~30m'", pace)
		}
	})

	t.Run("climb that ends below full before reset projects ending percentage matching arithmetic", func(t *testing.T) {
		// climb from 40% to 50% over 30 minutes: rate = 10% / 0.5h = 20%/h.
		// remaining to 100% is 50%, until full = 50 / 20 = 2.5h.
		// resets in 1 hour -> ends before full (2.5h >= 1h).
		// predicted end = 50 + 20 * 1.0 = 70%.
		points := []quotaPoint{
			{At: at.Add(-30 * time.Minute), Percent: 40},
			{At: at, Percent: 50},
		}
		r := quotaReading("anthropic", "user", "limit", "Limit", 50, "5 hour", 5*3600, time.Hour, 0)
		if pace := quotaPace(points, r, at); pace != "ends near 30% left" {
			t.Fatalf("pace = %q, want %q", pace, "ends near 30% left")
		}
	})

	t.Run("window reset decrease inside lookback discards earlier points", func(t *testing.T) {
		// 50m ago: 90%
		// 30m ago: 10% (reset occurred!)
		// now: 30%
		// after reset: climbs from 10% to 30% in 30 minutes = 40%/h.
		// until full = (100 - 30) / 40 = 1.75h = 1h45m.
		// resets in 3 hours -> empty in ~1h45m.
		points := []quotaPoint{
			{At: at.Add(-50 * time.Minute), Percent: 90},
			{At: at.Add(-30 * time.Minute), Percent: 10},
			{At: at, Percent: 30},
		}
		r := quotaReading("anthropic", "user", "limit", "Limit", 30, "5 hour", 5*3600, 3*time.Hour, 0)
		if pace := quotaPace(points, r, at); pace != "empty in ~1h45m" {
			t.Fatalf("pace = %q, want %q", pace, "empty in ~1h45m")
		}
	})

	t.Run("points older than ninety minutes are ignored in lookback", func(t *testing.T) {
		points := []quotaPoint{
			{At: at.Add(-100 * time.Minute), Percent: 10},
			{At: at.Add(-30 * time.Minute), Percent: 40},
			{At: at, Percent: 50},
		}
		r := quotaReading("anthropic", "user", "limit", "Limit", 50, "5 hour", 5*3600, time.Hour, 0)
		if pace := quotaPace(points, r, at); pace != "ends near 30% left" {
			t.Fatalf("pace = %q, want %q", pace, "ends near 30% left")
		}
	})

	t.Run("pace without reset timestamp uses an hour wording", func(t *testing.T) {
		points := []quotaPoint{
			{At: at.Add(-30 * time.Minute), Percent: 40},
			{At: at, Percent: 50},
		}
		r := quotaReading("anthropic", "user", "limit", "Limit", 50, "5 hour", 5*3600, time.Hour, 0)
		r.ResetsAt = nil
		if pace := quotaPace(points, r, at); pace != "~20% an hour" {
			t.Fatalf("pace = %q, want %q", pace, "~20% an hour")
		}
	})

	t.Run("duplicate timestamps do not divide by zero or panic", func(t *testing.T) {
		duplicates := []quotaPoint{
			{At: at, Percent: 20},
			{At: at, Percent: 20},
			{At: at, Percent: 20},
		}
		if pace := quotaPace(duplicates, ref, at); pace != "" {
			t.Fatalf("pace = %q, want empty", pace)
		}
	})
}

func TestQuotaSpark(t *testing.T) {
	from := quotaNow.Add(-10 * time.Hour)
	to := quotaNow

	t.Run("width of one cell renders without panic", func(t *testing.T) {
		points := []quotaPoint{{At: to, Percent: 50}}
		rows := quotaSpark(points, from, to, 1)
		if len(rows) != 2 {
			t.Fatalf("len(rows) = %d, want 2", len(rows))
		}
		for i, row := range rows {
			if w := ansi.StringWidth(ansi.Strip(row)); w != 1 {
				t.Fatalf("row %d width = %d, want 1", i, w)
			}
		}
	})

	t.Run("large width renders without panic", func(t *testing.T) {
		points := []quotaPoint{
			{At: from.Add(time.Hour), Percent: 10},
			{At: to, Percent: 90},
		}
		rows := quotaSpark(points, from, to, 160)
		if len(rows) != 2 {
			t.Fatalf("len(rows) = %d, want 2", len(rows))
		}
		for i, row := range rows {
			if w := ansi.StringWidth(ansi.Strip(row)); w != 160 {
				t.Fatalf("row %d width = %d, want 160", i, w)
			}
		}
	})

	t.Run("columns before first reading are blank", func(t *testing.T) {
		// 10 columns over 10 hours: column 0 ends at from + 1h.
		// First point is at from + 3h, so column 0 and column 1 must be space ' '.
		points := []quotaPoint{
			{At: from.Add(3 * time.Hour), Percent: 50},
			{At: to, Percent: 60},
		}
		rows := quotaSpark(points, from, to, 10)
		topStrip := ansi.Strip(rows[0])
		bottomStrip := ansi.Strip(rows[1])
		if topStrip[0] != ' ' || bottomStrip[0] != ' ' {
			t.Fatalf("column 0 before first reading is not blank: top=%q, bottom=%q", string(topStrip[0]), string(bottomStrip[0]))
		}
		if topStrip[1] != ' ' || bottomStrip[1] != ' ' {
			t.Fatalf("column 1 before first reading is not blank: top=%q, bottom=%q", string(topStrip[1]), string(bottomStrip[1]))
		}
	})

	t.Run("columns after stale polling gap are blank", func(t *testing.T) {
		// Points at from + 2h and from + 9h.
		// Column 3 ends at from + 4h (2h after reading, which exceeds quotaStale of 30m).
		points := []quotaPoint{
			{At: from.Add(2 * time.Hour), Percent: 50},
			{At: from.Add(9 * time.Hour), Percent: 80},
		}
		rows := quotaSpark(points, from, to, 10)
		topRunes := []rune(ansi.Strip(rows[0]))
		bottomRunes := []rune(ansi.Strip(rows[1]))
		// Column 3 is index 3
		if topRunes[3] != ' ' || bottomRunes[3] != ' ' {
			t.Fatalf("column 3 after stale gap is not blank: top=%q, bottom=%q", string(topRunes[3]), string(bottomRunes[3]))
		}
	})

	t.Run("last column height reflects sixty two percent with two row blocks", func(t *testing.T) {
		// 62% maps to level 10: bottom '█', top '▂'.
		points := []quotaPoint{
			{At: to, Percent: 38},
		}
		rows := quotaSpark(points, from, to, 10)
		topRunes := []rune(ansi.Strip(rows[0]))
		bottomRunes := []rune(ansi.Strip(rows[1]))
		if topRunes[len(topRunes)-1] != '▂' {
			t.Fatalf("last column top rune = %q, want '▂'", string(topRunes[len(topRunes)-1]))
		}
		if bottomRunes[len(bottomRunes)-1] != '█' {
			t.Fatalf("last column bottom rune = %q, want '█'", string(bottomRunes[len(bottomRunes)-1]))
		}
	})

	t.Run("zero percent draws faint marker rune", func(t *testing.T) {
		points := []quotaPoint{
			{At: to, Percent: 100},
		}
		rows := quotaSpark(points, from, to, 10)
		topRunes := []rune(ansi.Strip(rows[0]))
		bottomRunes := []rune(ansi.Strip(rows[1]))
		if topRunes[len(topRunes)-1] != ' ' {
			t.Fatalf("zero percent top rune = %q, want ' '", string(topRunes[len(topRunes)-1]))
		}
		if bottomRunes[len(bottomRunes)-1] != '▁' {
			t.Fatalf("zero percent bottom rune = %q, want '▁'", string(bottomRunes[len(bottomRunes)-1]))
		}
	})

	t.Run("sparkline output has exactly two rows with matching cell width", func(t *testing.T) {
		points := []quotaPoint{
			{At: to.Add(-time.Hour), Percent: 40},
			{At: to, Percent: 75},
		}
		width := 25
		rows := quotaSpark(points, from, to, width)
		if len(rows) != 2 {
			t.Fatalf("len(rows) = %d, want 2", len(rows))
		}
		for i, r := range rows {
			if w := ansi.StringWidth(ansi.Strip(r)); w != width {
				t.Fatalf("row %d width = %d, want %d", i, w, width)
			}
		}
	})
}

// The daemon's own labels, not the fixtures': a window label of "5h window"
// would read "the 5h window window", and a poll that failed with no limits has
// no label at all, which drew an empty highlighted row.
func TestQuotaRowsFromTheDaemonsOwnLabels(t *testing.T) {
	for _, tc := range []struct {
		label string
		want  string
	}{
		{"5h window", "76% of the 5h window"},
		{"7 days", "of the 7 days window"},
	} {
		t.Run("window label "+tc.label, func(t *testing.T) {
			r := quotaReading("anthropic", "acct", "session", "Session", 24, tc.label, 5*3600, 2*time.Hour, time.Minute)
			m := quotaModel(120, 30)
			view := ansi.Strip(strings.Join(m.details(r, 60), "\n"))
			if !strings.Contains(view, tc.want) || strings.Count(view, "window") != 1 {
				t.Fatalf("the window should be named once:\n%s", view)
			}
		})
	}
}

// A Zed account's only reading is account-level edit-prediction usage, so the
// row names that and shows no window or reset: the service reports neither, and
// hosted-model spend is not available through the inference credential.
func TestQuotaZedAccountRow(t *testing.T) {
	used := 25.0
	zed := daemon.QuotaObservation{
		Provider: "zed", AccountID: "okami", LimitID: "edit-predictions", Label: "Edit predictions",
		UsedPercent: &used, Status: "ok", Source: "poll",
		ObservedAt: quotaNow.Add(-time.Minute).Format(time.RFC3339),
	}
	m := NewQuotaModel(nil)
	m.SetSize(120, 30)
	m, _ = m.Update(quotaLoadedMsg{Gen: m.Generation, At: quotaNow, Readings: []daemon.QuotaObservation{zed}})
	if len(m.shown) != 1 {
		t.Fatalf("one zed reading should be one row, got %d", len(m.shown))
	}
	row := m.entry(zed)
	if row.section != "zed · okami" {
		t.Fatalf("row section = %q, want the zed account", row.section)
	}
	if row.name != "Edit predictions" {
		t.Fatalf("row name = %q, want the edit-prediction reading", row.name)
	}
	if row.desc != "" {
		t.Fatalf("row desc = %q, want no window", row.desc)
	}
	tag := ansi.Strip(row.tag)
	if !strings.Contains(tag, "75% left") || strings.Contains(tag, "in ") {
		t.Fatalf("row tag = %q, want the remaining share and no reset", tag)
	}
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "zed · okami") || !strings.Contains(view, "Edit predictions") {
		t.Fatalf("the zed account should be listed:\n%s", view)
	}
	pane := ansi.Strip(strings.Join(m.details(zed, 60), "\n"))
	if strings.Contains(pane, "resets") || strings.Contains(pane, "window") {
		t.Fatalf("the pane should claim neither a refresh window nor a reset:\n%s", pane)
	}
}
