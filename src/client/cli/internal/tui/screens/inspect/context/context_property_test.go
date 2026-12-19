package contextscreen

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
	"unicode"
)

func TestPropApportion(t *testing.T) {
	f := func(total uint32, raw []uint16) bool {
		weights := make([]int, len(raw)%6)
		for i := range weights {
			weights[i] = int(raw[i]) % 5000
			if i%3 == 0 {
				weights[i] = 0
			}
		}
		tot := int(total % 2_000_000)
		out := apportion(tot, weights)
		sum, wsum := 0, 0
		for i, v := range out {
			sum += v
			wsum += weights[i]
		}
		if wsum == 0 || tot == 0 {
			return sum == 0
		}
		if sum != tot {
			t.Logf("sum %d != %d for %v", sum, tot, weights)
			return false
		}
		for i, v := range out {
			exact := float64(tot) * float64(weights[i]) / float64(wsum)
			if math.Abs(float64(v)-exact) >= 1 || weights[i] == 0 && v != 0 {
				t.Logf("part %d = %d, exact %f (%v)", i, v, exact, weights)
				return false
			}
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}

func TestPropContextCells(t *testing.T) {
	r := propsSeed(1)
	for range 20000 {
		u := contextUsage{Window: []int{0, 1000, 200_000, 1_000_000}[r.Intn(4)]}
		for i := range 1 + r.Intn(4) {
			tokens := 0
			if r.Intn(4) > 0 {
				tokens = r.Intn(max(1, u.Window/2+10))
			}
			u.Parts = append(u.Parts, contextPart{Label: strconv.Itoa(i), Tokens: tokens})
			u.Used += tokens
		}
		if u.Window > 0 && r.Intn(2) == 0 {
			u.Trigger = 1 + r.Intn(u.Window)
		}
		n := 1 + r.Intn(60)
		cells := u.cells(n)
		if len(cells) != n {
			t.Fatalf("%d cells for %d", len(cells), n)
		}
		nonzero := 0
		for _, p := range u.Parts {
			if p.Tokens > 0 {
				nonzero++
			}
		}
		per := float64(max(u.Window, u.Used, 1)) / float64(n)
		counts := make([]int, len(u.Parts))
		lastPart, usedRun := -1, true
		for i, c := range cells {
			if c.used {
				if !usedRun || c.part < lastPart {
					t.Fatalf("%+v n %d: used cell %d out of order: %v", u, n, i, cells)
				}
				lastPart = c.part
				counts[c.part]++
			} else {
				usedRun = false
				wantReserve := u.Trigger > 0 && float64(i) >= math.Round(float64(u.Trigger)/per)
				if c.reserve != wantReserve {
					t.Fatalf("%+v n %d: cell %d reserve %v want %v", u, n, i, c.reserve, wantReserve)
				}
			}
		}
		for i, p := range u.Parts {
			if p.Tokens == 0 && counts[i] != 0 {
				t.Fatalf("empty part %d drew %d cells", i, counts[i])
			}
			if p.Tokens > 0 && nonzero <= n && counts[i] == 0 {
				t.Fatalf("%+v n %d: part %d has tokens but no cell: %v", u, n, i, counts)
			}
			// Without overflow a part's cells are its rounded share, or 1.
			ideal := max(1, int(math.Round(float64(p.Tokens)/per)))
			total := 0
			for _, q := range u.Parts {
				if q.Tokens > 0 {
					total += max(1, int(math.Round(float64(q.Tokens)/per)))
				}
			}
			if p.Tokens > 0 && total <= n && counts[i] != ideal {
				t.Fatalf("%+v n %d: part %d drew %d cells, want %d", u, n, i, counts[i], ideal)
			}
		}
		// Used, free and reserve account for the whole window when the request fits.
		if u.Window > 0 && u.Used <= u.Window {
			reserve := 0
			if u.Trigger > 0 {
				reserve = u.Window - max(u.Trigger, u.Used)
			}
			free := max(0, u.Window-u.Used-max(0, reserve))
			if u.Used+free+max(0, reserve) != u.Window {
				t.Fatalf("%+v: used %d + free %d + reserve %d != window", u, u.Used, free, reserve)
			}
		}
	}
}

func TestPropContextPercent(t *testing.T) {
	r := propsSeed(2)
	for range 20000 {
		u := contextUsage{Window: r.Intn(3_000_000)}
		tokens := r.Intn(3_500_000)
		got := u.percent(tokens)
		if u.Window <= 0 {
			if got != "" {
				t.Fatalf("no window: %q", got)
			}
			continue
		}
		pct := 100 * float64(tokens) / float64(u.Window)
		v, err := strconv.ParseFloat(strings.TrimSuffix(got, "%"), 64)
		if err != nil || !strings.HasSuffix(got, "%") || math.Abs(v-pct) > 0.5+1e-9 || (tokens > 0 && v == 0 && pct >= 0.05) {
			t.Fatalf("percent(%d of %d) = %q, exact %f", tokens, u.Window, got, pct)
		}
	}
}

func TestPropContextMarkdownKeepsText(t *testing.T) {
	r := propsSeed(3)
	pieces := []string{"<tag>", "</tag>", "<a b=\"1\">", "{\"k\": [1, 2]}", "[1,", "```", "~~~", "text", "  indented", "- item", "# head", "", "`code`", "x > y", "<", ">", "{", "]", "\t"}
	strip := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, s)
	}
	for range 20000 {
		var lines []string
		for range r.Intn(8) {
			var b strings.Builder
			for range 1 + r.Intn(3) {
				b.WriteString(pieces[r.Intn(len(pieces))])
			}
			lines = append(lines, b.String())
		}
		in := strings.Join(lines, "\n")
		out := contextMarkdown(in)
		// Every non-space character of the input survives in order.
		want := []rune(strip(in))
		j := 0
		for _, c := range strip(out) {
			if j < len(want) && c == want[j] {
				j++
			}
		}
		if j != len(want) {
			t.Fatalf("lost text at %d of %q\ninput  %q\noutput %q", j, string(want), in, out)
		}
	}
}
