package tui

import (
	"cmp"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	modelpicker "albedo/cli/internal/tui/screens/pickers/model"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/terminalclient"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/terminalclient/widgets"
	"albedo/cli/internal/terminalui"
	"albedo/cli/internal/tui/chat/transcript"
)

func (m *ChatModel) promptLines() int {
	lineCount := m.TextArea.LineCount()
	if lineCount <= 1 {
		return max(1, m.TextArea.LineInfo().Height)
	}
	cp := m.TextArea
	for cp.Line() > 0 {
		cp.CursorUp()
	}
	total := 0
	for line := range lineCount {
		total += cp.LineInfo().Height
		if line < lineCount-1 {
			curr := cp.Line()
			for cp.Line() == curr {
				beforeRow := cp.LineInfo().RowOffset
				cp.CursorDown()
				if cp.Line() == curr && cp.LineInfo().RowOffset == beforeRow {
					break
				}
			}
		}
	}
	return max(1, total)
}

func (m *ChatModel) maxPromptHeight() int {
	if m.Height > 0 {
		return max(1, min(6, (m.Height-8)/2))
	}
	return 6
}

func (m *ChatModel) promptHeight() int {
	return min(m.promptLines(), m.maxPromptHeight())
}

// chatLayout measures the rows shared by the transcript, editor and its menu.
type chatLayout struct {
	transcriptTop, transcriptHeight  int
	editorTop, editorHeight, menuTop int
	inputRows                        int
}

func (m *ChatModel) chatLayout() chatLayout {
	l := chatLayout{transcriptTop: 2 + m.noticeChromeRows()}
	extras := 0
	switch {
	case len(m.effortOptions) != 0:
		l.inputRows = 4 + m.effortVisibleRows()
	case len(m.tierOptions) != 0:
		l.inputRows = 3 + m.tierVisibleRows()
	case m.questions.Focused():
		l.inputRows = len(m.questions.DockRows(m.chatWidth(), m.Height))
	default:
		width := m.chatWidth()
		extras = m.chipHeight() + len(m.questions.StowedRows(width)) + len(m.localPrompt.Rows(width)) + len(m.movedRows(width)) + len(m.editRows(width))
		l.editorHeight = m.promptHeight()
		menu := min(4, len(m.CommandMenu.Matches(m.TextArea.Value(), m.composerCursor())))
		l.inputRows = extras + l.editorHeight + menu
	}
	// Status and top rule precede the editor; bottom rule and footer follow.
	l.transcriptHeight = max(1, m.Height-l.transcriptTop-4-l.inputRows)
	l.editorTop = l.transcriptTop + l.transcriptHeight + 2 + extras
	l.menuTop = l.editorTop + l.editorHeight
	return l
}

// chipHeight is the rows the attachment strip takes above the composer.
func (m *ChatModel) chipHeight() int {
	if len(m.chips()) == 0 {
		return 0
	}
	return chipRows
}

// pane is the transcript's window: its size and the rows it shows. The rows
// arrive wrapped to the width, so drawing it only joins them.
type pane struct {
	rows          []string
	width, height int
}

func (p *pane) Width() int      { return p.width }
func (p *pane) Height() int     { return p.height }
func (p *pane) SetWidth(w int)  { p.width = w }
func (p *pane) SetHeight(h int) { p.height = h }

// lines is exactly height rows: the shown ones, then blank ones.
func (p *pane) lines() []string {
	lines := make([]string, p.height)
	copy(lines, p.rows)
	return lines
}

// View is the pane as one string, as tests and a sidebar join read it.
func (p *pane) View() string {
	return strings.Join(p.lines(), "\n")
}

func (m *ChatModel) syncLayout() {
	m.TextArea.SetHeight(m.maxPromptHeight())
	m.Viewport.SetHeight(m.chatLayout().transcriptHeight)
	m.refreshViewportContent()
}

func (m *ChatModel) SetSize(width, height int) {
	if m == nil || m.History == nil {
		return
	}
	m.Width, m.Height = max(1, width), max(1, height)

	available := m.chatWidth()
	transcriptWidth := available
	m.layoutSidebar = m.sidebarWidth()
	if m.layoutSidebar > 0 {
		transcriptWidth -= m.layoutSidebar + 2
	}

	m.Viewport.SetWidth(transcriptWidth)
	m.TextArea.SetWidth(available)
	m.TextArea.SetHeight(m.maxPromptHeight())
	m.Viewport.SetHeight(m.chatLayout().transcriptHeight)

	// settled rows are rendered at the body width alone, so only a new body
	// width renders them again
	renderer, changed := m.Renderer.FitBody(transcriptWidth)
	m.Renderer = renderer
	if changed {
		m.rebuildSettledLines()
	}
	m.refreshViewportContent()
}

func formatUsage(u *daemon.Usage) string {
	if u == nil {
		return "—"
	}
	total := int64(0)
	if u.TotalTokens != nil {
		total = *u.TotalTokens
	}
	rate := ""
	if u.TokensPerSecond != nil && *u.TokensPerSecond > 0 {
		rate = " · " + transcript.FormatRate(*u.TokensPerSecond)
	}
	return formatTokens(int(total)) + " tokens" + rate
}

func formatTokens(val int) string {
	switch {
	case val >= 1_000_000:
		return fmt.Sprintf("%.1fm", float64(val)/1_000_000.0)
	case val >= 1_000:
		return fmt.Sprintf("%.1fk", float64(val)/1_000.0)
	default:
		return strconv.Itoa(val)
	}
}

func (m *ChatModel) chatWidth() int { return max(1, m.Width) }

// sidebarWidth is 0 without glances or room for them. The transcript keeps at
// least 72 columns beside a sidebar of 28 to 32.
func (m *ChatModel) sidebarWidth() int {
	room := m.chatWidth() - 72 - 2
	if room < 28 || len(m.activeGlances()) == 0 {
		return 0
	}
	return min(32, room)
}

// actionLabel is the action row for a call, live from its progress and then
// from its result, so the row holds the last action until the next begins.
func actionLabel(progress *daemon.ToolProgress, result *transcript.Entry) string {
	switch {
	case result != nil:
		head, tail := result.ToolRowParts(transcript.ToolFailed(*result), "")
		return head + tail
	case progress.Phase == "generating":
		return "generating " + progress.Name
	case progress.Name == "python":
		if title := chrome.Text(progress.Title); title != "" {
			return "running " + title
		}
		if line := pythonSourceLine(progress.Preview); line != "" {
			return "running " + line
		}
	}
	return "running " + progress.Name
}

// pythonSourceLine returns the first useful source line from a cell preview.
func pythonSourceLine(preview *daemon.ToolCodePreview) string {
	if preview == nil {
		return ""
	}
	return chrome.FirstLine(preview.Text)
}

// renderProgress holds the last tool action in one row; a call still being
// generated also shows the newest end of its code.
func (m *ChatModel) renderProgress() string {
	width := m.Renderer.TextWidth()
	row := transcript.OneLine(m.toolLabel())
	if progress := m.latestProgress(); progress != nil && progress.Phase == "generating" {
		if title := chrome.Text(progress.Title); title != "" {
			row += " · " + transcript.OneLine(title)
		} else if progress.Preview != nil {
			if text := transcript.OneLine(progress.Preview.Text); text != "" {
				row += " · "
				if room := width - ansi.StringWidth(row); room >= 12 && ansi.StringWidth(text) > room {
					text = ansi.TruncateLeft(text, ansi.StringWidth(text)-room+1, "…")
				}
				row += text
			}
		}
	}
	return transcript.MarkChrome + chrome.DefaultStyles.Faint.Render(ansi.Truncate(row, width, "…"))
}

// renderThought follows the newest line while the thought streams.
func (m *ChatModel) renderThought() string {
	header := cmp.Or(m.transcript.ThoughtSummary(), "thinking")
	width := m.Renderer.TextWidth()
	return transcript.MarkChrome + chrome.DefaultStyles.Faint.Render(ansi.Truncate(header+"…", width, "…"))
}

func (m *ChatModel) statusLine() string {
	if line, handled := m.priorityStatusLine(); handled {
		return line
	}
	if line := m.kernelStatusLine(); line != "" {
		return line
	}
	if m.isSending || m.pendingSendCount() > 0 && !m.Status.Running {
		return "preparing"
	}
	if progress := m.latestProgress(); progress != nil {
		if progress.Phase == "generating" {
			return "generating call"
		}
		// the action row above already names what runs
		return "running"
	}
	return m.idleOrRunningStatusLine()
}

func (m *ChatModel) priorityStatusLine() (string, bool) {
	switch {
	case m.moveStatus != "":
		return m.moveStatus, true
	case m.TurnFailed || m.Notices.HasError():
		return "reply failed", true
	case m.Stopping:
		return "stopping…", true
	case m.Status.Running && m.Status.Phase != nil && *m.Status.Phase == daemon.PhaseCompacting:
		return m.compactionStatusLine(), true
	case m.Stopped:
		// an idle session says nothing unless verbose: the transcript already
		// ends in the turn's signoff.
		if m.Flags.Tools {
			return "stopped", true
		}
		return "", true
	}
	return "", false
}

func (m *ChatModel) kernelStatusLine() string {
	if host := m.reaching(); host != "" {
		return chrome.ReachingText(host, m.Status.KernelStep)
	}
	// the port owner gave up and forgot the kernel, so nothing reattaches
	if host, _ := daemon.SplitLocation(m.Workspace); host != "" && m.Status.KernelLink == "lost" {
		return "kernel on " + cmp.Or(m.Host, host) + " lost · the next turn starts a fresh one"
	}
	return ""
}

func (m *ChatModel) idleOrRunningStatusLine() string {
	if m.Status.Running && !m.Status.Idle {
		return m.runningStatusLine()
	}
	if m.connecting() {
		return "connecting…"
	}
	if label := m.backgroundJobsStatusLine(); label != "" {
		return label
	}
	if m.Flags.Tools {
		return "ready"
	}
	return ""
}

func (m *ChatModel) runningStatusLine() string {
	if m.transcript.Replying() {
		return "responding"
	}
	if m.Status.Phase != nil {
		switch *m.Status.Phase {
		case daemon.PhaseTool:
			return "running tool"
		case daemon.PhaseCompacting:
			return "compacting context"
		case daemon.PhasePreparing:
			return "preparing"
		case daemon.PhaseResting, daemon.PhaseInterrupted, daemon.PhaseReasoning, daemon.PhaseModel, daemon.PhaseIdle:
		}
	}
	return "thinking"
}

func (m *ChatModel) backgroundJobsStatusLine() string {
	count := m.backgroundJobCount()
	if count <= 0 {
		return ""
	}
	label := "1 background job running"
	if count > 1 {
		label = fmt.Sprintf("%d background jobs running", count)
	}
	if commands := m.agedJobCommands(); len(commands) > 0 {
		label += ": " + strings.Join(commands, ", ")
	}
	return label
}

// Phase is optional display metadata, not evidence of an unanswered status.
func (m *ChatModel) connecting() bool {
	return m.Status.Phase == nil && !m.Status.Running && !m.Status.Idle
}

func (m *ChatModel) compactionStatusLine() string {
	progress := m.Status.Compaction
	if progress == nil {
		return "compacting context"
	}
	label, shortStage := compactionStageLabels(progress)
	if count := compactionCountLabel(progress.Stage, progress.Completed, progress.Total); count != "" {
		if m.Width > 0 && m.Width <= 80 {
			label = shortStage
		}
		label += " " + count
	}
	if (progress.Asking == nil || !*progress.Asking) && progress.Active != nil && *progress.Active > 0 {
		label += fmt.Sprintf(" · %d active", *progress.Active)
	}
	if started, err := time.Parse(time.RFC3339, progress.StartedAt); err == nil {
		if elapsed := m.statusTime().Sub(started).Milliseconds(); elapsed >= 0 {
			label += " · " + transcript.FormatElapsed(elapsed)
		}
	}
	title := "compacting"
	if progress.Strategy != "" {
		title += " · " + progress.Strategy
	}
	return title + " · " + label
}

func compactionStageLabels(progress *protocol.CompactionProgress) (longLabel, shortLabel string) {
	switch progress.Stage {
	case "preparing":
		return "preparing history", "preparing"
	case "pre_compact_hook":
		return compactionHookLabels("pre-compaction hook", progress)
	case "post_compact_hook":
		return compactionHookLabels("post-compaction hook", progress)
	case "summarizing":
		return "summarizing chunks", "summarizing"
	case "merging":
		return "combining summaries", "combining"
	case "notes":
		return "rewriting notes", "notes"
	default:
		return "compacting history", "history"
	}
}

// compactionHookLabels names the hook running, when the daemon says which,
// and says when it is asking the model.
func compactionHookLabels(phase string, progress *protocol.CompactionProgress) (longLabel, shortLabel string) {
	if progress.Hook == nil || *progress.Hook == "" {
		return "running " + phase + "s", phase + "s"
	}
	name := *progress.Hook
	if progress.Asking != nil && *progress.Asking {
		return phase + " " + name + ": asking model", "asking model · " + name
	}
	return "running " + phase + " " + name, phase + " " + name
}

func compactionCountLabel(stage string, completed int64, total *int64) string {
	if total != nil && (stage == "summarizing" || *total > 1) {
		return fmt.Sprintf("%d/%d", completed, *total)
	}
	if completed > 0 {
		return fmt.Sprintf("%d completed", completed)
	}
	return ""
}

// phaseMood is the face class for the phase statusLine names.
func (m *ChatModel) phaseMood() transcript.Mood {
	switch {
	case m.Stopping:
		return transcript.MoodStopping
	case m.reaching() != "":
		return transcript.MoodConnecting
	case m.isSending || m.pendingSendCount() > 0 && !m.Status.Running:
		return transcript.MoodPreparing
	case m.latestProgress() != nil || m.Status.Idle && m.backgroundJobCount() > 0:
		return transcript.MoodWorking
	case m.transcript.Replying():
		return transcript.MoodResponding
	case m.Status.Phase != nil:
		switch *m.Status.Phase {
		case daemon.PhaseTool:
			return transcript.MoodWorking
		case daemon.PhaseCompacting:
			return transcript.MoodCompacting
		case daemon.PhasePreparing:
			return transcript.MoodPreparing
		case daemon.PhaseResting, daemon.PhaseInterrupted, daemon.PhaseReasoning, daemon.PhaseModel, daemon.PhaseIdle:
		}
	}
	return transcript.MoodThinking
}

// header fits the workspace and the model on one rule without cutting either
// short, shedding the least useful parts first: the middle of the path, the
// brand, the glance counts from the last, then the path down to its name,
// which alone may squeeze the rule to one cell.
func (m *ChatModel) header(width int) string {
	host, workspace := daemon.SplitLocation(cmp.Or(m.Workspace, "chat"))
	// a remote workspace's host stays whole in every layout
	lead := ""
	if host == "" {
		workspace = chrome.HomePath(workspace)
	} else {
		host = cmp.Or(m.Host, host)
		lead = chrome.Icon.HostConnected + " " + host + ":"
		workspace = chrome.ScpRelative(chrome.UnderHome(workspace, m.hostHome))
	}
	model := m.displayModelName()
	names := currentModelNameStyle()
	if m.CyberAccess == "daybreak_blue" {
		model += " · Daybreak Blue"
	}
	if m.Tier != "" {
		model += names.LevelJoin() + m.Tier
	}
	modelDefault, profile := "", ""
	if m.modelNameID == m.Model && m.modelNameProfile == m.Provider {
		modelDefault, profile = m.effortDefault, m.effortProfile
	}
	if m.Effort != "" {
		model += names.LevelJoin() + names.ReasoningValue(m.Effort, modelDefault, profile)
	}
	model += m.pendingLabel(names, modelDefault, profile)
	if m.Fast {
		model += "  ϟ"
	}
	counts := m.glanceCounts()
	folds := chrome.PathFolds(workspace)
	type layout struct {
		place  string
		counts int
		rule   int
		brand  bool
	}
	var layouts []layout
	for _, place := range folds {
		layouts = append(layouts, layout{brand: true, place: place, counts: len(counts), rule: 3})
	}
	for n := len(counts); n >= 0; n-- {
		layouts = append(layouts, layout{brand: false, place: folds[len(folds)-1], counts: n, rule: 3})
	}
	layouts = append(layouts, layout{brand: false, place: filepath.Base(workspace), counts: 0, rule: 1})
	for _, l := range layouts {
		right := strings.Join(append(counts[:l.counts:l.counts], model), "  ")
		left := lead + l.place
		if l.brand {
			left = chrome.Icon.Brand + " " + m.AgentName + " on " + left
		}
		if lipgloss.Width(left)+lipgloss.Width(right)+l.rule+2 > width {
			continue
		}
		place := chrome.DefaultStyles.Muted.Render(l.place)
		if host != "" {
			place = m.hostSegment(host) + chrome.DefaultStyles.Muted.Render(":"+l.place)
		}
		if l.brand {
			return chrome.TitleRule(width, chrome.Brand(m.AgentName)+chrome.DefaultStyles.Faint.Render(" on ")+place, chrome.DefaultStyles.Faint.Render(right))
		}
		return chrome.TitleRule(width, place, chrome.DefaultStyles.Faint.Render(right))
	}
	return chrome.DefaultStyles.Faint.Render(ansi.Truncate(model, width, "…"))
}

// pendingLabel follows the model with what the next request changes.
func (m *ChatModel) pendingLabel(names modelpicker.NameStyle, modelDefault, profile string) string {
	if m.Pending == nil {
		return ""
	}
	var parts []string
	if m.Pending.Model != nil {
		parts = append(parts, m.Pending.Model.Model)
		modelDefault, profile = "", ""
	}
	if m.Pending.Tier != nil {
		parts = append(parts, daemon.PendingValue(*m.Pending.Tier))
	}
	if m.Pending.Effort != nil {
		parts = append(parts, names.ReasoningValue(daemon.PendingValue(*m.Pending.Effort), modelDefault, profile))
	}
	return " → " + strings.Join(parts, names.LevelJoin())
}

// hostSegment is the header's host in its own color once the kernel there is
// attached: faint while it boots, reattaches or is busy since a restart, the
// error color once lost.
func (m *ChatModel) hostSegment(host string) string {
	switch m.Status.KernelLink {
	case "booting", "reattaching", "busy":
		return chrome.DefaultStyles.Faint.Render(chrome.Icon.HostConnecting + " " + host)
	case "lost":
		return chrome.DefaultStyles.Error.Render(chrome.Icon.HostLost + " " + host)
	}
	return chrome.HostStyle(host).Render(chrome.Icon.HostConnected + " " + host)
}

// reaching is the remote host a booting or reattaching kernel is on.
func (m *ChatModel) reaching() string {
	host, _ := daemon.SplitLocation(m.Workspace)
	if link := m.Status.KernelLink; host == "" || link != "booting" && link != "reattaching" {
		return ""
	}
	return cmp.Or(m.Host, host)
}

// View draws the chat. The expensive pieces of the frame — the transcript body
// with its glance column, and the input block — are built once per change and
// reused, and a frame nothing changed in returns the string the last one
// returned, so Bubble Tea's own comparison can skip parsing and painting it.
func (m *ChatModel) View() string { return m.ViewWithFooter(chrome.FooterLine) }

func (m *ChatModel) ViewWithFooter(render chrome.FooterRenderer) string {
	if m.frame == nil {
		m.frame = &frameCache{}
	}
	width := m.chatWidth()
	page := terminalui.Conversation{
		Heading:  m.header(width),
		Notices:  m.noticeRows(width),
		Messages: m.body(),
		Rule:     chrome.DefaultStyles.Decor.Render(strings.Repeat("─", width)),
		Status:   m.renderStatusBar(width),
		Footer:   m.footerLine(render),
	}
	m.populatePageInput(&page, width)
	m.frame.content = m.frame.transcript.Render(page, stripPrivateMarks)
	if m.terms != nil {
		return widgets.Overlay(m.frame.content, m.terms.View(m.Width, m.Height), m.Width, m.Height)
	}
	if m.btw.open {
		return widgets.Overlay(m.frame.content, m.btwPanelView(m.Width, m.Height), m.Width, m.Height)
	}
	return m.frame.content
}

func (m *ChatModel) renderStatusBar(width int) string {
	// one row: a job's command may span lines, or run past the width
	status := ansi.Truncate(transcript.OneLine(m.statusLine()), width, "…")
	// the face trails the text, so its frames never move anything
	if m.animating() && !m.TurnFailed && !m.Notices.HasError() {
		face := m.statusFace()
		face = ansi.Truncate(face, width, "…")
		status = ansi.Truncate(status, max(0, width-ansi.StringWidth(face)-1), "…")
		if status != "" {
			status = chrome.DefaultStyles.Faint.Render(status) + " "
		}
		status += chrome.DefaultStyles.Agent.Render(face)
	}
	if !m.Follow {
		status = fmt.Sprintf("history · %d rows below · pgdn", max(0, m.scrollLimit-m.scrollOffset))
	}
	if m.CopyStatus != "" {
		status = m.CopyStatus
	}
	statusStyle := chrome.DefaultStyles.Faint
	if m.TurnFailed || m.Notices.HasError() {
		statusStyle = chrome.DefaultStyles.Error
	}
	return statusStyle.Render(status)
}

func (m *ChatModel) statusFace() string {
	if host := m.reaching(); host != "" {
		return chrome.ConnectingFace(host, m.ProgressFrame) // the picker's face for this host
	}
	face := m.phaseMood().Frame(m.moodSeed, m.ProgressFrame, m.Fast)
	if elapsed, ok := m.transcript.TurnElapsed(m.progressAt); ok && m.Status.Running && m.Status.Compaction == nil {
		return transcript.FormatElapsed(elapsed) + " " + face
	}
	return face
}

func (m *ChatModel) populatePageInput(page *terminalui.Conversation, width int) {
	switch {
	case len(m.effortOptions) > 0:
		page.Input = []string{
			"",
			chrome.DefaultStyles.Bold.Render(ansi.Truncate("reasoning · "+currentModelNameStyle().ReasoningValue(m.selectedEffort(), m.effortDefault, m.effortProfile), width, "")),
			chrome.DefaultStyles.Faint.Render(ansi.Truncate(m.effortSelectorDescription(), width, "…")),
			m.effortSelectorView(),
			chrome.DefaultStyles.Faint.Render(ansi.Truncate(m.effortSelectorHint(), width, "")),
		}
	case len(m.tierOptions) > 0:
		page.Input = []string{
			"",
			chrome.DefaultStyles.Bold.Render(ansi.Truncate("tier · "+m.selectedTierLabel(), width, "")),
			m.tierSelectorView(),
			chrome.DefaultStyles.Faint.Render(ansi.Truncate(m.tierSelectorHint(), width, "")),
		}
	case m.questions.Focused():
		page.Input = m.questions.DockRows(width, m.Height)
	default:
		page.Accessories = append(page.Accessories, m.chipStrip(width)...)
		page.Accessories = append(page.Accessories, m.questions.StowedRows(width)...)
		page.Accessories = append(page.Accessories, m.localPrompt.Rows(width)...)
		page.Accessories = append(page.Accessories, m.movedRows(width)...)
		page.Input = append(page.Input, m.editRows(width)...)
		page.Input = append(page.Input, m.composer()...)
		if menu := m.CommandMenu.View(m.TextArea.Value(), m.composerCursor(), width); menu != "" {
			page.Input = append(page.Input, strings.Split(strings.TrimSuffix(menu, "\n"), "\n")...)
		}
	}
}

// noticeRows are the notices wrapped to the width, never cut: a notice may
// hold a command to paste, such as /link add with a path. A blank row follows
// them. The layout counts these rows (noticeChromeRows).
func (m *ChatModel) noticeRows(width int) []string {
	width = max(1, width)
	var rows []string
	wrap := func(text string) []string {
		return strings.Split(ansi.Hardwrap(ansi.Wrap(text, width, ""), width, true), "\n")
	}
	if reason := m.Status.BlockingReason; reason != "" {
		for _, line := range wrap("can't start a turn · " + transcript.OneLine(reason)) {
			rows = append(rows, chrome.DefaultStyles.Warning.Render(line))
		}
	}
	for _, n := range m.Notices {
		text := chrome.DefaultStyles.Faint.Render(n.Message)
		if n.Error {
			text = m.Renderer.ErrorRow(n.Message)
		}
		rows = append(rows, wrap(text)...)
	}
	if len(rows) == 0 {
		return nil
	}
	return append(rows, "")
}

func (m *ChatModel) noticeChromeRows() int {
	return len(m.noticeRows(m.chatWidth()))
}

// frameCache holds the pieces of a frame whose rendering costs more than
// building the frame around them, each named by every input that shapes it.
// Those inputs are compared by value rather than hashed: a stale screen is
// worse than the microseconds a comparison costs. Everything else in a frame
// (header, status, chips, footer) is cheap enough to build every time, and
// building it means it cannot go stale.
type frameCache struct {
	sidebar  sidebarBlock
	body     []string
	composer []string

	transcript terminalui.TranscriptFrame
	content    string

	sidebarKey  sidebarKey
	bodyKey     bodyKey
	composerKey composerKey

	sidebarReady, bodyReady, composerReady bool
}

// sidebarBlock is the glance column: the rows it draws, the glances that did
// not fit the height, and the column as padded for the frame.
type sidebarBlock struct {
	rows    []string
	omitted []PageGlance
	column  []string
}

// forgetComposer drops the cached input block: the textarea's own state moved,
// in a way its value and caret may not show (a selection, the virtual cursor).
func (c *frameCache) forgetComposer() {
	if c != nil {
		c.composerReady = false
	}
}

// sidebarKey names what the glance column is built from. The glances are kept
// as a copy of the fields the column draws: the model's own slice can be
// mutated in place (a job's tone, a row's text), and a key that aliased it
// would compare the change with itself.
type sidebarKey struct {
	glances []PageGlance
	jobs    []PageRow
	width   int
	height  int
}

// same compares a stored key with what the model would build one from now.
func (k sidebarKey) same(glances []PageGlance, jobs []PageRow, width, height int) bool {
	return k.width == width && k.height == height &&
		sameGlances(k.glances, glances) && samePageRows(k.jobs, jobs)
}

// glanceKey copies the glance list down to what the sidebar draws from it.
func glanceKey(glances []PageGlance) []PageGlance {
	key := make([]PageGlance, len(glances))
	for i, g := range glances {
		key[i] = PageGlance{Title: g.Title, Rows: make([]PageRow, len(g.Rows))}
		for j, row := range g.Rows {
			key[i].Rows[j] = PageRow{ID: row.ID, Text: row.Text, Tone: row.Tone}
		}
	}
	return key
}

// bodyKey names what the transcript body is built from: the pane's rows and
// width, and the glance column beside them.
type bodyKey struct {
	rows    []string
	sidebar []string
	width   int
	height  int
}

func (k bodyKey) same(o bodyKey) bool {
	return k.width == o.width && k.height == o.height &&
		slices.Equal(k.rows, o.rows) && slices.Equal(k.sidebar, o.sidebar)
}

// composerKey names what the input block is drawn from. The textarea and frame
// heights stand in for the prompt height, which walks every line.
type composerKey struct {
	value       string
	placeholder string
	line, col   int
	width       int
	textarea    int
	frame       int
	focused     bool
}

func (k composerKey) same(o composerKey) bool { return k == o }

// sameGlances compares two glance lists by what the sidebar draws from them.
func sameGlances(a, b []PageGlance) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Title != b[i].Title || !samePageRows(a[i].Rows, b[i].Rows) {
			return false
		}
	}
	return true
}

// samePageRows compares sidebar rows by the fields a row is drawn from.
func samePageRows(a, b []PageRow) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Text != b[i].Text || a[i].Tone != b[i].Tone {
			return false
		}
	}
	return true
}

// sidebar is the glance column, rendered again only when what it draws from
// changed: a status poll replaces the glances wholesale, and a frame that only
// moved a row must not re-render the column.
func (c *frameCache) glances(m *ChatModel) sidebarBlock {
	width, height := m.sidebarWidth(), m.Viewport.Height()
	jobs := m.ownSidebarRows()
	if c.sidebarReady && c.sidebarKey.same(m.Glances, jobs, width, height) {
		return c.sidebar
	}
	var block sidebarBlock
	block.rows, block.omitted = m.buildSidebar()
	block.column = strings.Split(lipgloss.NewStyle().Width(width).Render(strings.Join(block.rows, "\n")), "\n")
	// the key keeps its own copy: the model's glances can change in place, and
	// a key that aliased them would compare a change with itself
	c.sidebarKey = sidebarKey{glances: glanceKey(m.Glances), jobs: jobs, width: width, height: height}
	c.sidebar, c.sidebarReady = block, true
	return block
}

// sidebarColumn is the glance column as the frame draws it: each row padded to
// the sidebar's width, or nothing without one.
func (m *ChatModel) sidebarColumn() []string {
	if m.drawnSidebar() <= 0 {
		return nil
	}
	if m.frame != nil {
		return m.frame.glances(m).column
	}
	rows, _ := m.buildSidebar()
	return strings.Split(lipgloss.NewStyle().Width(m.sidebarWidth()).Render(strings.Join(rows, "\n")), "\n")
}

// body is the transcript as the frame draws it: the viewport's rows, padded to
// the pane's width and joined with the glance column.
// recentWorkCommand is the built-in skill an empty chat offers.
const recentWorkCommand = "/recent-work"

func (m *ChatModel) emptyChat() bool {
	return m.History.Len() == 0 && len(m.pendingUsers) == 0 && !m.transcript.HasLiveText() && m.toolLabel() == ""
}

// offersRecentWork reports a chat with nothing in it yet whose session has the
// recent work skill.
func (m *ChatModel) offersRecentWork() bool {
	if !m.emptyChat() || !m.waitingForInput() || len(m.openingPreview) > 0 || m.moved != nil || m.movePending != nil || m.localPrompt.Pending() {
		return false
	}
	_, ok := m.CommandMenu.InputCommand(recentWorkCommand)
	return ok
}

func (m *ChatModel) body() []string {
	shown := m.Viewport
	if m.emptyChat() {
		textWidth := m.Renderer.FitTextWidth(m.Viewport.Width())
		if len(m.openingPreview) > 0 {
			rows := transcript.PreviewRows(m.openingPreview, m.Renderer, m.Flags)
			shown.rows = rows[max(0, len(rows)-shown.Height()):]
		} else {
			shown.rows = nil
			for _, line := range transcript.WrapOrChunkLine("What would you like to work on?", textWidth) {
				shown.rows = append(shown.rows, m.Renderer.Rail(transcript.LaneNone)+chrome.DefaultStyles.Faint.Render(line))
			}
			if m.offersRecentWork() {
				hint := chrome.KeyHints(chrome.Hint{Key: "tab", Does: "pick up recent work"})
				shown.rows = append(shown.rows, "", m.Renderer.Rail(transcript.LaneNone)+ansi.Truncate(hint, textWidth, "…"))
			}
		}
	}
	column := m.sidebarColumn()
	key := bodyKey{rows: shown.rows, sidebar: column, width: shown.width, height: shown.height}
	if m.dragAnchor == nil && m.frame != nil && m.frame.bodyReady && key.same(m.frame.bodyKey) {
		return m.frame.body
	}
	rows := joinBody(shown.lines(), column, shown.width, m.drawnSidebar())
	if m.dragAnchor != nil {
		// the selection is in transcript rows; the viewport shows from scrollOffset
		anchor, head := *m.dragAnchor, m.dragHead
		anchor.Row, head.Row = anchor.Row-m.scrollOffset, head.Row-m.scrollOffset
		return transcript.HighlightSelection(rows, transcript.Selection{Anchor: anchor, Head: head, Gutter: m.Renderer.RailWidth()})
	}
	if m.frame != nil {
		m.frame.bodyKey, m.frame.body, m.frame.bodyReady = key, rows, true
	}
	return rows
}

// joinBody pads each transcript row to the pane's width so the glance column
// holds its own, then appends it. This is what lipgloss.JoinHorizontal built by
// parsing both blocks back into styled lines and measuring every row again.
func joinBody(rows, column []string, width, sidebar int) []string {
	out := make([]string, len(rows))
	blank := ""
	if sidebar > 0 {
		blank = "  " + strings.Repeat(" ", sidebar)
	}
	for i, row := range rows {
		if sidebar <= 0 {
			out[i] = row
			continue
		}
		cell := blank
		if i < len(column) {
			cell = "  " + column[i]
		}
		out[i] = row + strings.Repeat(" ", max(0, width-ansi.StringWidth(row))) + cell
	}
	return out
}

// composer is the input block as rows, drawn again only when the textarea's
// state changed. Any message that reaches the textarea forgets it regardless;
// see updateComposer.
func (m *ChatModel) composer() []string {
	ta := m.TextArea
	value := ta.Value()
	placeholder := ""
	if m.waitingForInput() && value == "" {
		placeholder = "ctrl+g editor"
	}
	key := composerKey{value: value, placeholder: placeholder, line: ta.Line(), col: ta.Column(), width: ta.Width(), textarea: ta.Height(), frame: m.Height, focused: ta.Focused()}
	if m.frame != nil && m.frame.composerReady && key.same(m.frame.composerKey) {
		return m.frame.composer
	}
	ta.Placeholder = placeholder
	lines := strings.Split(ta.View(), "\n")
	if height := m.promptHeight(); height < len(lines) {
		lines = lines[:height]
	}
	if m.frame != nil {
		m.frame.composerKey, m.frame.composer, m.frame.composerReady = key, lines, true
	}
	return lines
}

// waitingForInput reports an opened session with no turn in flight, so an
// empty composer reads as the agent's cue rather than a stalled turn.
func (m *ChatModel) waitingForInput() bool {
	return !m.connecting() && !m.animating()
}

func (m *ChatModel) termsOpen() bool { return m.terms != nil }

func (m *ChatModel) termsDialog(width, height int) ([]string, []chrome.Hint) {
	if m.terms == nil {
		return nil, nil
	}
	return m.terms.View(width, height), m.terms.Hints()
}

// jobGrace is how long a job runs before the interface calls it background
// work. Most model jobs finish inside it, so a job a cell starts and awaits
// never lights the background-job chrome at all; one that survives is real
// work and shows up as such.
const jobGrace = 3 * time.Second

func (m *ChatModel) statusTime() time.Time {
	if m.statusNow != nil {
		return m.statusNow()
	}
	return time.Now()
}

func (m *ChatModel) isAgedJob(job protocol.KernelJob) bool {
	return job.StartedAt <= 0 || m.statusTime().Sub(time.UnixMilli(job.StartedAt)) >= jobGrace
}

func isTopLevelJob(job protocol.KernelJob, jobs []protocol.KernelJob) bool {
	return job.ParentID == nil || !slices.ContainsFunc(jobs, func(j protocol.KernelJob) bool { return j.ID == *job.ParentID })
}

// startOrder is jobs oldest first. The daemon lists them by id, and job ids
// are random, so its order would reshuffle every row as jobs come and go.
func startOrder(jobs []protocol.KernelJob) []protocol.KernelJob {
	return slices.SortedStableFunc(slices.Values(jobs), func(a, b protocol.KernelJob) int {
		return cmp.Or(cmp.Compare(a.StartedAt, b.StartedAt), strings.Compare(a.ID, b.ID))
	})
}

func jobLabel(job protocol.KernelJob) string {
	if cmd := transcript.OneLine(job.Command); cmd != "" {
		return cmd
	}
	return "job " + job.ID
}

// agedJobs are the live jobs past their grace, oldest first: the work the
// sidebar and the idle status line call background. A job with no start time
// is settled.
func (m *ChatModel) agedJobs() []protocol.KernelJob {
	jobs := make([]protocol.KernelJob, 0, len(m.Status.RunningJobs))
	for _, job := range startOrder(m.Status.RunningJobs) {
		if m.isAgedJob(job) {
			jobs = append(jobs, job)
		}
	}
	return jobs
}

// backgroundJobCount is the background work the interface names: top-level
// aged jobs, plus live remote jobs the observation could only count.
func (m *ChatModel) backgroundJobCount() int64 {
	var count, allTop int64
	for _, job := range m.Status.RunningJobs {
		if isTopLevelJob(job, m.Status.RunningJobs) {
			allTop++
			if m.isAgedJob(job) {
				count++
			}
		}
	}
	if m.Status.KernelJobs != nil && *m.Status.KernelJobs > allTop {
		count += *m.Status.KernelJobs - allTop
	}
	return count
}

// jobRows is the background jobs past their grace, as the sidebar lists them.
func (m *ChatModel) jobRows() []PageRow {
	jobs := m.agedJobs()
	if len(jobs) == 0 {
		return nil
	}
	rows := make([]PageRow, 0, len(jobs))
	for _, root := range jobs {
		if isTopLevelJob(root, jobs) {
			rows = append(rows, PageRow{Text: jobLabel(root), Tone: ToneActive})
			for _, child := range jobs {
				if child.ParentID != nil && *child.ParentID == root.ID {
					rows = append(rows, PageRow{Text: "  └ " + jobLabel(child), Tone: ToneActive})
				}
			}
		}
	}
	return rows
}

// activeGlances lists the sidebar's sections in order, leaving out empty ones:
// the extensions' glances (active work), then background jobs past their grace.
func (m *ChatModel) activeGlances() []PageGlance {
	var glances []PageGlance
	for _, g := range m.Glances {
		if len(g.Rows) > 0 {
			glances = append(glances, g)
		}
	}
	if rows := m.jobRows(); len(rows) > 0 {
		glances = append(glances, PageGlance{Title: "background jobs", Rows: rows})
	}
	return m.suiteGlances(glances)
}

// glanceCounts counts each glance the sidebar leaves out: all of them without
// a sidebar, the ones that did not fit its height with one.
func (m *ChatModel) glanceCounts() []string {
	omitted := m.activeGlances()
	if m.sidebarWidth() > 0 {
		_, omitted = m.sidebarRows()
	}
	var counts []string
	for _, g := range omitted {
		counts = append(counts, fmt.Sprintf("%s %d", g.Title, m.glanceCount(g)))
	}
	// a stale kernel is swapped before the next turn unless a job keeps it
	if m.Status.KernelStale && m.backgroundJobCount() > 0 {
		counts = append([]string{"kernel older until jobs end"}, counts...)
	}
	return counts
}

// sidebarRows stacks the glances, a blank row apart and at most 12 rows each,
// within the viewport's height. A glance with no room for its title and one
// row is returned as omitted. The stack is cached on what it draws from; see
// frameCache.glances.
func (m *ChatModel) sidebarRows() ([]string, []PageGlance) {
	if m.frame != nil {
		block := m.frame.glances(m)
		return block.rows, block.omitted
	}
	return m.buildSidebar()
}

// buildSidebar stacks the sidebar's rows without consulting the frame cache.
func (m *ChatModel) buildSidebar() ([]string, []PageGlance) {
	var rows []string
	var omitted []PageGlance
	room := m.Viewport.Height()
	for _, g := range m.activeGlances() {
		gap := min(1, len(rows))
		limit := min(room-gap, 12)
		if limit < 2 {
			omitted = append(omitted, g)
			continue
		}
		section := m.glanceRows(g, limit)
		rows = append(rows, make([]string, gap)...)
		rows = append(rows, section...)
		room -= gap + len(section)
	}
	return rows, omitted
}

// glanceRows renders a glance's title and rows in at most limit rows, one
// line per row.
func (m *ChatModel) glanceRows(g PageGlance, limit int) []string {
	shown := min(limit-1, len(g.Rows))
	if len(g.Rows) > shown {
		shown = limit - 2
	}
	rows := []string{chrome.DefaultStyles.Faint.Render(fmt.Sprintf("%s · %d", g.Title, m.glanceCount(g)))}
	for _, item := range g.Rows[:shown] {
		mark, style := chrome.Icon.StatusOff, chrome.DefaultStyles.Faint
		switch item.Tone {
		case ToneActive:
			mark, style = chrome.Icon.StatusReady, chrome.DefaultStyles.Success
		case ToneWarning:
			mark, style = "!", chrome.DefaultStyles.Warning
		case ToneMuted:
			mark = chrome.Icon.StatusDone
		case TonePlain:
		}
		label := transcript.OneLine(item.Text)
		// a row whose id is its own text (a skill's name) needs no number
		if item.ID != "" && item.ID != item.Text {
			label = "#" + item.ID + " " + label
		}
		rows = append(rows, style.Render(mark)+" "+ansi.Truncate(label, max(1, m.sidebarWidth()-2), "…"))
	}
	if shown < len(g.Rows) {
		rows = append(rows, chrome.DefaultStyles.Faint.Render(fmt.Sprintf("+%d more", len(g.Rows)-shown)))
	}
	return rows
}

func (m *ChatModel) footerLine(render chrome.FooterRenderer) string {
	width := m.chatWidth()
	right, compact := m.contextStat()
	if width < 90 {
		right = compact
	}
	return render(width, m.keyHints(), right, false)
}

func (m *ChatModel) Keys(width int, render chrome.FooterRenderer) string {
	return render(width, m.keyHints(), "", false)
}

func (m *ChatModel) keyHints() []chrome.Hint {
	if m.terms != nil {
		return m.terms.Hints()
	}
	if m.btw.open {
		return m.btwKeyHints()
	}
	if matches := m.CommandMenu.Matches(m.TextArea.Value(), m.composerCursor()); len(matches) > 0 {
		action := "run"
		if !strings.HasPrefix(m.TextArea.Value(), "/") {
			action = "complete"
		}
		return []chrome.Hint{{Key: "enter", Does: action}, {Key: chrome.VerticalKeys, Does: "select"}, {Key: "tab", Does: "complete"}, {Key: "esc", Does: "close"}}
	}
	if m.editing != nil {
		return []chrome.Hint{{Key: "enter", Does: "save"}, {Key: "esc", Does: "cancel"}}
	}
	if len(m.effortOptions) > 0 {
		return []chrome.Hint{{Key: "enter", Does: "apply"}, {Key: chrome.VerticalKeys, Does: "select"}, {Key: "ctrl+x", Does: "inherit"}, {Key: "esc", Does: "cancel"}}
	}
	if len(m.tierOptions) > 0 {
		return []chrome.Hint{{Key: "enter", Does: "apply"}, {Key: chrome.VerticalKeys, Does: "select"}, {Key: "esc", Does: "cancel"}}
	}
	return m.defaultKeyHints()
}

func (m *ChatModel) btwKeyHints() []chrome.Hint {
	hints := []chrome.Hint{{Key: chrome.VerticalKeys, Does: "scroll"}, {Key: chrome.PageKeys, Does: "page"}}
	exit := "close"
	if exchange := m.btw.exchange; exchange != nil && exchange.Status == "answered" && !m.btw.continuing {
		hints = append(hints, chrome.Hint{Key: "enter", Does: "continue"})
	} else if exchange != nil && exchange.Status == "running" {
		exit = "cancel"
	}
	return append(hints, chrome.Hint{Key: "esc", Does: exit})
}

func (m *ChatModel) defaultKeyHints() []chrome.Hint {
	hints := []chrome.Hint{{Key: "enter", Does: "send"}, {Key: "/", Does: "commands"}, {Key: "left", Does: "sessions"}, {Key: chrome.ShiftVerticalKeys, Does: "your messages"}, {Key: chrome.PageKeys, Does: "scroll"}, {Key: chrome.BoundaryKeys, Does: "first/last"}, {Key: "ctrl+j", Does: "diffs"}, {Key: "ctrl+k", Does: "compaction"}, {Key: "ctrl+o", Does: "agents"}, {Key: "ctrl+n", Does: "new session"}, {Key: "ctrl+g", Does: "editor"}, {Key: "ctrl+v", Does: "paste image"}, {Key: "ctrl+c", Does: "quit"}}
	if m.TextArea.Value() != "" {
		hints[len(hints)-1].Does = "clear"
	}
	if slices.ContainsFunc(m.History.Entries(), func(entry transcript.Entry) bool { return entry.Kind == transcript.EntryShell }) {
		hints = append(hints, chrome.Hint{Key: "ctrl+shift+o", Does: "shell output"}, chrome.Hint{Key: "ctrl+shift+x", Does: "stop shell"})
	}
	if m.Renderer.Started().Selected() != "" {
		return []chrome.Hint{{Key: "enter", Does: "open"}, {Key: chrome.AltVerticalKeys, Does: "select"}, {Key: "esc", Does: "back"}}
	}
	if !m.Renderer.Started().Empty() {
		hints = append(hints, chrome.Hint{Key: chrome.AltVerticalKeys, Does: "started sessions"})
	}
	// Escape in INSERT returns to NORMAL; only NORMAL's stops the turn.
	if m.vim.normal && (m.Status.Running || len(m.pendingUsers) > 0) {
		hints = append(hints, chrome.Hint{Key: "esc", Does: "stop"})
	}
	return append(m.modeHints(), hints...)
}

// contextStat is how much of the prompt was read from cache, fading as the
// provider lets its cache go, and how full the context is: "392k/396k cached
// (38%)", with a shorter form for narrow footers. The share turns yellow near
// the window, where compaction starts. Both forms also show the total spend of
// the session. That total belongs to the session, so a measurement from
// another model, or no measurement, does not hide it.
func (m *ChatModel) contextStat() (full, short string) {
	usage := m.Usage
	// The suite's session estimate also prices calls whose provider reports no
	// cost, which upstream's Spent leaves out (albedo-suite).
	charge := chrome.DefaultStyles.Faint.Render(" · " + m.costStat())
	if usage == nil || m.Model != "" && cmp.Or(chrome.Text(usage.Model), m.Model) != m.Model {
		return chrome.DefaultStyles.Faint.Render("—/— cached") + charge, chrome.DefaultStyles.Faint.Render("—/—") + charge
	}
	count := func(n *int64) string {
		if n == nil || *n < 0 {
			return "—"
		}
		return shortCount(*n)
	}
	ratio := chrome.DefaultStyles.Muted.Render(count(cachedNow(usage, m.statusTime())) + "/" + count(usage.PromptTokens))
	fullRatio, shortRatio := ratio+chrome.DefaultStyles.Faint.Render(" cached"), ratio
	if usage.Size != nil {
		// No call measured this request, so there is no cache to show: show
		// what the size is made of instead.
		sizeFull, sizeShort := sizeStat(*usage.Size)
		fullRatio, shortRatio = chrome.DefaultStyles.Muted.Render(sizeFull), chrome.DefaultStyles.Muted.Render(sizeShort)
	}
	share := ""
	if total := contextTokens(usage); total != nil && m.window != nil && m.windowModel != nil && *m.windowModel == chrome.Text(usage.Model) {
		pct := int(math.Round(100 * float64(*total) / float64(*m.window)))
		style := chrome.DefaultStyles.Faint
		if pct >= 90 {
			style = chrome.DefaultStyles.Warning
		}
		share = " " + style.Render(fmt.Sprintf("(%d%%)", pct))
	}
	return fullRatio + share + charge, shortRatio + share + charge
}

// sizeStat says how big a request is when no call has measured it yet, as
// after a compaction: "12k (9k counted, 3k estimated)", and "~12k" in the
// short form when any of it is an estimate.
func sizeStat(size daemon.Size) (full, short string) {
	full, short = shortCount(size.Tokens), shortCount(size.Tokens)
	var parts []string
	if m := size.Measured; m != nil {
		source := "reported"
		if m.Source == daemon.SizeCounted {
			source = "counted"
		}
		parts = append(parts, shortCount(m.Tokens)+" "+source)
	}
	if e := size.Estimated; e != nil {
		parts = append(parts, shortCount(e.Tokens)+" estimated")
		short = "~" + short
	}
	if len(parts) > 0 {
		full += " (" + strings.Join(parts, ", ") + ")"
	}
	return full, short
}

// cachedNow is what a request would read from cache at now: the measured
// count until the cache starts to fade, then each step it has reached.
func cachedNow(u *daemon.Usage, now time.Time) *int64 {
	cached := u.CachedPromptTokens
	for _, step := range u.CacheFade {
		at, err := time.Parse(time.RFC3339, step.At)
		if err != nil {
			continue
		}
		if at.After(now) {
			break
		}
		cached = step.CachedTokens
	}
	return cached
}

// contextTokens is what the context holds after a reply: the prompt and the
// completion, when the provider did not report a total.
func contextTokens(u *daemon.Usage) *int64 {
	if u.TotalTokens != nil && *u.TotalTokens >= 0 {
		return u.TotalTokens
	}
	if u.PromptTokens == nil || *u.PromptTokens < 0 {
		return nil
	}
	total := *u.PromptTokens
	if u.CompletionTokens != nil && *u.CompletionTokens > 0 {
		total += *u.CompletionTokens
	}
	return &total
}

// shortCount keeps token counts to about three digits: 812, 4.2k, 392k, 1.2m.
func shortCount(n int64) string {
	switch {
	case n < 1_000:
		return strconv.FormatInt(n, 10)
	case n < 10_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000), ".0") + "k"
	case n < 999_500:
		return fmt.Sprintf("%dk", int(math.Round(float64(n)/1_000)))
	default:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000_000), ".0") + "m"
	}
}

func (m *ChatModel) actAtCol(row, col int) tea.Cmd {
	if row < 0 || row >= len(m.frameLines) {
		return nil
	}
	act, ok := transcript.ActionOf(m.frameLines[row])
	if !ok {
		return nil
	}
	switch act.Verb {
	case transcript.VerbCopy:
		return m.copyReply(act.Key)
	case transcript.VerbOpen:
		m.toggleBurst(act.Key, row)
	case transcript.VerbArtifact:
		if copyIconAt(m.frameLines[row], col) {
			return m.openArtifactAction(act.Key, true)
		}
		m.AddNotice("opening artifact in your browser…")
		return m.openArtifactAction(act.Key, false)
	case transcript.VerbSession:
		return m.openStarted(act.Key)
	case "cancel":
		return m.cancelShellCommand(act.Key)
	case transcript.VerbMore:
		return m.toggleMoreAction(act.Key, row)
	}
	return nil
}

func (m *ChatModel) toggleMoreAction(key string, row int) tea.Cmd {
	found, open := m.toggleFold(key, row)
	if !found {
		m.toggleLookup(key, row)
		return nil
	}
	for _, entry := range m.History.Entries() {
		if entry.Kind != transcript.EntryShell || transcript.EntryKey(entry) != key {
			continue
		}
		if open {
			return m.expandShellEntry(entry)
		}
		m.collapseShellEntry(entry)
		break
	}
	return nil
}

// copyIconAt reports whether column col lands on a row's trailing " · ⧉".
func copyIconAt(line string, col int) bool {
	plain := strings.TrimRight(ansi.Strip(line), " ")
	if !strings.HasSuffix(plain, " · ⧉") {
		return false
	}
	width := ansi.StringWidth(plain)
	return col >= width-ansi.StringWidth(" · ⧉") && col <= width
}

// toggleFold shows or folds the rest of the message, note or tool card whose
// fold row is at row. Only that block renders again and is spliced into the
// settled rows. The clicked row keeps its place on screen: expanding opens the
// text around it, and folding brings the block's first fold row to where it
// was. It reports false when key names no such entry.
func (m *ChatModel) toggleFold(key string, row int) (found, open bool) {
	entries := m.History.Entries()
	at := slices.IndexFunc(entries, func(e transcript.Entry) bool {
		return (e.Kind == transcript.EntryUser || e.Kind == transcript.EntryNote || e.Kind == transcript.EntryTool || e.Kind == transcript.EntryShell) && transcript.EntryKey(e) == key
	})
	if at < 0 {
		return false, false
	}
	renderer, old, fresh, open := m.Renderer.ToggleBlock(key, entries[:at], entries[at], m.Flags)
	m.Renderer = renderer
	m.settled = nil // kept blocks were drawn with the fold as it was
	line := row - m.settledOffset
	clicked := -1
	if line >= 0 && line < len(m.settledLines) {
		clicked = slices.Index(old, m.settledLines[line])
	}
	from := line - clicked
	if clicked < 0 || from < 0 || from+len(old) > len(m.settledLines) {
		m.rebuildSettledLines()
		m.refreshViewportContent()
		return true, open
	}
	screen := row - m.scrollOffset
	if open {
		row += transcript.AnchorShift(old, fresh, clicked)
	} else {
		row += transcript.FoldAt(fresh, key) - clicked
	}
	row -= m.replaceSettled(from, len(old), fresh)
	m.Follow, m.scrollOffset = false, max(0, row-screen)
	m.Follow = m.scrollOffset >= m.refreshViewportContent()
	return true, open
}

func (m *ChatModel) toggleLookup(key string, row int) {
	entries := m.History.Entries()
	at := slices.IndexFunc(entries, func(e transcript.Entry) bool {
		return transcript.EntryHasLookup(e, key)
	})
	if at < 0 {
		return
	}
	start := at
	for start > 0 && transcript.Compact(entries[start-1], m.Flags) {
		start--
	}
	end := at + 1
	for end < len(entries) && transcript.Compact(entries[end], m.Flags) {
		end++
	}
	before, burst := entries[:start], entries[start:end]
	fold := func(lines []string) int {
		return slices.IndexFunc(lines, func(line string) bool {
			act, ok := transcript.ActionOf(line)
			return ok && act == transcript.RowAction{Verb: transcript.VerbMore, Key: key}
		})
	}
	renderer, old, fresh, open := m.Renderer.ToggleBurstBlock(key, before, burst, m.Flags)
	m.Renderer = renderer
	m.settled = nil // kept blocks were drawn with the fold as it was
	clicked, screen := fold(old), row-m.scrollOffset
	if end < len(entries) {
		from := row - m.settledOffset - clicked
		if clicked < 0 || from < 0 || from+len(old) > len(m.settledLines) || m.settledLines[row-m.settledOffset] != old[clicked] {
			m.rebuildSettledLines()
			m.refreshViewportContent()
			return
		}
		row -= m.replaceSettled(from, len(old), fresh)
	}
	m.burstEpoch++
	if !open {
		row += fold(fresh) - clicked
	}
	m.Follow, m.scrollOffset = false, max(0, row-screen)
	m.Follow = m.scrollOffset >= m.refreshViewportContent()
}

// toggleBurst opens or closes the burst whose summary is at row, keeping that
// row where it was on screen; an opened list that would end below the screen
// scrolls up into view. Only the burst renders again: a settled one is
// spliced into the settled rows, and the live one redraws on its own.
func (m *ChatModel) toggleBurst(key string, row int) {
	entries := m.History.Entries()
	start, end, ok := transcript.BurstNamed(entries, key, m.Flags)
	if !ok {
		return
	}
	before, burst := entries[:start], entries[start:end]
	renderer, old, fresh, _ := m.Renderer.ToggleBurstBlock(key, before, burst, m.Flags)
	m.Renderer = renderer
	m.settled = nil // kept blocks were drawn with the fold as it was
	// the summary sits after the same separator in both
	head := slices.IndexFunc(fresh, func(line string) bool {
		_, ok := transcript.ActionOf(line)
		return ok
	})
	screen := row - m.scrollOffset
	if end < len(entries) {
		from := row - m.settledOffset - head
		if from < 0 || from+len(old) > len(m.settledLines) || m.settledLines[from+head] != old[head] {
			m.rebuildSettledLines()
			m.refreshViewportContent()
			return
		}
		row -= m.replaceSettled(from, len(old), fresh)
	}
	m.burstEpoch++
	offset, last := row-screen, row-head+len(fresh)
	if last-offset > m.Viewport.Height() {
		offset = min(row, last-m.Viewport.Height())
	}
	m.Follow, m.scrollOffset = false, max(0, offset)
	m.Follow = m.scrollOffset >= m.refreshViewportContent()
}

// copyReply copies a reply's markdown.
func (m *ChatModel) copyReply(key string) tea.Cmd {
	if text, ok := m.replyMarkdown(key); ok {
		return m.copied(text)
	}
	return nil
}

// replyMarkdown is a finished turn's prose as written: every reply since
// your message, which the turn's signoff names.
func (m *ChatModel) replyMarkdown(key string) (string, bool) {
	entries := m.History.Entries()
	end := slices.IndexFunc(entries, func(e transcript.Entry) bool {
		return e.Kind == transcript.EntryTurnEnd && transcript.EntryKey(e) == key
	})
	if end < 0 {
		return "", false
	}
	start := end
	for start > 0 && entries[start-1].Kind != transcript.EntryUser {
		start--
	}
	var parts []string
	for _, e := range entries[start:end] {
		if e.Kind == transcript.EntryAssistant {
			parts = append(parts, e.Text)
		}
	}
	return strings.Join(parts, "\n\n"), len(parts) > 0
}

func (m *ChatModel) copied(text string) tea.Cmd {
	m.CopyStatus = "copied"
	m.copyStatusRevision++
	return tea.Batch(terminalclient.CopyText(text), m.clearCopyStatusCmd())
}

// Dragging a selection past the top or bottom edge of the transcript
// scrolls it: after a short delay, then a row at a time while the pointer
// stays there. The selection is in transcript rows, so it keeps growing.
const (
	dragScrollDelay = 150 * time.Millisecond
	dragScrollEvery = 50 * time.Millisecond
)

type dragScrollMsg struct{ gen int }

func dragScrollTick(gen int, after time.Duration) tea.Cmd {
	return tea.Tick(after, func(time.Time) tea.Msg { return dragScrollMsg{gen} })
}

// steerDragScroll starts or stops the edge scroll for a pointer on screen
// row of the transcript.
func (m *ChatModel) steerDragScroll(row int) tea.Cmd {
	dir := 0
	switch {
	case row <= 0 && m.scrollOffset > 0:
		dir = -1
	case row >= m.Viewport.Height()-1 && !m.Follow:
		dir = 1
	}
	if dir == m.dragDir {
		return nil
	}
	m.dragDir = dir
	m.dragGen++
	if dir == 0 {
		return nil
	}
	return dragScrollTick(m.dragGen, dragScrollDelay)
}

// dragScrolled moves one row toward the edge and pulls the selection's head
// along, or stops when the transcript has no more to show that way.
func (m *ChatModel) dragScrolled(msg dragScrollMsg) tea.Cmd {
	if m.dragAnchor == nil || msg.gen != m.dragGen || m.dragDir == 0 {
		return nil
	}
	before := m.scrollOffset
	m.scrollBy(m.dragDir)
	if m.scrollOffset == before {
		m.dragDir = 0
		return nil
	}
	m.dragHead.Row = m.scrollOffset
	if m.dragDir >= 0 {
		m.dragHead.Row += m.Viewport.Height() - 1
	}
	return dragScrollTick(m.dragGen, dragScrollEvery)
}
