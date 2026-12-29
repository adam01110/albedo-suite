package transcript

import (
	"fmt"
	"maps"
	"regexp"
	"slices"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalui/presentation"
)

// A row action is a click target. Like the copy marks in selection.go, its
// mark is a zero-width APC string, so the row itself says what a click on it
// does and survives wrapping, trimming, and rebuilds. The transcript renderer removes
// it before rendering to the terminal.
const (
	// VerbCopy copies a turn's replies as the markdown they were written in.
	VerbCopy = "copy"
	// VerbOpen lists or hides the steps of a burst.
	VerbOpen = "open"
	// VerbMore shows or folds a subagent's letter, or the rest of a long
	// message of yours, of a note, or of a web search's answer,
	// or the larger preview of an image.
	VerbMore = "more"
	// VerbArtifact opens an artifact page in the browser.
	VerbArtifact = "artifact"
	// VerbSession opens a session this one started.
	VerbSession = "session"
)

var actionMark = regexp.MustCompile(`\x1b_albedo:(copy|open|more|artifact|cancel|session):([A-Za-z0-9._:-]+)\x1b\\`)

type RowAction struct{ Verb, Key string }

func (a RowAction) mark() string { return "\x1b_albedo:" + a.Verb + ":" + a.Key + "\x1b\\" }

func ActionOf(row string) (RowAction, bool) {
	hit := actionMark.FindStringSubmatch(row)
	if hit == nil {
		return RowAction{}, false
	}
	return RowAction{Verb: hit[1], Key: hit[2]}, true
}

// EntryKey names an entry by what it says, so the mark on its rows still
// finds it after the transcript is rebuilt.
func EntryKey(entry Entry) string {
	shellID := ""
	if entry.ShellCommand != nil {
		shellID = entry.ShellCommand.ID
	}
	h := presentation.HashString(presentation.HashSeed, string(entry.Kind)+"\x00"+entry.ToolName+"\x00"+entry.Text+"\x00"+entry.ToolResult+"\x00"+shellID+"\x00"+fmt.Sprint(entry.ToolArgs))
	return fmt.Sprintf("%x-%x", entry.Timestamp, h)
}

// ToggleBlock renders a card before and after changing its fold state.
func (r Renderer) ToggleBlock(key string, before []Entry, entry Entry, flags DisplayFlags) (next Renderer, old, fresh []string, open bool) {
	old, _ = r.Block(before, entry, flags)
	r = r.Toggle(key)
	fresh, _ = r.Block(before, entry, flags)
	return r, old, fresh, r.open[key]
}

// ToggleBurstBlock preserves the other folds while rendering the change.
func (r Renderer) ToggleBurstBlock(key string, before, burst []Entry, flags DisplayFlags) (next Renderer, old, fresh []string, open bool) {
	old = r.BurstBlock(before, burst, flags)
	r = r.Toggle(key)
	fresh = r.BurstBlock(before, burst, flags)
	return r, old, fresh, r.open[key]
}

func (r Renderer) Toggle(key string) Renderer {
	r.open = maps.Clone(r.open)
	if r.open == nil {
		r.open = map[string]bool{}
	}
	r.open[key] = !r.open[key]
	return r
}

func (r Renderer) ToggleFoldState(key string) (Renderer, bool) {
	r = r.Toggle(key)
	return r, r.open[key]
}

// CloseFold releases a card's open state when its output is replaced.
func (r Renderer) CloseFold(key string) Renderer {
	if r.open[key] {
		r.open = maps.Clone(r.open)
		r.open[key] = false
	}
	return r
}

func (r Renderer) ShellOutputGrew(entry Entry, command *daemon.ShellCommand) bool {
	return entry.shellOutputLoaded && r.open[EntryKey(entry)] && command.OutputBytes > int64(len(entry.shellExpandedOutput))
}

// AnchorShift is how far a block opening at its row clicked moved the rows
// next to that row: a card's sections above the click open too. It follows
// the nearest neighbor that appears once in the block.
func AnchorShift(old, fresh []string, clicked int) int {
	for _, at := range []int{clicked - 1, clicked + 1} {
		if at < 0 || at >= len(old) {
			continue
		}
		if count(old, old[at]) == 1 {
			if moved := slices.Index(fresh, old[at]); moved >= 0 {
				return moved - at
			}
		}
	}
	return 0
}

func count(rows []string, row string) int {
	n := 0
	for _, r := range rows {
		if r == row {
			n++
		}
	}
	return n
}

// FoldAt is the index of the first of rows that folds key.
func FoldAt(rows []string, key string) int {
	return max(0, slices.IndexFunc(rows, func(line string) bool {
		act, ok := ActionOf(line)
		return ok && act == RowAction{VerbMore, key}
	}))
}

// toggleLookup shows or folds the rest of the web search answer whose fold
// row is at row. Its burst renders again; the clicked row keeps its place on
// screen, as toggleFold keeps a message's.

func (r Renderer) Expanded(key string) bool { return r.open[key] }
