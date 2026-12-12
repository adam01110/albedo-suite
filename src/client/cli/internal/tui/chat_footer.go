package tui

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/daemon/protocol"

	"albedo/cli/internal/tui/chrome"

	"github.com/charmbracelet/x/ansi"
)

// jobGrace is how long a job runs before the interface calls it background
// work. Most model jobs finish inside it, so a job a cell starts and awaits
// never lights the background-job chrome at all; one that survives is real
// work and shows up as such.
const jobGrace = 3 * time.Second

func isAgedJob(job protocol.KernelJob) bool {
	return job.StartedAt <= 0 || time.Since(time.UnixMilli(job.StartedAt)) >= jobGrace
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
	if cmd := oneLine(job.Command); cmd != "" {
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
		if isAgedJob(job) {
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
			if isAgedJob(job) {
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

// sidebarGlance separates the total activity count from its visible rows.
type sidebarGlance struct {
	PageGlance

	total int
}

func (g sidebarGlance) count() int { return max(g.total, len(g.Rows)) }

// agentsGlance is the extension glance of the session's open children
// (albedo-suite), which the sidebar lists under background jobs.
const agentsGlance = "agents"

// activeGlances lists nonempty extensions, background jobs, agents, then
// activity.
func (m *ChatModel) activeGlances() []sidebarGlance {
	var glances []sidebarGlance
	var agents *sidebarGlance
	for _, g := range m.Glances {
		if len(g.Rows) == 0 {
			continue
		}
		if g.Title == agentsGlance {
			agents = &sidebarGlance{PageGlance: g}
			continue
		}
		glances = append(glances, sidebarGlance{PageGlance: g})
	}
	if rows := m.jobRows(); len(rows) > 0 {
		glances = append(glances, sidebarGlance{Title: "background jobs", Rows: rows})
	}
	if agents != nil {
		glances = append(glances, *agents)
	}
	if rows := m.activityRows(); len(rows) > 0 {
		glances = append(glances, sidebarGlance{Title: "activity", Rows: rows, total: m.activityCount()})
	}
	return glances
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
		counts = append(counts, fmt.Sprintf("%s %d", g.Title, g.count()))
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
func (m *ChatModel) sidebarRows() ([]string, []sidebarGlance) {
	if m.frame != nil {
		block := m.frame.glances(m)
		return block.rows, block.omitted
	}
	return m.buildSidebar()
}

// buildSidebar stacks the sidebar's rows without consulting the frame cache.
func (m *ChatModel) buildSidebar() ([]string, []sidebarGlance) {
	var rows []string
	var omitted []sidebarGlance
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
func (m *ChatModel) glanceRows(g sidebarGlance, limit int) []string {
	shown := min(limit-1, len(g.Rows))
	if len(g.Rows) > shown {
		shown = limit - 2
	}
	rows := []string{chrome.DefaultStyles.Faint.Render(fmt.Sprintf("%s · %d", g.Title, g.count()))}
	for _, item := range g.Rows[:shown] {
		mark, style := "○", chrome.DefaultStyles.Faint
		switch item.Tone {
		case ToneActive:
			mark, style = "●", chrome.DefaultStyles.Success
		case ToneWarning:
			mark, style = "!", chrome.DefaultStyles.Warning
		case ToneMuted:
			mark = "✓"
		case TonePlain:
		}
		label := oneLine(item.Text)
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
	cost := chrome.DefaultStyles.Faint.Render(" · " + m.costStat())
	right += cost
	compact += cost
	if width < 90 {
		right = compact
	}
	return render(width, m.keyHints(), right, false)
}

func (m *ChatModel) Keys(width int, render chrome.FooterRenderer) string {
	return render(width, m.keyHints(), "", false)
}

// modeHints lead the composer's keys with the vim mode and the key that
// leaves it (albedo-suite): NORMAL in the theme's cyan, INSERT in its green.
func (m *ChatModel) modeHints() []chrome.Hint {
	toggle, style := chrome.Hint{Key: "i", Does: "type", Lead: true}, chrome.DefaultStyles.You
	if !m.vim.normal {
		toggle, style = chrome.Hint{Key: "esc", Does: "normal", Lead: true}, chrome.DefaultStyles.Success
	}
	return []chrome.Hint{{Does: style.Bold(true).Render(m.vimMode()), Lead: true}, toggle}
}

func (m *ChatModel) keyHints() []chrome.Hint {
	if m.terms != nil {
		return m.terms.hints()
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
	if slices.ContainsFunc(m.History.Entries(), func(entry HistoryEntry) bool { return entry.Kind == EntryShell }) {
		hints = append(hints, chrome.Hint{Key: "ctrl+shift+o", Does: "shell output"}, chrome.Hint{Key: "ctrl+shift+x", Does: "stop shell"})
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
// the window, where compaction starts. The session's spend is shown separately
// by costStat as one catalog-rate estimate for every provider.
func (m *ChatModel) contextStat() (full, short string) {
	usage := m.Usage
	if usage == nil || usage.Model != "" && m.Model != "" && usage.Model != m.Model {
		return chrome.DefaultStyles.Faint.Render("—/— cached"), chrome.DefaultStyles.Faint.Render("—/—")
	}
	count := func(n *int) string {
		if n == nil || *n < 0 {
			return "—"
		}
		return shortCount(*n)
	}
	ratio := chrome.DefaultStyles.Muted.Render(count(cachedNow(usage, time.Now())) + "/" + count(usage.PromptTokens))
	fullRatio, shortRatio := ratio+chrome.DefaultStyles.Faint.Render(" cached"), ratio
	if usage.Size != nil {
		// No call measured this request, so there is no cache to show: show
		// what the size is made of instead.
		sizeFull, sizeShort := sizeStat(*usage.Size)
		fullRatio, shortRatio = chrome.DefaultStyles.Muted.Render(sizeFull), chrome.DefaultStyles.Muted.Render(sizeShort)
	}
	share := ""
	if total := contextTokens(usage); total != nil && m.window != nil && m.windowModel != nil && *m.windowModel == usage.Model {
		pct := int(math.Round(100 * float64(*total) / float64(*m.window)))
		style := chrome.DefaultStyles.Faint
		if pct >= 90 {
			style = chrome.DefaultStyles.Warning
		}
		share = " " + style.Render(fmt.Sprintf("(%d%%)", pct))
	}
	return fullRatio + share, shortRatio + share
}

// sizeStat says how big a request is when no call has measured it yet, as
// after a compaction: "12k (9k counted, 3k estimated)", and "~12k" in the
// short form when any of it is an estimate.
func sizeStat(size daemon.Size) (full, short string) {
	full, short = shortCount(size.Tokens), shortCount(size.Tokens)
	var parts []string
	if m := size.Measured; m != nil {
		source := "reported"
		if m.Counted {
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
func cachedNow(u *daemon.Usage, now time.Time) *int {
	cached := u.CachedPromptTokens
	for _, step := range u.CacheFade {
		if step.At > now.UnixMilli() {
			break
		}
		cached = step.Cached
	}
	return cached
}

// contextTokens is what the context holds after a reply: the prompt and the
// completion, when the provider did not report a total.
func contextTokens(u *daemon.Usage) *int {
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
func shortCount(n int) string {
	switch {
	case n < 1_000:
		return strconv.Itoa(n)
	case n < 10_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000), ".0") + "k"
	case n < 999_500:
		return fmt.Sprintf("%dk", int(math.Round(float64(n)/1_000)))
	default:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000_000), ".0") + "m"
	}
}

func (m *ChatModel) costStat() string {
	if m.Usage == nil {
		return "cost n/a"
	}
	if cost, ok := estimatedCost(m.Usage.SessionCostUSD, false); ok {
		return cost
	}
	return "cost n/a"
}
