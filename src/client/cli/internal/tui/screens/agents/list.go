package agents

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/terminalui/presentation"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// The list: the session the view is of, then all it started, grouped as the
// web client's overview groups them (web/src/lib/sessions/overview.ts). It
// holds the sessions of their own it started as well as its agents; the
// daemon's agents stream follows only the agents, so those are polled.

const (
	startedPoll      = 6 * time.Second
	startedRetryPoll = 2 * time.Second
)

type agentsStartedMsg struct {
	Err      error
	Sessions []daemon.StartedSession
	Gen      int
}
type agentsStartedPollMsg struct{ Gen int }

// closedOut is whether the agent is done with, not only idle: closed, or
// archived with no turn in hand.
func (n *agentNode) closedOut() bool {
	return n.closed || n.session.Archived && !n.running
}

func (m *Model) startedCmd() tea.Cmd {
	if m.Conn == nil {
		return nil
	}
	conn, id, gen, ctx := m.Conn, m.SessionID, m.Gen, m.streamCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return func() tea.Msg {
		sessions, err := daemon.ListStartedSessions(ctx, conn, id)
		return agentsStartedMsg{Gen: gen, Sessions: sessions, Err: err}
	}
}

// handleStarted shows what was read, and keeps the last read after a failure.
func (m *Model) handleStarted(msg agentsStartedMsg) tea.Cmd {
	gen, wait := m.Gen, startedPoll
	if msg.Err != nil {
		wait = startedRetryPoll
	} else {
		m.showStarted(msg.Sessions)
	}
	return tea.Tick(wait, func(time.Time) tea.Msg { return agentsStartedPollMsg{Gen: gen} })
}

func (m *Model) showStarted(sessions []daemon.StartedSession) {
	still := map[string]bool{}
	for _, session := range sessions {
		// The snapshot and the stream know an agent better than this read does.
		if session.ParentID != nil {
			continue
		}
		still[session.ID] = true
		n := m.node(session.ID, chrome.SessionTitle(session.Title))
		n.session, n.model, n.doing = session.Session, session.Model, session.Doing
		n.createdAt, n.activityAt = millis(session.CreatedAt), millis(session.ActivityAt)
		n.running, n.closed, n.blocked = session.Status.Running, session.Closed, session.Status.BlockingReason
		n.peer, n.started = true, true
	}
	for id, n := range m.nodes {
		if n.started && !still[id] {
			delete(m.nodes, id)
		}
	}
	m.layout()
}

// keepStarted carries the started sessions over a snapshot, which has only the
// tree.
func (m *Model) keepStarted(previous map[string]*agentNode) {
	for id, n := range previous {
		if n.started && m.nodes[id] == nil {
			m.nodes[id] = n
		}
	}
}

// listGroups are the headings of the list, by agentRank's state.
var listGroups = [...]string{"working", "idle", "closed"}

// groups is every listed agent but the root, by state, in the order drawn.
func (m *Model) groups() [len(listGroups)][]*agentNode {
	var groups [len(listGroups)][]*agentNode
	ranks := m.ranks()
	for id, n := range m.nodes {
		if id == agentsYou || id == m.root || n.peer && !n.started {
			continue
		}
		state := ranks[id].state
		groups[state] = append(groups[state], n)
	}
	for _, group := range groups {
		slices.SortFunc(group, func(a, b *agentNode) int {
			return cmp.Or(blockedFirst(a, b), ranks[a.id].compare(ranks[b.id]), oldestFirst(a, b))
		})
	}
	return groups
}

func blockedFirst(a, b *agentNode) int {
	switch {
	case (a.blocked != "") == (b.blocked != ""):
		return 0
	case a.blocked != "":
		return -1
	}
	return 1
}

// layoutList orders the list and folds its closed agents into one row.
func (m *Model) layoutList() {
	if m.root == "" {
		// The sessions outside the tree can arrive first, and must not take the
		// selection from the session the view is of.
		return
	}
	was := m.folds[m.selected]
	matches := m.find.matches(m)
	groups := m.groups()
	m.folds, m.order = map[string]*agentFold{}, m.order[:0]
	if m.nodes[m.root] != nil {
		m.order = append(m.order, m.root)
	}
	for state, group := range groups {
		members := ids(group)
		if listGroups[state] == "closed" && len(members) > 0 {
			f := &agentFold{id: agentsFoldPrefix + m.root, parent: m.root, members: members}
			if !m.find.active() && slices.Contains(members, m.selected) {
				m.expanded[m.root] = true
			}
			f.open = m.expanded[m.root] || slices.ContainsFunc(members, func(id string) bool { return matches[id] })
			m.folds[f.id] = f
			m.order = append(m.order, f.id)
			if !f.open {
				continue
			}
		}
		m.order = append(m.order, members...)
	}
	m.reconcileSelection(was)
}

// listRow is one line of the list, and the agent or fold a click on it picks.
type listRow struct{ id, text string }

func (m *Model) renderList(width, height int) []string {
	rows := m.listRows(width - 1)
	first := slices.IndexFunc(rows, func(row listRow) bool { return row.id == m.selected })
	last := first
	for last+1 < len(rows) && first >= 0 && rows[last+1].id == m.selected {
		last++
	}
	top := max(0, min(last+2-height, len(rows)-height))
	if first >= 0 && first < top {
		top = first
	}
	m.nodeTargets = m.nodeTargets[:0]
	lines := make([]string, height)
	for y := range lines {
		text := ""
		if at := top + y; at < len(rows) {
			text = rows[at].text
			if rows[at].id != "" {
				m.nodeTargets = append(m.nodeTargets, nodeTarget{id: rows[at].id, x: 0, y: y + 1, end: width + 1})
			}
		}
		lines[y] = text + strings.Repeat(" ", max(0, width-ansi.StringWidth(text)))
	}
	return lines
}

func (m *Model) listRows(width int) []listRow {
	faint := chrome.DefaultStyles.Faint
	if m.root == "" {
		if m.err != nil {
			return []listRow{{text: faint.Render(" could not load agents")}}
		}
		return []listRow{{text: faint.Render(" loading agents…")}}
	}
	matches := m.find.matches(m)
	rows := []listRow{{}}
	if root := m.nodes[m.root]; root != nil {
		rows = append(rows, m.agentRows(root, width, matches)...)
	}
	empty := true
	for state, group := range m.groups() {
		if len(group) == 0 {
			continue
		}
		empty = false
		heading := listRow{text: " " + chrome.DefaultStyles.Muted.Render(listGroups[state]) + faint.Render(" "+strconv.Itoa(len(group)))}
		fold := m.folds[agentsFoldPrefix+m.root]
		if listGroups[state] == "closed" && fold != nil {
			mark := " ▸ "
			if fold.open {
				mark = " ▾ "
			}
			heading = listRow{id: fold.id, text: m.selectable(fold.id, mark+listGroups[state]+" "+strconv.Itoa(len(group)), width, faint.Render)}
		}
		rows = append(rows, listRow{}, heading)
		if listGroups[state] == "closed" && !fold.open {
			continue
		}
		for _, n := range group {
			rows = append(rows, m.agentRows(n, width, matches)...)
		}
	}
	if empty {
		rows = append(rows, listRow{}, listRow{text: faint.Render(ansi.Truncate(" this session has not started any others", width, "…"))})
	}
	return rows
}

// selectable is plain as a row the keyboard may be on.
func (m *Model) selectable(id, plain string, width int, style func(...string) string) string {
	plain = ansi.Truncate(plain, width, "…")
	if id != m.selected {
		return style(plain)
	}
	return chrome.DefaultStyles.Selected.Render(plain + strings.Repeat(" ", max(0, width-ansi.StringWidth(plain))))
}

// agentRows is one agent on two lines: its name, with its model and when it
// last moved at the end, then what it is doing.
func (m *Model) agentRows(n *agentNode, width int, matches map[string]bool) []listRow {
	model := chrome.ShortModelID(chrome.SingleLine(n.model))
	facts := strings.Join(slices.DeleteFunc([]string{model, listAge(n)}, func(s string) bool { return s == "" }), " · ")
	glyph, _ := m.nodeGlyph(n.id, n)
	if n.blocked != "" {
		glyph = "!"
	}
	const lead = 3
	facts = ansi.Truncate(facts, max(0, width-lead-12), "…")
	name := ansi.Truncate(chrome.SingleLine(n.name), max(1, width-lead-ansi.StringWidth(facts)-2), "…")
	gap := strings.Repeat(" ", max(1, width-lead-ansi.StringWidth(name)-ansi.StringWidth(facts)))
	saying := ansi.Truncate("   "+m.saying(n), width, "…")
	if n.id == m.selected {
		selected := chrome.DefaultStyles.Selected
		return []listRow{
			{id: n.id, text: selected.Render(ansi.Truncate(" "+glyph+" "+name+gap+facts, width, "…"))},
			{id: n.id, text: selected.Render(saying + strings.Repeat(" ", max(0, width-ansi.StringWidth(saying))))},
		}
	}
	faint := chrome.DefaultStyles.Faint
	nameStyle, sayingStyle, mark := chrome.DefaultStyles.Bold, faint, styledHue(n.hue, glyph)
	switch {
	case matches != nil && !matches[n.id]:
		nameStyle, mark = faint, faint.Render(glyph)
	case n.blocked != "":
		sayingStyle, mark = chrome.DefaultStyles.Warning, chrome.DefaultStyles.Warning.Render(glyph)
	case n.closedOut():
		nameStyle, mark = chrome.DefaultStyles.Muted.Strikethrough(true), faint.Render(chrome.Icon.AgentDone)
	}
	return []listRow{
		{id: n.id, text: ansi.Truncate(" "+mark+" "+nameStyle.Render(name)+gap+faint.Render(facts), width, "…")},
		{id: n.id, text: sayingStyle.Render(saying)},
	}
}

func listAge(n *agentNode) string {
	at := cmp.Or(n.activityAt, n.createdAt)
	if at == 0 {
		return ""
	}
	seconds := at / 1000
	return presentation.CompactAge(&seconds, time.Now())
}

// saying is what stands in an agent's way, else what it is doing, with the
// agent it hangs under when that is not the root.
func (m *Model) saying(n *agentNode) string {
	parts := []string{nodeState(n)}
	switch {
	case n.blocked != "":
		parts = []string{n.blocked}
	case n.running:
		if doing := cmp.Or(n.latestProgress, n.doing); doing != "" {
			parts = []string{doing}
		}
	}
	if parent := m.nodes[n.parent]; parent != nil && n.parent != m.root {
		parts = append(parts, "under "+parent.name)
	}
	return chrome.SingleLine(strings.Join(parts, " · "))
}

// otherView names the view ctrl+t goes to.
func (m *Model) otherView() string {
	if m.graph {
		return "list"
	}
	return "graph"
}
