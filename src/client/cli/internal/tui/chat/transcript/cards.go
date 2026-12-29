package transcript

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"albedo/cli/internal/daemon"

	"albedo/cli/internal/terminalclient/chrome"

	"github.com/charmbracelet/x/ansi"
)

// A tool card is one call in verbose mode, on a panel the width of the
// transcript: the call's name and how long it took, the code it ran, what it
// did, and what it printed. A long section shows its start (the newest calls,
// for what it did) and a fold row; a click on any fold row opens the card.
const (
	cardCodeRows   = 10
	cardCallRows   = 8
	cardOutputRows = 5
)

func renderPanelRow(text string, inner int) string {
	text = ansi.Truncate(text, inner, "…")
	return chrome.DiffPanel() + " " + chrome.KeepBackground(text) + strings.Repeat(" ", max(0, inner-ansi.StringWidth(text))) + " " + chrome.AnsiReset
}

func (r Renderer) ShellCard(entry Entry, width int) []string {
	command := entry.ShellCommand
	if command == nil {
		return nil
	}
	key := EntryKey(entry)
	open := r.open[key]
	inner := max(1, width-2)
	panel := func(text string) string { return renderPanelRow(text, inner) }

	head := chrome.DefaultStyles.Busy.Render("! " + OneLine(command.Command))
	rows := []string{MarkChrome + panel(fit(head, shellCardStatus(command), inner))}
	if command.Status == "running" {
		rows = append(rows, MarkChrome+RowAction{"cancel", command.ID}.mark()+panel(chrome.DefaultStyles.Faint.Render("running · click to cancel · ctrl+shift+x cancels latest")))
	}
	body := shellCardBodyRows(entry, command, open, inner, panel)
	rows = appendShellCardBody(rows, body, entry, command, key, open, panel)
	if command.Truncated {
		rows = append(rows, panel(chrome.DefaultStyles.Error.Render("capture capped at 16 MiB; later output is unavailable")))
	}
	if message := daemon.ShellCommandErrorText(*command); message != "" {
		rows = append(rows, panel(chrome.DefaultStyles.Error.Render(OneLine(message))))
	}
	if open && entry.shellOutputLoaded {
		rows = append(rows, MarkChrome+RowAction{VerbMore, key}.mark()+panel(chrome.DefaultStyles.Faint.Render(toggleOpen+"show less")))
	}
	return rows
}

func shellCardStatus(command *daemon.ShellCommand) string {
	state := command.Status
	if command.ExitCode != nil {
		state += fmt.Sprintf(" · exit %d", *command.ExitCode)
	}
	status := chrome.DefaultStyles.Faint.Render(" " + state)
	if delivery := shellCardDelivery(command); delivery != "" {
		status += chrome.DefaultStyles.Faint.Render(" · " + delivery)
	}
	return status
}

func shellCardDelivery(command *daemon.ShellCommand) string {
	if command.Status == "running" {
		return ""
	}
	switch command.Delivery {
	case "pending":
		return "queued for agent"
	case "delivered":
		return "sent to agent"
	default:
		return ""
	}
}

func shellCardBodyRows(entry Entry, command *daemon.ShellCommand, open bool, inner int, panel func(string) string) []string {
	output := command.Output
	if open && entry.shellOutputLoaded {
		output = entry.shellExpandedOutput
	}
	lines := PlainLines(strings.TrimRight(output, "\n"))
	if command.Output == "" {
		message := "(no output)"
		if command.Status == "running" {
			message = "(no output yet)"
		}
		lines = []string{message}
	}
	var body []string
	for _, line := range wrapped(lines, inner) {
		body = append(body, panel(chrome.DefaultStyles.Faint.Render(line)))
	}
	return body
}

func appendShellCardBody(rows, body []string, entry Entry, command *daemon.ShellCommand, key string, open bool, panel func(string) string) []string {
	if open && entry.shellOutputLoaded {
		return append(rows, body...)
	}
	shown := min(cardOutputRows, len(body))
	rows = append(rows, body[:shown]...)
	hasMoreRetained := command.OutputBytes > int64(len(command.Output))
	if open && !entry.shellOutputLoaded && hasMoreRetained {
		return append(rows, panel(chrome.DefaultStyles.Faint.Render("loading full retained output…")))
	}
	if len(body) > shown || hasMoreRetained || command.Truncated {
		label := fmt.Sprintf("%s%d more lines · click to expand", toggleClosed, max(0, len(body)-shown))
		rows = append(rows, MarkChrome+RowAction{VerbMore, key}.mark()+panel(chrome.DefaultStyles.Faint.Render(label)))
	}
	return rows
}

type cardSectionBuilder struct {
	key    string
	open   bool
	folded bool
	rows   []string
	panel  func(string) string
}

// add adds a block of panel rows, after a blank one unless it follows the
// name, keeping its first limit rows (its last, when newest) while the card is
// closed.
func (b *cardSectionBuilder) add(body []string, limit int, newest bool, noun string) {
	if len(body) == 0 {
		return
	}
	if len(b.rows) > 1 {
		b.rows = append(b.rows, MarkChrome+b.panel(""))
	}
	long := len(body) > limit+foldSlack
	b.folded = b.folded || long
	if b.open || !long {
		b.rows = append(b.rows, body...)
		return
	}
	hidden := len(body) - limit
	foldRow := MarkChrome + RowAction{VerbMore, b.key}.mark() + b.panel(chrome.DefaultStyles.Faint.Render(fmt.Sprintf("%s%d more %s · click to expand", toggleClosed, hidden, noun)))
	if newest {
		b.rows = append(append(b.rows, foldRow), body[hidden:]...)
		return
	}
	b.rows = append(append(b.rows, body[:limit]...), foldRow)
}

// finish adds the closing control only when an open card actually folded.
func (b *cardSectionBuilder) finish() []string {
	if b.open && b.folded {
		b.rows = append(b.rows, MarkChrome+RowAction{VerbMore, b.key}.mark()+b.panel(chrome.DefaultStyles.Faint.Render(toggleOpen+"show less")))
	}
	return b.rows
}

func (r Renderer) ToolCard(entry Entry, flags DisplayFlags, width int) []string {
	key := EntryKey(entry)
	open := r.open[key]
	failed := ToolFailed(entry)
	inner := max(1, width-2)
	panel := func(row string) string { return renderPanelRow(row, inner) }

	builder := cardSectionBuilder{
		key:   key,
		open:  open,
		rows:  []string{MarkChrome + panel(toolCardHeader(entry, failed, inner))},
		panel: panel,
	}
	builder.add(r.toolCardInputRows(entry, inner, panel), cardCodeRows, false, "lines")
	builder.add(r.cardCalls(entry.ToolTrace, flags, inner, panel), cardCallRows, true, "calls")
	builder.add(toolCardOutputRows(entry, inner, panel), cardOutputRows, false, "lines")
	return builder.finish()
}

func toolCardHeader(entry Entry, failed bool, inner int) string {
	name, glyph := cardName(entry), chrome.DefaultStyles.Busy
	if failed {
		name, glyph = chrome.Icon.CallFailed+" "+name, chrome.DefaultStyles.Error
	}
	var facts []string
	// A cell's title is its first line, which the card shows as code.
	if entry.ToolName != "python" && entry.ToolTitle != "" {
		facts = append(facts, OneLine(entry.ToolTitle))
	}
	if took := cellDuration(entry); took != "" {
		facts = append(facts, took)
	}
	if failed {
		facts = append(facts, "failed")
	}
	facts = append(facts, formatClock(entry.Timestamp))
	return fit(glyph.Bold(true).Render(name), chrome.DefaultStyles.Faint.Render(" "+strings.Join(facts, " · ")), inner)
}

func (r Renderer) toolCardInputRows(entry Entry, inner int, panel func(string) string) []string {
	code, lang := entry.cardInput()
	if strings.TrimSpace(code) == "" {
		return nil
	}
	var body []string
	for _, line := range wrapped(highlightLines(PlainLines(strings.TrimRight(code, "\n")), lexerFor(lang), r.highlights), inner) {
		body = append(body, panel(line))
	}
	return body
}

func toolCardOutputRows(entry Entry, inner int, panel func(string) string) []string {
	var body []string
	for _, part := range cardOutput(entry) {
		ink := chrome.DefaultStyles.Faint
		if part.failed {
			ink = chrome.DefaultStyles.Error
		}
		for _, line := range wrapped(PlainLines(part.text), inner) {
			body = append(body, panel(ink.Render(line)))
		}
	}
	return body
}

// wrapped is lines wrapped to width, the rows a line wraps onto marked as
// continuing it, so a copy joins them back.
func wrapped(lines []string, width int) []string {
	var rows []string
	for _, line := range lines {
		rows = append(rows, markChunks(line, WrapOrChunkLine(line, width))...)
	}
	return rows
}

// cardCalls is what a call did, a row each: the commands, reads, searches and
// displays its trace recorded, then the files it changed, with their diffs
// when ctrl+j shows them.
func (r Renderer) cardCalls(trace *daemon.ToolTrace, flags DisplayFlags, width int, panel func(string) string) []string {
	if trace == nil {
		return nil
	}
	var rows []string
	for _, act := range trace.Activities {
		rows = append(rows, r.cardActivityRows(act, width, panel)...)
	}
	for _, change := range trace.Changes {
		rows = append(rows, r.cardChangeRows(change, flags.Diffs, width, panel)...)
	}
	if trace.Truncated {
		rows = append(rows, MarkChrome+panel(chrome.DefaultStyles.Faint.Render("some activity was not captured; this list is incomplete")))
	}
	return rows
}

func (r Renderer) cardActivityRows(act daemon.ToolActivity, width int, panel func(string) string) []string {
	if act.Kind == "artifact" {
		return []string{MarkChrome + panel(artifactRow(act, width))}
	}
	head := callGlyph(act) + " " + chrome.DefaultStyles.Busy.Render(act.Kind) + " "
	took := ""
	if act.Ms != nil {
		took = " " + chrome.DefaultStyles.Decor.Render(formatMillis(*act.Ms))
	}
	availWidth := width - ansi.StringWidth(head) - ansi.StringWidth(took)
	target := chrome.DefaultStyles.Faint.Render(r.shortTarget(act.Target, isPath(act), availWidth))
	if act.Kind == "run" {
		command := highlightLines(PlainLines(r.Named(act.Target)), lexerFor("command.sh"), r.highlights)
		target = ansi.Truncate(strings.Join(command, " "), max(1, availWidth), "…")
	}
	rows := []string{MarkChrome + panel(head+target+took)}
	if act.Kind == "display" && chrome.Text(act.Detail) != "" {
		for _, row := range r.renderDisplayRows(act.Target, chrome.Text(act.Title), chrome.Text(act.Description), *act.Detail, width) {
			rows = append(rows, panel(row))
		}
	}
	return rows
}

func (r Renderer) cardChangeRows(change daemon.FileChange, showDiffs bool, width int, panel func(string) string) []string {
	counts := ""
	if change.Kind == "diff" {
		counts = "  " + r.diffCounts(change)
	}
	line := r.traceLine(chrome.DefaultStyles.Success.Render(chrome.Icon.CallSucceeded)+" "+chrome.DefaultStyles.Busy.Render("edited"), change.Path, true, width-ansi.StringWidth(counts))
	rows := []string{MarkChrome + panel(fit(line, counts, width))}
	if !showDiffs {
		return rows
	}
	if change.Kind != "diff" {
		return append(rows, MarkChrome+panel(chrome.DefaultStyles.Faint.Render(change.Reason)))
	}
	// the edited row above already names the file
	diff := strings.Split(r.renderDiffPath(change.Diff, change.Path, width), "\n")
	for _, row := range diff[1:] {
		rows = append(rows, panel(row))
	}
	return rows
}

type outputPart struct {
	text   string
	failed bool
}

// cardOutput is what a call printed, then its error: a cell's traceback is
// red, what it printed before failing is not.
func cardOutput(entry Entry) []outputPart {
	var cell struct {
		Output string `json:"output"`
		Value  string `json:"value"`
		Error  string `json:"error"`
	}
	if entry.ToolName != "python" || json.Unmarshal([]byte(entry.ToolResult), &cell) != nil {
		if output := toolOutput(entry); output != "" {
			return []outputPart{{output, ToolFailed(entry)}}
		}
		return nil
	}
	var parts []outputPart
	for _, part := range []outputPart{{cell.Output, false}, {cell.Value, false}, {cell.Error, true}} {
		if part.text = strings.TrimSpace(part.text); part.text != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

// cardInput is what a call was given, and a file name whose language tints
// it: a cell's code, a command, or the arguments of any other call.
func (entry *Entry) cardInput() (text, file string) {
	arg := func(key string) string { s, _ := entry.ToolArgs[key].(string); return s }
	switch entry.ToolName {
	case "python":
		return arg("code"), "cell.py"
	case "shell", "bash":
		return arg("command"), "command.sh"
	}
	keys := slices.Sorted(maps.Keys(entry.ToolArgs))
	lines := make([]string, len(keys))
	for i, key := range keys {
		value, ok := entry.ToolArgs[key].(string)
		if !ok {
			if encoded, err := json.Marshal(entry.ToolArgs[key]); err == nil {
				value = string(encoded)
			}
		}
		lines[i] = key + ": " + value
	}
	return strings.Join(lines, "\n"), ""
}

func cardName(entry Entry) string {
	if entry.ToolName == "shell" || entry.ToolName == "bash" {
		return "shell"
	}
	return entry.ToolName
}

// cellDuration is how long a python cell ran, from its result.
func cellDuration(entry Entry) string {
	var cell struct {
		Duration float64 `json:"duration"`
	}
	if entry.ToolName != "python" || json.Unmarshal([]byte(entry.ToolResult), &cell) != nil || cell.Duration <= 0 {
		return ""
	}
	return formatMillis(int64(cell.Duration * 1000))
}

// formatMillis is a call's duration as pi shows it: 40ms, 1.5s, or past a
// minute 2m 3s.
func formatMillis(ms int64) string {
	switch {
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 60_000:
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	default:
		return FormatElapsed(ms)
	}
}

// callGlyph is how a call inside a cell ended: ✓ or ✗, or · for a call
// still running when its cell finished, or one that records no Outcome.
func callGlyph(act daemon.ToolActivity) string {
	switch {
	case act.Ok == nil:
		return chrome.DefaultStyles.Faint.Render(chrome.Icon.CallPending)
	case *act.Ok:
		return chrome.DefaultStyles.Success.Render(chrome.Icon.CallSucceeded)
	default:
		return chrome.DefaultStyles.Error.Render(chrome.Icon.CallFailed)
	}
}

// PlainLines is text as rows of printable cells: tool output may carry
// colors, tabs, and carriage returns that would wreck the panel around it.
func PlainLines(text string) []string { return chrome.PlainLines(text) }

// PlainText sanitizes multiline text while preserving intentional line breaks.
func PlainText(text string) string { return chrome.PlainText(text) }

// artifactRow renders one selectable artifact activity consistently in transcript and cards.
func artifactRow(activity daemon.ToolActivity, width int) string {
	if activity.Artifact == nil {
		return ""
	}
	label := "↗ open artifact albedo made for you: " + activity.Target
	if activity.Artifact.Version > 1 {
		label = fmt.Sprintf("↗ open artifact albedo updated: %s · v%d", activity.Target, activity.Artifact.Version)
	}
	key := activity.Artifact.ID + "." + strconv.FormatInt(activity.Artifact.Version, 10)
	tail := chrome.DefaultStyles.Faint.Render(" · ") + chrome.DefaultStyles.Muted.Render("⧉")
	return fit(RowAction{Verb: VerbArtifact, Key: key}.mark()+chrome.DefaultStyles.Busy.Render(label), tail, width)
}
