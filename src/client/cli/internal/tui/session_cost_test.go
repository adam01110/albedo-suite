package tui

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/tui/chrome"
)

// The cost rides with the context stat, which the footer drops before the
// keys when both do not fit.
func TestVimFooterSessionCost(t *testing.T) {
	for _, width := range []int{60, 80, 120} {
		m := newTestChatModel(t, &daemon.Session{ID: "s", Provider: "openai"})
		m.SetSize(width, 24)
		prompt, cached, cost := 396000, 392000, 1.234
		m.Usage = &daemon.Usage{Model: "old-model", PromptTokens: &prompt, CachedPromptTokens: &cached, SessionCostUSD: &cost}
		m.Model = "new-model"
		footer := ansi.Strip(m.footerLine(chrome.FooterLine))
		if !strings.Contains(footer, "$1.23") || ansi.StringWidth(footer) > m.chatWidth() {
			t.Fatalf("width=%d footer=%q", width, footer)
		}
		if strings.Index(footer, "$") < strings.Index(footer, "—/—") {
			t.Fatal(footer)
		}
	}
}

func TestVimFooterCostFormatting(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	if got := m.costStat(); got != "cost n/a" {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		cost float64
		want string
	}{
		{0, "$0"},
		{0.001, "$0.0010"},
		{0.01, "$0.010"},
		{1234.567, "$1234.57"},
		{-1, "cost n/a"},
		{math.NaN(), "cost n/a"},
		{math.Inf(1), "cost n/a"},
	} {
		m.Usage = &daemon.Usage{SessionCostUSD: &tc.cost}
		if got := m.costStat(); got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
	}
}

func TestSessionViewerTotalCostTopRight(t *testing.T) {
	m := viewerAt(time.Date(2026, 9, 23, 12, 0, 0, 0, time.Local))
	m.SetSize(100, 24)
	m.SetSessions(nil, nil)
	if first, _, _ := strings.Cut(ansi.Strip(m.View()), "\n"); strings.Contains(first, "total") {
		t.Fatalf("unknown total shown: %q", first)
	}
	for _, tc := range []struct {
		total daemon.TotalCost
		want  string
	}{{daemon.TotalCost{USD: 12.345}, "total $12.35"}, {daemon.TotalCost{USD: 3, Partial: true}, "total ≥$3.00"}} {
		m.TotalCost = &tc.total
		first := strings.TrimRight(strings.Split(ansi.Strip(m.View()), "\n")[0], " ")
		if !strings.HasSuffix(first, tc.want) || ansi.StringWidth(first) > 100 {
			t.Fatalf("title %q lacks %q at its right end", first, tc.want)
		}
	}
	m.ArchiveView = true
	if first := ansi.Strip(strings.Split(m.View(), "\n")[0]); !strings.Contains(first, "total ≥$3.00") {
		t.Fatalf("archive title %q lacks the total", first)
	}
}

func TestSessionListCostLeftOfAge(t *testing.T) {
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.Local)
	recent := now.Add(-5 * time.Minute).Unix()
	priced, small, large := 1.234, 0.001, 12345.6
	m := viewerAt(now)
	m.SetSize(160, 24)
	m.SetSessions([]daemon.Session{
		{ID: "priced", Title: "priced", Model: "gpt-5", Workspace: "/work/current", LastAssistantAt: &recent, SessionCostUSD: &priced},
		{ID: "small", Title: "small", Model: "gpt-5", Workspace: "/work/current", LastAssistantAt: &recent, SessionCostUSD: &small},
		{ID: "large", Title: "large", Model: "gpt-5", Workspace: "/work/current", LastAssistantAt: &recent, SessionCostUSD: &large},
		{ID: "unknown", Title: "unknown", Model: "gpt-5", Workspace: "/work/current", LastAssistantAt: &recent},
	}, nil)
	m.Init()
	view := ansi.Strip(strings.Join(m.column(80, 20, now), "\n"))
	for title, want := range map[string]string{"priced": "$1.23", "small": "$0.0010", "large": "$12345", "unknown": "  —  "} {
		found := false
		for line := range strings.SplitSeq(view, "\n") {
			if strings.Contains(line, " "+title+" ") {
				at := strings.Index(line, want)
				found = at >= 0 && at < strings.LastIndex(line, "5m")
				if !found {
					t.Fatalf("%s row %q lacks %q", title, line, want)
				}
			}
		}
		if !found {
			t.Fatalf("no %s row in\n%s", title, view)
		}
	}
	for _, width := range []int{40, 60} {
		cols := svLayout(width)
		if cols.cost == 0 || cols.title < 1 {
			t.Fatalf("width %d: %+v", width, cols)
		}
	}
	if cols := svLayout(39); cols.cost != 0 {
		t.Fatalf("narrow list keeps cost: %+v", cols)
	}
}

// TestPropSessionCost: a cost is unknown exactly when it is missing,
// negative or not finite, and otherwise reads as upstream's charge; a list
// cell drops only cents that do not fit.
func TestPropSessionCost(t *testing.T) {
	if _, ok := sessionCost(nil); ok {
		t.Fatal("a nil cost is known")
	}
	check := func(bits uint64, width uint8) bool {
		cost := math.Float64frombits(bits)
		text, ok := sessionCost(&cost)
		cell, cellOK := costCell(&cost, int(width%12)+4)
		if unknown := cost < 0 || math.IsNaN(cost) || math.IsInf(cost, 0); unknown {
			if ok || cellOK {
				t.Errorf("cost %v reads %q", cost, text)
				return false
			}
			return true
		}
		if !ok || text != chargeText(cost) || cell != fitCents(text, int(width%12)+4) {
			t.Errorf("cost %v reads %q, cell %q", cost, text, cell)
			return false
		}
		return true
	}
	for _, f := range []float64{0, math.Copysign(0, -1), 0.00001, 0.0001, 0.004, 0.01, 1, 1000, 12345.6, 1e9, math.MaxFloat64, -1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if !check(math.Float64bits(f), 4) {
			return
		}
	}
	if err := quick.Check(check, &quick.Config{MaxCount: 2000}); err != nil {
		t.Error(err)
	}
}

// expectedCost is the list column's text for a session cost, written from the
// documented format rather than from the production formatter.
func expectedCost(cost *float64) string {
	if cost == nil || *cost < 0 || math.IsNaN(*cost) || math.IsInf(*cost, 0) {
		return "—"
	}
	return fitCents(chargeText(*cost), 8)
}

// chargeText is upstream's documented charge format: two decimals from a
// dollar, three from a cent, four from a ten-thousandth, then a lower bound.
func chargeText(usd float64) string {
	switch {
	case usd >= 1:
		return fmt.Sprintf("$%.2f", usd)
	case usd >= 0.01:
		return fmt.Sprintf("$%.3f", usd)
	case usd >= 0.0001:
		return fmt.Sprintf("$%.4f", usd)
	case usd > 0:
		return "<$0.0001"
	}
	return "$0"
}

// fitCents drops the decimals of an amount wider than width.
func fitCents(text string, width int) string {
	if len(text) <= width {
		return text
	}
	whole, _, _ := strings.Cut(text, ".")
	return whole
}

func TestPropSessionViewerCostColumn(t *testing.T) {
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.Local)
	recent := now.Add(-5 * time.Minute).Unix()

	f := func(rawWidth uint16, costs []int32) bool {
		width := 1 + int(rawWidth%200)
		costSets := []float64{0, 0.001, 1.234, 999.99, 12345, 999999}
		sessions := make([]daemon.Session, 0, 6)
		for i := range 6 {
			value := costSets[i]
			if i < len(costs) && costs[i]%4 == 0 {
				// Keep the formatted cost inside the column's eight cells.
				value = float64(int64(costs[i])%100000) / 100
			}
			session := daemon.Session{
				ID: fmt.Sprintf("s%d", i), Title: fmt.Sprintf("session %d", i),
				Model: "gpt-5", Workspace: "/work/current", LastAssistantAt: &recent,
			}
			if i < len(costs) && costs[i]%3 == 0 {
				session.SessionCostUSD = nil
			} else {
				cost := value
				session.SessionCostUSD = &cost
			}
			sessions = append(sessions, session)
		}
		m := viewerAt(now)
		m.SetSize(width, 24)
		m.SetSessions(sessions, nil)
		m.Init()
		lines := m.column(width, 20, now)
		if len(lines) == 0 {
			return true
		}
		right := -1
		for i, session := range sessions {
			if width < 40 {
				// Narrower rows carry no cost column; the age column is all
				// that stays on the right.
				break
			}
			want := expectedCost(session.SessionCostUSD)
			row := ""
			for _, line := range lines {
				plain := ansi.Strip(line)
				if strings.Contains(plain, "session "+strconv.Itoa(i)) {
					row = plain
					break
				}
			}
			if row == "" {
				// The column may be narrow enough for the title to be cut.
				continue
			}
			at := strings.Index(row, want)
			if at < 0 {
				t.Fatalf("width %d row %q lacks cost %q", width, row, want)
			}
			end := ansi.StringWidth(row[:at]) + ansi.StringWidth(want)
			if right < 0 {
				right = end
			} else if end != right {
				t.Fatalf("width %d cost column ends at %d and %d:\n%s", width, right, end, strings.Join(lines, "\n"))
			}
			if end > width {
				t.Fatalf("width %d cost overflows: %q", width, row)
			}
			// The age column keeps its four cells at the row's right end, with
			// the two-space gap between them: the cost column ends before it.
			if end > width-6 {
				t.Fatalf("width %d cost ends at %d, over the age column: %q", width, end, row)
			}
			if at := strings.Index(row, "5m"); at < 0 || at < end {
				t.Fatalf("width %d row %q lost its age after the cost", width, row)
			}
		}
		for _, line := range lines {
			if w := ansi.StringWidth(line); w != width {
				t.Fatalf("width %d drew a %d-cell row: %q", width, w, ansi.Strip(line))
			}
		}
		return true
	}

	if err := quick.Check(f, &quick.Config{MaxCount: 400}); err != nil {
		t.Fatal(err)
	}
}
