package daemon

import (
	"slices"
	"strconv"
	"testing"

	"albedo/cli/internal/daemon/protocol"
)

func TestSuiteGlancesListMCPBelowSkills(t *testing.T) {
	var wire []protocol.Glance
	for _, title := range []string{"active work", "scheduled", "skills", "mcp", "tasks"} {
		wire = append(wire, protocol.Glance{Title: title})
	}
	var titles []string
	for _, glance := range sortedGlances(wire) {
		titles = append(titles, glance.Title)
	}
	want := []string{"active work", "scheduled", "skills", "mcp", "tasks"}
	if !slices.Equal(titles, want) {
		t.Fatalf("glance order = %v, want %v", titles, want)
	}
}

// TestPropGlancesOrder checks the sidebar order against an independent rule:
// titles ascending, except that the mcp list follows skills.
func TestPropGlancesOrder(t *testing.T) {
	titles := []string{"mcp", "skills", "tasks", "active work", "scheduled", ""}
	r := propSeed(2)
	for i := range 500 {
		var wire []protocol.Glance
		var wantTitles []string
		for n := r.Intn(7); n > 0; n-- {
			title := titles[r.Intn(len(titles))]
			row := strconv.Itoa(len(wire))
			wire = append(wire, protocol.Glance{Title: title, Rows: []protocol.PageRow{{ID: row, Text: "row " + row}}})
			wantTitles = append(wantTitles, title)
		}
		var got []string
		for _, glance := range sortedGlances(wire) {
			got = append(got, glance.Title)
			if len(glance.Rows) != 1 || glance.Rows[0].Text != "row "+glance.Rows[0].ID {
				t.Fatalf("case %d: glance %+v lost its row", i, glance)
			}
		}
		if len(got) != len(wantTitles) {
			t.Fatalf("case %d: %v lost entries: %v", i, wantTitles, got)
		}
		sortedWant := slices.Clone(wantTitles)
		slices.Sort(sortedWant)
		sortedGot := slices.Clone(got)
		slices.Sort(sortedGot)
		if !slices.Equal(sortedWant, sortedGot) {
			t.Fatalf("case %d: multiset %v != %v", i, sortedGot, sortedWant)
		}
		for a := range got {
			for b := a + 1; b < len(got); b++ {
				if glanceBefore(got[b], got[a]) {
					t.Fatalf("case %d: order %v puts %q before %q", i, got, got[a], got[b])
				}
			}
		}
		lastSkills, mcp := slices.Index(got, "skills"), slices.Index(got, "mcp")
		for lastSkills >= 0 && lastSkills+1 < len(got) && got[lastSkills+1] == "skills" {
			lastSkills++
		}
		if lastSkills >= 0 && mcp >= 0 && mcp != lastSkills+1 {
			t.Fatalf("case %d: order %v does not put mcp right after skills", i, got)
		}
	}
}

// glanceBefore reports whether the documented sidebar order puts a before b:
// titles ascending, except that the mcp list follows skills.
func glanceBefore(a, b string) bool {
	switch {
	case a == b:
		return false
	case a == "skills" && b == "mcp":
		return true
	case a == "mcp":
		return b > "skills"
	case b == "mcp":
		return a < "skills"
	}
	return a < b
}
