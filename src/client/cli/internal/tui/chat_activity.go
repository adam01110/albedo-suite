package tui

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/tui/chat/transcript"
)

const activityLimit = 6

// Activity labels deliberately exclude code, arguments and results. A cell title
// describes the invocation, not an independently verified accomplishment.
// A title with no visible text is not a label, so the name or the default wins.
func activityLabel(name, title string) string {
	label := cmp.Or(transcript.OneLine(ansi.Strip(title)), transcript.OneLine(ansi.Strip(name)), "tool")
	return ansi.Truncate(label, 160, "…")
}

func (m *ChatModel) activityRows() []PageRow {
	rows := m.currentActivityRows()
	if m.History == nil {
		return rows
	}
	// Recent calls span turns, so a new message or wake does not empty the list.
	entries := m.History.Entries()
	for i := len(entries) - 1; i >= 0 && len(rows) < activityLimit; i-- {
		e := &entries[i]
		if e.Kind != transcript.EntryTool {
			continue
		}
		if e.Activity == nil {
			_, tone := activityResult(*e)
			e.Activity = &PageRow{Text: activityLabel(e.ToolName, e.ToolTitle), Tone: tone}
		}
		rows = append(rows, *e.Activity)
	}
	return rows
}

// activityLive reports a turn at work now, whose calls are current activity.
func (m *ChatModel) activityLive() bool {
	return m.Status.Running && !m.Status.Idle && !m.Stopped && !m.TurnFailed && !m.activityEnded
}

// currentActivityRows are the calls running now, or what an ended turn left
// unfinished.
func (m *ChatModel) currentActivityRows() []PageRow {
	var rows []PageRow
	switch {
	case m.activityLive():
		// Reserve history space, and account explicitly for every concurrent call.
		shown := min(len(m.progressOrder), 3)
		for i := len(m.progressOrder) - 1; i >= len(m.progressOrder)-shown; i-- {
			p := m.progressByCallID[m.progressOrder[i]]
			rows = append(rows, PageRow{Text: activityLabel(p.Name, chrome.Text(p.Title)), Tone: ToneActive})
		}
		if extra := len(m.progressOrder) - shown; extra > 0 {
			rows = append(rows, PageRow{Text: fmt.Sprintf("+%d active calls", extra), Tone: ToneActive})
		}
		if len(rows) == 0 {
			phase := "working"
			if m.Status.Phase != nil {
				phase = string(*m.Status.Phase)
			}
			rows = append(rows, PageRow{Text: activityLabel(phase, ""), Tone: ToneActive})
		}
	case m.activityRemainder.Text != "":
		rows = append(rows, m.activityRemainder)
	case len(m.progressOrder) > 0:
		rows = append(rows, PageRow{Text: fmt.Sprintf("unknown · %d unfinished calls", len(m.progressOrder)), Tone: ToneWarning})
	}
	return rows
}

// activityCount totals the session's tool calls, so turn boundaries, history
// eviction, re-entry and the six-row display limit do not change the counter.
// Without the daemon's count it falls back to the calls in loaded history.
func (m *ChatModel) activityCount() int {
	completed := m.activityTools
	if m.sessionTools != nil {
		completed = *m.sessionTools
	}
	pending := len(m.progressOrder)
	if pending == 0 && (m.activityRemainder.Text != "" || m.activityLive()) {
		pending = 1
	}
	return completed + pending
}

// Python status is an invocation outcome, never a subprocess exit-code verdict.
func activityResult(e transcript.Entry) (string, string) {
	if e.ToolName == "python" {
		var result struct {
			Status string `json:"status"`
		}
		if json.Unmarshal([]byte(e.ToolResult), &result) == nil {
			switch result.Status {
			case "ok":
				return "finished", TonePlain
			case "backgrounded":
				return "backgrounded", TonePlain
			case "interrupted", "cancelled":
				return "interrupted", ToneWarning
			case "error":
				return "error", ToneWarning
			}
		}
	}
	if transcript.ToolFailed(e) {
		return "error", ToneWarning
	}
	return "finished", TonePlain
}

// countOlderActivity adds the calls an older history page reveals; it mirrors
// showOlder's acceptance and de-duplication so a page is counted once.
func (m *ChatModel) countOlderActivity(msg ChatOlderLoadedMsg) {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation || !m.loadingOlder || msg.Err != nil || msg.Page == nil {
		return
	}
	for _, evt := range msg.Page.Events {
		if evt.Type == daemon.EventTool && (evt.EntryID == "" || m.History.Find(evt.EntryID) < 0) {
			m.activityTools++
		}
	}
}

// Only retain counts of calls, not a second event log. Replayed tools count
// because a snapshot reset rebuilds the loaded total from loaded history; the
// snapshot and each live tool event carry the daemon's session total.
func (m *ChatModel) observeActivity(evt daemon.StreamEvent) {
	m.countActivity(evt)
	if evt.Replayed && evt.Type != daemon.EventReset {
		return
	}
	switch evt.Type {
	case daemon.EventReset:
		m.activityRemainder = PageRow{}
		// An idle snapshot says the turn is over, so a call that reports
		// afterwards is history rather than work happening now.
		m.activityEnded = evt.Snapshot == nil || evt.Snapshot.Status.Idle
	case daemon.EventUser:
		if m.opensTurn(evt) {
			m.activityRemainder = PageRow{}
			m.activityEnded = false
		}
	case daemon.EventText, daemon.EventThinking, daemon.EventToolProgress:
		m.activityRemainder = PageRow{}
		m.activityEnded = false
	case daemon.EventTurnCompleted, daemon.EventError, daemon.EventInterrupted, daemon.EventRetry:
		m.endActivity(evt.Type == daemon.EventInterrupted || evt.Outcome == daemon.OutcomeInterrupted)
	case daemon.EventMessage, daemon.EventTurnMembership, daemon.EventNote, daemon.EventCompacted,
		daemon.EventTool, daemon.EventUsage, daemon.EventKernel, daemon.EventGlances, daemon.EventInvalidate,
		daemon.EventCommitted, daemon.EventShellCommand, daemon.EventSideQuestion:
	}
}

// countActivity keeps the loaded and the daemon's tool counts.
func (m *ChatModel) countActivity(evt daemon.StreamEvent) {
	switch evt.Type {
	case daemon.EventReset:
		m.activityTools = 0
		m.sessionTools = nil
		if evt.Snapshot != nil {
			m.sessionTools = evt.Snapshot.SessionToolCalls
		}
	case daemon.EventTool:
		m.activityTools++
		if evt.Replayed {
			break
		}
		if evt.SessionToolCalls != nil {
			m.sessionTools = new(*evt.SessionToolCalls)
		} else if m.sessionTools != nil {
			// A failed ledger read still adds this call to the known total.
			m.sessionTools = new(*m.sessionTools + 1)
		}
	case daemon.EventRetry, daemon.EventText, daemon.EventError, daemon.EventInterrupted, daemon.EventMessage,
		daemon.EventUser, daemon.EventTurnMembership, daemon.EventTurnCompleted, daemon.EventThinking,
		daemon.EventNote, daemon.EventCompacted, daemon.EventToolProgress, daemon.EventUsage, daemon.EventKernel,
		daemon.EventGlances, daemon.EventInvalidate, daemon.EventCommitted, daemon.EventShellCommand,
		daemon.EventSideQuestion:
	}
}

// endActivity marks the turn over: a turn ending, the stream closing or the
// session settling idle. Calls still unfinished stay listed as interrupted,
// or as unknown when nothing says what became of them.
func (m *ChatModel) endActivity(interrupted bool) {
	m.activityEnded = true
	if n := len(m.progressOrder); n > 0 {
		state := "unknown"
		if interrupted {
			state = "interrupted"
		}
		m.activityRemainder = PageRow{Text: fmt.Sprintf("%s · %d unfinished calls", state, n), Tone: ToneWarning}
	}
}

// opensTurn reports a user message that starts a new turn: one typed here,
// or any message while no turn is open. Mail and wakes join a running turn.
func (m *ChatModel) opensTurn(evt daemon.StreamEvent) bool {
	return evt.Type == daemon.EventUser && (!m.transcript.TurnOpen() || evt.Source == "" || evt.Source == "chat")
}

// relayoutForSidebar lays the chat out again when an event changed whether,
// or how wide, the sidebar is drawn.
func (m *ChatModel) relayoutForSidebar() {
	if m.sidebarWidth() != m.layoutSidebar {
		m.SetSize(m.Width, m.Height)
	}
}

// liveStatus is the live state a replayed event must not overwrite: history
// says nothing about what the session does now.
type liveStatus struct {
	status                  daemon.AgentStatus
	stopped, stopping, fail bool
	progress                map[string]*daemon.ToolProgress
	order                   []string
	label, thought          string
}

func (m *ChatModel) liveStatus() liveStatus {
	return liveStatus{
		status: m.Status, stopped: m.Stopped, stopping: m.Stopping, fail: m.TurnFailed,
		progress: m.progressByCallID, order: m.progressOrder,
		label: m.settledToolLabel, thought: m.ThoughtProgressText,
	}
}

func (l liveStatus) restore(m *ChatModel) {
	m.Status = l.status
	m.Stopped, m.Stopping, m.TurnFailed = l.stopped, l.stopping, l.fail
	m.progressByCallID, m.progressOrder = l.progress, l.order
	m.settledToolLabel, m.ThoughtProgressText = l.label, l.thought
}

// agentsGlance is the extension glance of the session's open children, and
// activityGlance the suite's own section (albedo-suite).
const (
	agentsGlance   = "agents"
	activityGlance = "activity"
)

// suiteGlances orders upstream's sidebar sections as the suite lists them:
// agents after background jobs, then the session's activity.
func (m *ChatModel) suiteGlances(glances []PageGlance) []PageGlance {
	if at := slices.IndexFunc(glances, func(g PageGlance) bool { return g.Title == agentsGlance }); at >= 0 {
		agents := glances[at]
		glances = append(slices.Delete(glances, at, at+1), agents)
	}
	if rows := m.activityRows(); len(rows) > 0 {
		glances = append(glances, PageGlance{Title: activityGlance, Rows: rows})
	}
	return glances
}

// glanceCount is how many rows a section stands for. The activity section
// counts the whole session's calls, not only the ones it lists.
func (m *ChatModel) glanceCount(g PageGlance) int {
	if g.Title == activityGlance && g.Extension == "" {
		return max(m.activityCount(), len(g.Rows))
	}
	return len(g.Rows)
}

// ownSidebarRows is every row the client itself adds to the sidebar, and the
// activity count, so the frame cache notices any of them change.
func (m *ChatModel) ownSidebarRows() []PageRow {
	count := PageRow{Text: strconv.Itoa(m.activityCount())}
	return slices.Concat(m.jobRows(), []PageRow{count}, m.activityRows())
}

// drawnSidebar is the sidebar the frame draws: only one the last layout made
// room for, so glances that appear between layouts (the suite's activity
// glance follows history) never widen a row past the terminal.
func (m *ChatModel) drawnSidebar() int {
	if m.layoutSidebar <= 0 {
		return 0
	}
	return m.sidebarWidth()
}
