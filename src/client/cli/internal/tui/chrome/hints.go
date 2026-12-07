package chrome

import (
	"slices"

	"github.com/charmbracelet/x/ansi"
)

type FooterRenderer func(int, []Hint, string, bool) string

func orderedHints(hints []Hint) []Hint {
	rank := func(h Hint) int {
		switch {
		case h.Lead:
			return -1
		case h.Key == "esc":
			return 4
		case h.Key == "ctrl+s" && (h.Does == "save" || h.Does == "allow"):
			return 0
		case h.Key == "enter":
			return 1
		case h.Key == VerticalKeys || h.Key == HorizontalKeys || h.Key == TabArrowKeys:
			return 2
		default:
			return 3
		}
	}
	out := slices.Clone(hints)
	slices.SortStableFunc(out, func(a, b Hint) int { return rank(a) - rank(b) })
	return out
}

func fitHints(hints []Hint, room int) (string, []Hint) {
	if room <= 0 {
		return "", nil
	}
	ordered := orderedHints(hints)
	var exit []Hint
	if len(ordered) > 0 && ordered[len(ordered)-1].Key == "esc" {
		exit = ordered[len(ordered)-1:]
		ordered = ordered[:len(ordered)-1]
	}
	tail := exit
	if len(hints) > 2 {
		tail = append([]Hint{{Key: "F1", Does: "help"}}, exit...)
	}
	for n := min(3, len(ordered)); n >= min(1, len(ordered)); n-- {
		list := append(slices.Clone(ordered[:n]), tail...)
		if len(list) == 0 {
			continue
		}
		if line := " " + KeyHints(list...); ansi.StringWidth(line) <= room {
			return line, list
		}
	}
	if len(ordered) > 0 && len(exit) > 0 {
		line := " " + KeyHints(ordered[0], exit[0])
		if ansi.StringWidth(line) <= room {
			return line, []Hint{ordered[0], exit[0]}
		}
	}
	fallback := exit
	if len(ordered) > 0 {
		fallback = ordered[:1]
	}
	line := KeyHints(fallback...)
	if ansi.StringWidth(line) <= room-1 {
		return " " + line, fallback
	}
	return " " + ansi.Truncate(line, max(0, room-1), "…"), nil
}

// ShortcutHints includes F1 in the active screen's advertised actions.
func ShortcutHints(hints []Hint) []Hint {
	return orderedHints(append(slices.Clone(hints), Hint{Key: "F1", Does: "help"}))
}
