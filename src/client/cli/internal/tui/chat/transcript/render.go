package transcript

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/tui/chat/jobnote"
	"albedo/cli/internal/tui/chat/started"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/charmbracelet/x/ansi"
)

type DisplayFlags struct {
	AssistantName string
	Thinking      bool
	Tools         bool
	Diffs         bool
	Compaction    bool
}

type Renderer struct {
	// Open holds the keys of expanded bursts, messages, and notes.
	open map[string]bool
	// ToolImages holds the loaded history image previews by reference
	// (albedo-suite); nil when the terminal draws no images.
	ToolImages map[string]ImagePreview
	// highlights keeps the chat's colored code and diff lines; nil keeps none.
	highlights *highlightCache
	// live is the reply streaming in, kept as rows so a draw renders only what
	// arrived. Models are copied by value; the rows belong to the renderer the
	// way the highlight cache does.
	live     *liveRender
	liveKind EntryKind
	liveText string
	// Workspace roots the paths trace rows name.
	workspace string
	bodyWidth int
	// started are the sessions drawn among the entries.
	started started.List
}

// Relocate discards cached paths shortened against the old workspace.
func (r Renderer) Relocate(workspace string) Renderer {
	if r.workspace != workspace {
		r.workspace, r.live = workspace, nil
	}
	return r
}

// FitBody changes the settled transcript width only when its rendered size changes.
func (r Renderer) FitBody(available int) (Renderer, bool) {
	body := min(100, available)
	if body == r.bodyWidth {
		return r, false
	}
	r.bodyWidth = body
	return r, true
}

func formatClock(timestamp int64) string {
	if timestamp <= 0 {
		return ""
	}
	return time.UnixMilli(timestamp).Format("15:04:05")
}

// speaker names who wrote a chat entry, or "" for tool and status rows.
func speaker(entry Entry) string {
	switch entry.Kind {
	case EntryUser:
		return cmp.Or(entry.Speaker, "You")
	case EntryAssistant:
		return cmp.Or(entry.Speaker, "albedo")
	case EntryThinking, EntryTool, EntryShell, EntryNote, EntryError, EntryCompacted, EntryTurnEnd, EntryStarted:
		return ""
	default:
		return ""
	}
}

// prior is what a new entry follows: the newest chat author, and when the
// conversation last moved, which a turn's end also marks.
type prior struct {
	speaker string
	at      int64
}

func priorOf(entries []Entry) prior {
	var p prior
	for i := len(entries) - 1; i >= 0 && p.speaker == ""; i-- {
		e := entries[i]
		if p.at == 0 && (e.Kind == EntryTurnEnd || speaker(e) != "") {
			p.at = e.Timestamp
		}
		p.speaker = speaker(e)
	}
	return p
}

// Recent is as much of the end of entries as priorOf and a separator read:
// back to the newest entry with a speaker.
func Recent(entries []Entry) []Entry {
	for i, entry := range slices.Backward(entries) {
		if speaker(entry) != "" {
			return entries[i:]
		}
	}
	return entries
}

// awayMs is the pause before your message that earns a "later" note.
const awayMs = 30 * 60_000

// nameplate labels a change of speaker, so a turn that resumes after tool
// rows keeps its author's name once. Verbose mode labels every message.
func (r Renderer) nameplate(entry Entry, flags DisplayFlags, before prior) string {
	who := speaker(entry)
	if !flags.Tools && who == before.speaker && entry.MailKind == "" {
		return ""
	}
	style := chrome.DefaultStyles.Agent
	if entry.IsPersonMessage() {
		style = chrome.DefaultStyles.You
	}
	plate := MarkChrome + style.Render(nameplateLabel(entry, who, flags))
	if meta := nameplateMeta(entry, flags, before); len(meta) > 0 {
		plate += chrome.DefaultStyles.Faint.Render(" · " + strings.Join(meta, " · "))
	}
	return plate
}

func nameplateLabel(entry Entry, who string, flags DisplayFlags) string {
	if entry.Kind == EntryAssistant && (entry.Speaker == "" || entry.Speaker == "albedo") && flags.AssistantName != "" {
		return flags.AssistantName
	}
	return strings.ToLower(who)
}

func nameplateMeta(entry Entry, flags DisplayFlags, before prior) []string {
	var meta []string
	if entry.MailKind != "" {
		meta = append(meta, entry.MailKind)
	}
	if clock := formatClock(entry.Timestamp); flags.Tools && clock != "" {
		meta = append(meta, clock)
	}
	if gap := entry.Timestamp - before.at; entry.Kind == EntryUser && before.at > 0 && gap >= awayMs {
		meta = append(meta, formatGap(gap))
	}
	switch entry.Pending {
	case Queued:
		meta = append(meta, "queued")
	case Unresolved:
		meta = append(meta, "unresolved")
	case Editing:
		meta = append(meta, "editing")
	case settled, Sending:
	}
	return meta
}

// ErrorRow marks only the label red. Long red text tires the eye, and the
// message reads best in the prose color.
func (r Renderer) ErrorRow(text string) string {
	return chrome.DefaultStyles.Error.Render("error:") + " " + text
}

// signoff closes a turn: a face for how it ended, then how long it took.
func (entry *Entry) signoff() string {
	style := chrome.DefaultStyles.Agent
	switch entry.Mood {
	case MoodFailed:
		style = chrome.DefaultStyles.Error
	case MoodStopped:
		style = chrome.DefaultStyles.Warning
	case MoodPreparing, MoodThinking, MoodResponding, MoodWorking, MoodCompacting,
		MoodStopping, MoodConnecting, MoodDone, moodQuick, moodLong, moodTired:
	}
	var meta []string
	if entry.Mood == MoodStopped {
		meta = append(meta, "stopped by you")
	}
	meta = append(meta, FormatElapsed(entry.ElapsedMs))
	if entry.Tools > 0 {
		unit := "tools"
		if entry.Tools == 1 {
			unit = "tool"
		}
		meta = append(meta, fmt.Sprintf("%d %s", entry.Tools, unit))
	}
	if entry.TokensPerSecond > 0 {
		meta = append(meta, FormatRate(entry.TokensPerSecond))
	}
	if entry.CacheMissTokens > 0 {
		meta = append(meta, formatCount(entry.CacheMissTokens)+" miss")
	}
	if entry.CacheDriftTokens > 0 {
		meta = append(meta, formatCount(entry.CacheDriftTokens)+" drift")
	}
	row := MarkChrome + RowAction{VerbCopy, EntryKey(*entry)}.mark() + style.Render(entry.Mood.Face(entry.Timestamp))
	if len(meta) > 0 {
		row += " " + chrome.DefaultStyles.Faint.Render(strings.Join(meta, " · "))
	}
	return row + chrome.DefaultStyles.Faint.Render(" · ") + chrome.DefaultStyles.Muted.Render("⧉")
}

var diffHunk = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

type diffRow struct {
	gutter, content, bg string
	syntax              bool
}

func cleanDiffText(text string) string {
	return strings.Map(func(ch rune) rune {
		if ch == '\t' || ch < 32 || ch == 127 {
			return ' '
		}
		return ch
	}, text)
}

func formatDiffGutter(style lipgloss.Style, lineNumber int, sign string) string {
	return chrome.KeepBackground(style.Render(fmt.Sprintf("%4d %s ", lineNumber, sign)))
}

func parseDiffRows(diff, displayPath string) []diffRow {
	panel, add, remove := chrome.DiffPanel(), chrome.DiffAdded(), chrome.DiffRemoved()
	parsed := []diffRow{{" ", cleanDiffText(displayPath), panel, false}}
	oldLine, newLine := 0, 0
	for line := range strings.SplitSeq(diff, "\n") {
		if line == "" || strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
			continue
		}
		if hunk := diffHunk.FindStringSubmatch(line); hunk != nil {
			oldLine, _ = strconv.Atoi(hunk[1])
			newLine, _ = strconv.Atoi(hunk[2])
			parsed = append(parsed, diffRow{" ⋮ ", cleanDiffText(line), panel, false})
			continue
		}
		switch line[0] {
		case '+':
			parsed = append(parsed, diffRow{formatDiffGutter(chrome.DefaultStyles.Success, newLine, "+"), cleanDiffText(line[1:]), add, true})
			newLine++
		case '-':
			parsed = append(parsed, diffRow{formatDiffGutter(chrome.DefaultStyles.Error, oldLine, "-"), cleanDiffText(line[1:]), remove, true})
			oldLine++
		case ' ':
			parsed = append(parsed, diffRow{formatDiffGutter(chrome.DefaultStyles.Decor, newLine, " "), cleanDiffText(line[1:]), panel, true})
			newLine++
			oldLine++
		default:
			parsed = append(parsed, diffRow{" ⋮ ", cleanDiffText(line), panel, false})
		}
	}
	return parsed
}

func (r Renderer) renderDiffPath(diff, path string, width int) string {
	if width < 8 {
		return "…"
	}
	parsed := parseDiffRows(diff, r.Named(path))
	// One highlighting pass for the whole diff: chroma rebuilds its theme
	// table on every call.
	var code []string
	for _, row := range parsed {
		if row.syntax {
			code = append(code, row.content)
		}
	}
	code = highlightLines(code, lexerFor(path), r.highlights)
	return strings.Join(wrapDiffRows(parsed, code, width), "\n")
}

func wrapDiffRows(parsed []diffRow, code []string, width int) []string {
	var rows []string
	for _, row := range parsed {
		body := chrome.KeepBackground(chrome.DefaultStyles.Faint.Render(row.content))
		if row.syntax {
			body, code = chrome.KeepBackground(code[0]), code[1:]
		}
		gutterWidth := ansi.StringWidth(row.gutter)
		for i, part := range strings.Split(ansi.Hardwrap(body, max(1, width-gutterWidth), true), "\n") {
			prefix := row.gutter
			if i > 0 {
				prefix = strings.Repeat(" ", gutterWidth)
			}
			cell := prefix + part
			rows = append(rows, row.bg+cell+strings.Repeat(" ", max(0, width-ansi.StringWidth(cell)))+chrome.AnsiReset)
		}
	}
	return rows
}

// lexersByName holds the lexer chroma matched to each file name: matching tries
// every lexer's patterns, and a transcript names the same files many times.
var lexersByName sync.Map

func lexerFor(path string) chroma.Lexer {
	name := filepath.Base(path)
	if cached, ok := lexersByName.Load(name); ok {
		lexer, _ := cached.(chroma.Lexer) // nil when no lexer claims the name
		return lexer
	}
	lexer := lexers.Match(name)
	lexersByName.Store(name, lexer)
	return lexer
}

func lineUnit(n int) string {
	if n == 1 {
		return "line"
	}
	return "lines"
}

func (entry *Entry) toolSummary() string {
	arg := func(key string) string {
		if entry.ToolArgs == nil {
			return ""
		}
		return fmt.Sprint(entry.ToolArgs[key])
	}
	switch entry.ToolName {
	case "python":
		if entry.ToolTitle != "" {
			return "python · " + entry.ToolTitle
		}
		if line := chrome.FirstLine(arg("code")); line != "" {
			return "python · " + line
		}
		return "python"
	case "shell":
		return "$ " + chrome.FirstLine(arg("command"))
	case "read_file", "write_file", "edit_file":
		return strings.TrimSuffix(entry.ToolName, "_file") + " " + arg("path")
	default:
		// A tool of an external agent's own says what it did in its title.
		if entry.ToolTitle != "" {
			return entry.ToolName + " · " + entry.ToolTitle
		}
		return entry.ToolName
	}
}

// toolOutput is what a tool printed. Python cells answer with a JSON
// envelope, and counting the envelope reports one line for every cell.
func toolOutput(entry Entry) string {
	if entry.ToolName == "python" {
		var cell struct {
			Output string `json:"output"`
			Value  string `json:"value"`
			Error  string `json:"error"`
		}
		if json.Unmarshal([]byte(entry.ToolResult), &cell) == nil {
			var parts []string
			for _, part := range []string{cell.Output, cell.Value, cell.Error} {
				if part = strings.TrimSpace(part); part != "" {
					parts = append(parts, part)
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return strings.TrimSpace(entry.ToolResult)
}

// OneLine folds text onto one row: control characters and runs of
// whitespace become single spaces.
func OneLine(text string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)), " ")
}

// fit truncates head so the row fits width, keeping tail whole when there is
// room, so a long target never hides the counts after it.
func fit(head, tail string, width int) string {
	if room := width - ansi.StringWidth(tail); room >= 12 {
		return ansi.Truncate(head, room, "…") + tail
	}
	return ansi.Truncate(head+tail, max(1, width), "…")
}

var storeHash = regexp.MustCompile(`/nix/store/[0-9a-z]{32}-`)

// shortTarget fits what a trace row names into room cells. Paths in the
// workspace are named from it, the rest of home from ~, and store hashes are
// elided, in commands too; a path that still overflows loses its middle, so
// the file name stays visible.
func (r Renderer) shortTarget(target string, path bool, room int) string {
	target = r.Named(target)
	width := ansi.StringWidth(target)
	if !path || width <= room || room < 12 {
		return ansi.Truncate(target, max(1, room), "…")
	}
	head := room / 3
	return ansi.Truncate(target, head, "") + "…" + ansi.TruncateLeft(target, width-(room-head-1), "")
}

// namer names targets the way a person reads them: from the workspace, from ~,
// and without store hashes. One replacer serves a whole row.
type namer struct {
	replacer *strings.Replacer
}

func (r Renderer) namer() namer {
	home, _ := os.UserHomeDir()
	var roots []string
	if workspace := ExpandHome(r.workspace, home); workspace != "/" && workspace != "." {
		if resolved := realPath(workspace); resolved != workspace {
			roots = append(roots, resolved+"/", "")
		}
		roots = append(roots, workspace+"/", "")
	}
	if home != "" {
		roots = append(roots, home+"/", "~/")
	}
	// the workspace comes first, so it wins where it sits inside home
	return namer{replacer: strings.NewReplacer(roots...)}
}

// prepareTarget strips what naming always strips, workspace-independently:
// control runs, store hashes. Facts store prepared targets so a render only
// applies the workspace replacer.
func prepareTarget(target string) string {
	return storeHash.ReplaceAllString(OneLine(target), "/nix/store/…-")
}

func (n namer) name(target string) string {
	return n.replacer.Replace(target)
}

func (n namer) all(targets []string) []string {
	named := make([]string, len(targets))
	for i, target := range targets {
		named[i] = n.name(target)
	}
	return named
}

// Named is target as a person reads it; see namer.
func (r Renderer) Named(target string) string {
	return r.namer().name(prepareTarget(target))
}

// realPaths caches realPath: a few workspaces, named on every row drawn.
var realPaths sync.Map

// realPath is path with its symlinks resolved, or path when it cannot be.
// The daemon names files by their real path, so on macOS a workspace under
// /var or /tmp reaches the transcript as /private/var or /private/tmp.
func realPath(path string) string {
	if cached, ok := realPaths.Load(path); ok {
		if resolved, ok := cached.(string); ok {
			return resolved
		}
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = path
	}
	realPaths.Store(path, resolved)
	return resolved
}

func ExpandHome(path, home string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok && home != "" {
		path = filepath.Join(home, rest)
	}
	return filepath.Clean(path)
}

// traceLine is a verb then its target, the target shortened to fit width.
func (r Renderer) traceLine(verb, target string, path bool, width int) string {
	return fit(verb+" "+r.shortTarget(target, path, width-ansi.StringWidth(verb)-1), "", width)
}

// skillRow marks where a skill was loaded, by the model's cell or the
// user's slash command.
func skillRow(name string, width int) string {
	return fit("skill · "+OneLine(name), "", width)
}

func isPath(activity daemon.ToolActivity) bool {
	return activity.Kind == "read" || activity.Kind == "list"
}

func countLines(text string) string {
	n := strings.Count(text, "\n") + 1
	return fmt.Sprintf("%d %s", n, lineUnit(n))
}

// toolRow is the collapsed tool line: what ran, then how much.
func toolRow(entry Entry, failed bool, clock string, width int) string {
	head, tail := entry.ToolRowParts(failed, clock)
	return fit(head, tail, width)
}

// ToolRowParts is toolRow unfitted: what ran, and the " · " tail of how much.
func (entry *Entry) ToolRowParts(failed bool, clock string) (string, string) {
	var tail []string
	if code, ok := entry.ToolArgs["code"].(string); ok && entry.ToolName == "python" {
		if n := strings.Count(strings.TrimSpace(code), "\n") + 1; n > 1 {
			tail = append(tail, countLines(strings.TrimSpace(code)))
		}
	}
	if output := toolOutput(*entry); output != "" {
		tail = append(tail, countLines(output)+" out")
	}
	if failed {
		tail = append(tail, "failed")
	}
	if clock != "" {
		tail = append(tail, clock)
	}
	suffix := ""
	if len(tail) > 0 {
		suffix = " · " + strings.Join(tail, " · ")
	}
	return OneLine(entry.toolSummary()), suffix
}

func (r Renderer) diffCounts(change daemon.FileChange) string {
	return chrome.DefaultStyles.Success.Render(fmt.Sprintf("+%d", change.Added)) + " " + chrome.DefaultStyles.Error.Render(fmt.Sprintf("−%d", change.Removed))
}

// RenderToolTrace is a call's glance in normal mode: what it read, ran and
// searched, then what it changed, with the read of an edited file folded
// into its edit row. Verbose mode draws the call as a card instead.
func (r Renderer) RenderToolTrace(trace *daemon.ToolTrace, flags DisplayFlags, width int) string {
	if trace == nil {
		return ""
	}
	var rows []string
	for _, act := range trace.Activities {
		if act.Kind == "read" && traceEditsPath(trace.Changes, act.Target) {
			continue
		}
		rows = append(rows, r.renderTraceActivity(act, width)...)
	}
	for _, change := range trace.Changes {
		wasRead := traceReadsPath(trace.Activities, change.Path)
		rows = append(rows, r.renderTraceChange(change, wasRead, flags.Diffs, width)...)
	}
	if trace.Truncated {
		rows = append(rows, chrome.DefaultStyles.Faint.Render("some activity was not captured · /v shows what is available"))
	}
	return strings.Join(rows, "\n")
}

func traceReadsPath(activities []daemon.ToolActivity, targetPath string) bool {
	return slices.ContainsFunc(activities, func(act daemon.ToolActivity) bool {
		return act.Kind == "read" && act.Target == targetPath
	})
}

func traceEditsPath(changes []daemon.FileChange, targetPath string) bool {
	return slices.ContainsFunc(changes, func(change daemon.FileChange) bool {
		return change.Path == targetPath
	})
}

func (r Renderer) renderTraceActivity(act daemon.ToolActivity, width int) []string {
	switch act.Kind {
	case "artifact":
		return []string{chrome.DefaultStyles.Faint.Render(artifactRow(act, width))}
	case "skill":
		return []string{chrome.DefaultStyles.Faint.Render(skillRow(act.Target, width))}
	}
	rows := []string{chrome.DefaultStyles.Faint.Render(r.traceLine(act.Kind, act.Target, isPath(act), width))}
	if act.Kind == "display" && chrome.Text(act.Detail) != "" {
		rows = append(rows, r.renderDisplayRows(act.Target, chrome.Text(act.Title), chrome.Text(act.Description), *act.Detail, width)...)
	}
	return rows
}

func (r Renderer) renderTraceChange(change daemon.FileChange, wasRead, showDiffs bool, width int) []string {
	label := "edited"
	if wasRead {
		label = "read + edited"
	}
	counts := ""
	if change.Kind == "diff" {
		counts = "  " + r.diffCounts(change)
	}
	line := r.traceLine(label, change.Path, true, width-ansi.StringWidth(counts))
	rows := []string{fit(chrome.DefaultStyles.Faint.Render(line), counts, width)}
	if !showDiffs {
		return rows
	}
	if change.Kind == "diff" {
		return append(rows, r.renderDiffPath(change.Diff, change.Path, width))
	}
	return append(rows, chrome.DefaultStyles.Faint.Render(change.Reason))
}

// ToolFailed reports the daemon's Outcome for the call.
func ToolFailed(entry Entry) bool {
	return entry.ToolStatus == "failed"
}

func (r Renderer) faintMarkdownRows(text string, width int) []string {
	return r.faintRows(RenderMarkdownAnsi(text, width), width)
}

// faintRows wraps text to width and greys out each row.
func (r Renderer) faintRows(rendered string, width int) []string {
	var rows []string
	for line := range strings.SplitSeq(rendered, "\n") {
		for _, wrapped := range WrapOrChunkLine(line, width) {
			rows = append(rows, chrome.DefaultStyles.Faint.Render(ansi.Strip(wrapped)))
		}
	}
	return rows
}

// RenderEntry renders an entry on its own, so a chat entry always names its author.
func (r Renderer) RenderEntry(entry Entry, flags DisplayFlags, width int) string {
	return r.RenderAfter(prior{}, entry, flags, width)
}

// RenderAfter renders an entry in the context of what came before it.
func (r Renderer) RenderAfter(before prior, entry Entry, flags DisplayFlags, width int) string {
	var rows []string
	switch entry.Kind {
	case EntryUser, EntryAssistant:
		rows = r.renderMessageEntry(before, entry, flags, width)
	case EntryThinking:
		rows = r.renderThinkingEntry(entry, flags, width)
	case EntryShell:
		rows = r.ShellCard(entry, width)
	case EntryTool:
		rows = r.renderToolEntry(entry, flags, width)
	case EntryTurnEnd:
		rows = []string{entry.signoff()}
	case EntryNote:
		rows = r.renderNoteEntry(entry, flags, width)
	case EntryError:
		rows = []string{r.ErrorRow(entry.Text)}
	case EntryCompacted:
		rows = r.renderCompactedEntry(entry, flags, width)
	case EntryStarted:
		rows = r.renderStarted(entry, width)
	}
	return strings.Join(rows, "\n")
}

func (r Renderer) renderMessageEntry(before prior, entry Entry, flags DisplayFlags, width int) []string {
	if r.fromSubagent(entry) {
		return r.renderSubagentMail(before, entry, flags, width)
	}
	var rows []string
	if plate := r.nameplate(entry, flags, before); plate != "" {
		rows = append(rows, plate)
	}
	if entry.Pending != settled {
		// greyed out until the daemon echoes it back
		return append(rows, r.faintMarkdownRows(entry.Text, width)...)
	}
	render := renderCopyable
	if entry.Live {
		render = renderGrowing
	}
	body := render(r.linked(entry), width)
	if entry.IsPersonMessage() {
		body = r.foldTall(entry, body)
	}
	rows = append(rows, body)
	if entry.Kind == EntryUser {
		rows = append(rows, r.renderToolImages(entry, width)...)
	}
	if entry.Skill != nil {
		rows = append(rows, MarkChrome+chrome.DefaultStyles.Faint.Render(skillRow(entry.Skill.Name, width)))
	}
	return rows
}

// fromSubagent reports whether entry is a letter from a child of this session.
// A child says most things in plain messages, which only the list of started
// sessions tells apart from another agent's; a peer on it has no parent.
func (r Renderer) fromSubagent(entry Entry) bool {
	if entry.MailAnswer {
		return true
	}
	sender, ok := r.started.Find(entry.SenderSessionID)
	return ok && sender.ParentID != nil
}

// renderSubagentMail is one row naming the sender, which opens to the letter.
func (r Renderer) renderSubagentMail(before prior, entry Entry, flags DisplayFlags, width int) []string {
	key := EntryKey(entry)
	toggle := toggleClosed
	if r.open[key] {
		toggle = toggleOpen
	}
	entry.MailKind = "" // the row says it is mail
	meta := nameplateMeta(entry, flags, before)
	label := strings.Join(append([]string{toggle + "received mail from " + strings.ToLower(speaker(entry))}, meta...), " · ")
	rows := []string{r.foldRow(key, ansi.Truncate(label, width, "…"))}
	if r.open[key] {
		rows = append(rows, renderCopyable(entry.Text, width))
	}
	return rows
}

func (r Renderer) renderThinkingEntry(entry Entry, flags DisplayFlags, width int) []string {
	rows := []string{MarkChrome + chrome.DefaultStyles.Faint.Render("thinking")}
	if flags.Thinking {
		render := RenderMarkdownAnsi
		if entry.Live {
			render = renderGrowing
		}
		rows = append(rows, r.faintRows(render(entry.Text, width), width)...)
	}
	return rows
}

func (r Renderer) renderToolEntry(entry Entry, flags DisplayFlags, width int) []string {
	if flags.Tools {
		return append(r.ToolCard(entry, flags, width), r.renderToolImages(entry, width)...)
	}
	// a glance: the trace when the harness recorded one, else the call
	var rows []string
	trace := entry.ToolTrace
	hasTrace := trace != nil && (len(trace.Activities) > 0 || len(trace.Changes) > 0)
	failed := ToolFailed(entry)
	if !hasTrace || failed {
		style := chrome.DefaultStyles.Faint
		if failed {
			style = chrome.DefaultStyles.Error
		}
		rows = append(rows, MarkChrome+style.Render(toolRow(entry, failed, "", width)))
	}
	if hasTrace {
		rows = append(rows, markChromeRows(r.RenderToolTrace(trace, flags, width)))
	}
	return append(rows, r.renderToolImages(entry, width)...)
}

func (r Renderer) renderNoteEntry(entry Entry, flags DisplayFlags, width int) []string {
	text := entry.Text
	if entry.NoteOrigin == "honcho" {
		if !flags.Tools {
			return nil
		}
		body := strings.TrimSpace(entry.Text)
		heading, rest, _ := strings.Cut(body, "\n")
		if strings.TrimSpace(heading) == "## Explicit Observations" {
			body = strings.TrimSpace(rest)
		}
		text = "Honcho observations\n" + body
	}
	// Styling the whole note pads short rows to its longest line.
	body := strings.Join(r.faintRows(text, width), "\n")
	compact, ok := jobnote.Compact(text)
	if !ok {
		return []string{r.foldTall(entry, body)}
	}
	key := EntryKey(entry)
	if r.open[key] {
		return []string{body, r.foldRow(key, toggleOpen+"show less")}
	}
	return []string{r.foldRow(key, ansi.Truncate(toggleClosed+compact, width, "…"))}
}

func (r Renderer) renderCompactedEntry(entry Entry, flags DisplayFlags, width int) []string {
	action := "view"
	if flags.Compaction {
		action = "hide"
	}
	verb, noun := compactionWords(entry.Strategy)
	rows := []string{MarkChrome + chrome.DefaultStyles.Faint.Render(fmt.Sprintf("compaction done · %d items %s · ctrl+k %s %s", entry.Evicted, verb, action, noun))}
	if flags.Compaction {
		rows = append(rows, r.faintMarkdownRows(entry.Text, width)...)
	}
	return rows
}

// A message of yours, or a note, taller than foldRows plus foldSlack shows
// its first foldRows rows and a click target for the rest; the slack keeps a
// fold from hiding only a line or two.
const (
	foldRows  = 10
	foldSlack = 2
)

// foldTall is body, a settled entry's rendered rows, cut to its first rows
// until the entry's key is in Open.
func (r Renderer) foldTall(entry Entry, body string) string {
	rows := strings.Split(body, "\n")
	if len(rows) <= foldRows+foldSlack {
		return body
	}
	key := EntryKey(entry)
	if r.open[key] {
		return body + "\n" + r.foldRow(key, toggleOpen+"show less")
	}
	label := fmt.Sprintf("%s%d more lines · click to expand", toggleClosed, len(rows)-foldRows)
	return strings.Join(rows[:foldRows], "\n") + "\n" + r.foldRow(key, label)
}

func (r Renderer) foldRow(key, label string) string {
	return MarkChrome + RowAction{VerbMore, key}.mark() + chrome.DefaultStyles.Faint.Render(label)
}

// compactionWords names what a strategy did with the evicted items and what
// ctrl+k shows: snapcompact archives them as rendered frames, coding-lcm and
// persistent-agent (lcm in older transcripts) fold them into summary nodes,
// and rolling (or an unnamed strategy) summarizes them.
func compactionWords(strategy string) (verb, noun string) {
	switch strategy {
	case "snapcompact":
		return "archived as frames", "archive"
	case "coding-lcm", "persistent-agent", "lcm":
		return "folded", "folds"
	default:
		return "summarized", "summary"
	}
}

// Compact entries are one-line summaries. A run of them stacks without blank
// rows so a burst of tool calls reads as one block.
func Compact(entry Entry, flags DisplayFlags) bool {
	switch entry.Kind {
	case EntryTool:
		return !flags.Tools && len(entry.Images) == 0
	case EntryThinking:
		return !flags.Thinking
	case EntryUser, EntryAssistant, EntryShell, EntryNote, EntryError, EntryCompacted, EntryTurnEnd, EntryStarted:
		return false
	}
	return false
}

// Separated reports whether a blank row belongs between two adjacent entries.
// A turn's signoff hangs directly under the turn it closes.
func Separated(prev *Entry, next Entry, flags DisplayFlags) bool {
	return prev != nil && next.Kind != EntryTurnEnd && (!Compact(*prev, flags) || !Compact(next, flags))
}

// RailWidth is the rail and the space after it, at the start of every row.
func (r Renderer) RailWidth() int {
	if r.bodyWidth >= 48 {
		return 3
	}
	return 2
}

// Lane is the rail an entry hangs on. A turn is one unbroken rail: yours in
// your color, albedo's in its color, dimmer while it works in tools.
type Lane int

const (
	LaneNone Lane = iota
	laneYou
	laneAgent
	LaneBusy
)

func LaneOf(entry Entry) Lane {
	switch entry.Kind {
	case EntryUser:
		return laneYou
	case EntryAssistant, EntryTurnEnd, EntryError:
		return laneAgent
	case EntryTool, EntryThinking, EntryShell, EntryStarted:
		return LaneBusy
	case EntryNote, EntryCompacted:
		return LaneNone
	}
	return LaneNone
}

// Joint is the Lane of the blank row between two entries, so the rail
// carries through a turn and breaks between turns.
func Joint(above, below Lane) Lane {
	switch {
	case above == LaneNone || below == LaneNone || (above == laneYou) != (below == laneYou):
		return LaneNone
	case above == LaneBusy || below == LaneBusy:
		return LaneBusy
	}
	return above
}

func (r Renderer) Rail(l Lane) string {
	gap := strings.Repeat(" ", r.RailWidth()-1)
	switch l {
	case laneYou:
		return chrome.DefaultStyles.You.Render("│") + gap
	case laneAgent:
		return chrome.DefaultStyles.Agent.Render("│") + gap
	case LaneBusy:
		return chrome.DefaultStyles.Busy.Render("│") + gap
	case LaneNone:
		return strings.Repeat(" ", r.RailWidth())
	}
	return strings.Repeat(" ", r.RailWidth())
}

// Block is an entry as finished transcript rows: the blank row that
// separates it from the entry before, when one belongs, then its rows
// wrapped beside its rail. head indexes the entry's first row.
func (r Renderer) Block(before []Entry, entry Entry, flags DisplayFlags) (rows []string, head int) {
	if entry.NoteOrigin == "honcho" && !flags.Tools {
		return nil, 0
	}
	return r.frame(before, entry, flags, func(width int) string {
		return r.RenderAfter(priorOf(before), entry, flags, width)
	})
}

// BurstBlock is a burst as finished transcript rows, framed like a Block.
func (r Renderer) BurstBlock(before, burst []Entry, flags DisplayFlags) []string {
	rows, _ := r.frame(before, burst[0], flags, func(width int) string {
		return r.RenderBurst(burst, flags, width)
	})
	return rows
}

// Frame hangs body beside first's rail, after the blank row that separates
// it from before when one belongs. head indexes body's first row.
func (r Renderer) frame(before []Entry, first Entry, flags DisplayFlags, body func(width int) string) (rows []string, head int) {
	if separate, ok := r.separator(before, first, flags); ok {
		rows = append(rows, separate)
	}
	head = len(rows)
	return r.frameRows(rows, LaneOf(first), body(r.TextWidth())), head
}

// separator is the blank row that belongs between entry and the one before it,
// on the Lane the two share.
func (r Renderer) separator(before []Entry, entry Entry, flags DisplayFlags) (string, bool) {
	for len(before) > 0 && before[len(before)-1].NoteOrigin == "honcho" && !flags.Tools {
		before = before[:len(before)-1]
	}
	if n := len(before); n > 0 && Separated(&before[n-1], entry, flags) {
		return strings.TrimRight(r.Rail(Joint(LaneOf(before[n-1]), LaneOf(entry))), " "), true
	}
	return "", false
}

// TextWidth is the width an entry's markdown is rendered at: the body's width
// beside its rail.
func (r Renderer) TextWidth() int { return max(1, r.bodyWidth-r.RailWidth()) }

// frameRows adds a rendered body to rows: every line of it wrapped to the body
// width beside rail, marked as the line it continues.
func (r Renderer) frameRows(rows []string, own Lane, body string) []string {
	width := r.TextWidth()
	gutter := r.Rail(own)
	for line := range strings.SplitSeq(body, "\n") {
		for _, chunk := range markChunks(line, WrapOrChunkLine(line, width)) {
			rows = append(rows, gutter+chunk)
		}
	}
	return rows
}

// LiveHead is the rows above the body of an entry still streaming in: the row
// separating it from the entry before, then its plate, or the word a thought's
// rows are read as. It has to match RenderAfter, which is the same entry once
// it settles row for row.
func (r Renderer) LiveHead(before []Entry, entry Entry, flags DisplayFlags) []string {
	var rows []string
	if separate, ok := r.separator(before, entry, flags); ok {
		rows = append(rows, separate)
	}
	if entry.Kind == EntryThinking {
		return r.frameRows(rows, LaneOf(entry), MarkChrome+chrome.DefaultStyles.Faint.Render("thinking"))
	}
	if plate := r.nameplate(entry, flags, priorOf(before)); plate != "" {
		rows = r.frameRows(rows, LaneOf(entry), plate)
	}
	return rows
}

// LiveBody adds a piece of a live entry's markdown to rows. A thought is greyed
// row by row; a reply keeps its markdown. Both are framed like the body of a
// settled entry, which is what makes the rows the same ones.
func (r Renderer) LiveBody(rows []string, entry Entry, piece string, faint bool) []string {
	if faint {
		piece = strings.Join(r.faintRows(piece, r.TextWidth()), "\n")
	}
	return r.frameRows(rows, LaneOf(entry), piece)
}

// Settle is the rows entry settles after before: none for a compact entry,
// whose burst waits for what ends it, else the burst it ends, the sessions
// started since the entry before, then itself. older says entries from before
// the first of before are still to load.
// head indexes the entry's first row.
func (r Renderer) Settle(before []Entry, older bool, entry Entry, flags DisplayFlags) (rows []string, head int) {
	if Compact(entry, flags) {
		return nil, 0
	}
	if burst := TrailingBurst(before, flags); len(burst) > 0 {
		rows = r.BurstBlock(before[:len(before)-len(burst)], burst, flags)
	}
	if sessions, ok := r.startedEntry(before, entry.Timestamp, older, flags); ok {
		block, _ := r.Block(before, sessions, flags)
		rows, before = append(rows, block...), append(slices.Clip(before), sessions)
	}
	block, at := r.Block(before, entry, flags)
	return append(rows, block...), len(rows) + at
}

// OpenBurst is the burst that ends entries, drawn live until it settles.
func (r Renderer) OpenBurst(entries []Entry, flags DisplayFlags) []string {
	burst := TrailingBurst(entries, flags)
	if len(burst) == 0 {
		return nil
	}
	return r.BurstBlock(entries[:len(entries)-len(burst)], burst, flags)
}

func FormatRate(tokensPerSecond float64) string {
	return fmt.Sprintf("%.1f tok/s", tokensPerSecond)
}

// formatCount is a token count in whole thousands: "34k", "1.2m".
func formatCount(val int) string {
	switch {
	case val >= 999_500:
		return fmt.Sprintf("%.1fm", float64(val)/1_000_000.0)
	case val >= 1_000:
		return fmt.Sprintf("%dk", (val+500)/1_000)
	default:
		return strconv.Itoa(val)
	}
}

// NewRenderer initializes the chat's reusable code highlight cache.
func NewRenderer(workspace string) Renderer {
	return Renderer{workspace: workspace, highlights: &highlightCache{}}
}

// Geometry is the renderer configuration that affects cached rows.
type Geometry struct {
	workspace string
	width     int
}

func (r Renderer) Geometry() Geometry {
	return Geometry{workspace: r.workspace, width: r.bodyWidth}
}

func (r Renderer) FitTextWidth(available int) int {
	return max(1, min(r.bodyWidth, available)-r.RailWidth())
}

// RowBody is a transcript row's plain text after its rail.
func (r Renderer) RowBody(row string) string {
	plain := ansi.Strip(row)
	return ansi.Cut(plain, r.RailWidth(), ansi.StringWidth(plain))
}

// Started is the sessions drawn among the entries.
func (r Renderer) Started() started.List { return r.started }

// ShowStarted draws sessions among the entries. It reports whether a row came,
// went or moved, so that settled rows have to be laid out again.
func (r Renderer) ShowStarted(sessions []daemon.StartedSession) (Renderer, bool) {
	next := r.started.Update(sessions)
	moved := !r.started.SamePlaces(next)
	r.started = next
	return r, moved
}

// linked is an entry's text with the links to sessions in a reply written as
// they stand now.
func (r Renderer) linked(entry Entry) string {
	if entry.Kind != EntryAssistant {
		return entry.Text
	}
	return r.started.Link(entry.Text)
}

// SelectStarted puts the keyboard on the row of session id, or on none for "".
func (r Renderer) SelectStarted(id string) Renderer {
	r.started = r.started.Select(id)
	return r
}

// TickStarted moves the rows of working sessions on by one frame.
func (r Renderer) TickStarted() Renderer {
	r.started = r.started.Tick()
	return r
}

// startedEntry stands for the rows of the sessions started after before and
// ahead of until. It is drawn like any entry and never kept in the history.
// With older entries still to load, sessions from before the first one held are
// left out, since their place is not loaded.
func (r Renderer) startedEntry(before []Entry, until int64, older bool, flags DisplayFlags) (Entry, bool) {
	if r.started.Empty() || until <= 0 {
		return Entry{}, false
	}
	from, placed := int64(0), false
	for _, entry := range slices.Backward(before) {
		if !Compact(entry, flags) && entry.Timestamp > 0 {
			from, placed = entry.Timestamp, true
			break
		}
	}
	if !placed && older {
		return Entry{}, false
	}
	found := r.started.Between(from, until)
	if len(found) == 0 {
		return Entry{}, false
	}
	return Entry{Kind: EntryStarted, started: found}, true
}

const untilNow = int64(1<<63 - 1)

// TrailingStarted is entries followed by the sessions started since the last
// of them, with those sessions' rows.
func (r Renderer) TrailingStarted(entries []Entry, older bool, flags DisplayFlags) ([]Entry, []string) {
	entry, ok := r.startedEntry(entries, untilNow, older, flags)
	if !ok {
		return entries, nil
	}
	rows, _ := r.Block(entries, entry, flags)
	return append(slices.Clip(entries), entry), rows
}

func (r Renderer) renderStarted(entry Entry, width int) []string {
	rows := make([]string, 0, len(entry.started))
	for _, session := range entry.started {
		rows = append(rows, r.startedRow(session, width))
	}
	return rows
}

func (r Renderer) startedRow(session daemon.StartedSession, width int) string {
	return MarkChrome + RowAction{VerbSession, session.ID}.mark() + r.started.Row(session, width)
}

const startedMark = "\x1b_albedo:" + VerbSession + ":"

// RedrawStarted is row drawn again as its session now stands, when it is the
// row of a started session. The row keeps its place: a session is always one row.
func (r Renderer) RedrawStarted(row string) (string, bool) {
	if !strings.Contains(row, startedMark) {
		return row, false
	}
	act, ok := ActionOf(row)
	if !ok || act.Verb != VerbSession {
		return row, false
	}
	session, ok := r.started.Find(act.Key)
	if !ok {
		return row, false
	}
	return r.Rail(LaneBusy) + r.startedRow(session, r.TextWidth()), true
}
