// Package sessions presents the session list, search filters and transcript previews.
package sessions

import (
	"cmp"
	"context"
	"image"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/terminalclient/widgets"
	"albedo/cli/internal/tui/chat/commandmenu"
	"albedo/cli/internal/tui/chat/transcript"

	"albedo/cli/internal/tui/screens/pickers/folder"

	"albedo/cli/internal/tui/screens/screenstate"

	"albedo/cli/internal/daemon"

	"albedo/cli/internal/terminalclient/chrome"

	tea "charm.land/bubbletea/v2"
)

const DefaultFilter = "-is:children -is:empty"

// Sections of the session list, in navigation order. Pinned and most used
// sessions lead the dated groups.
const (
	secAction = iota
	secPinned
	secFrequent
	secToday
	secWeek
	secEarlier
	secArchived
)

var sectionTitles = [...]string{"", "pinned", "most used", "today", "this week", "earlier", "archived"}

// frequentLimit caps the most-used group; a session needs frequentMinOpens
// opens before it counts as used rather than merely visited.
const (
	frequentLimit    = 5
	frequentMinOpens = 2
)

// PreviewMsg carries a fetched preview back to the viewer.
type PreviewMsg struct {
	Err     error
	request *previewRequest
	page    *daemon.HistoryPage
	ID      string
}

type previewRequest struct{ older string }

type sessionPreviewTickMsg struct{ ID string }

type previewStamp struct {
	activity int64
	count    int
}

type cachedPreview struct {
	request               *previewRequest
	older                 string
	flags                 transcript.DisplayFlags
	recent                []transcript.Entry // newest page, handed to chat while it opens
	events                []daemon.StreamEvent
	entries               []transcript.Entry
	spans                 []transcript.PreviewSpan
	rows                  []string
	width, height         int
	offset, maxOffset     int
	stamp                 previewStamp
	expanded, olderFailed bool
	loading, err          bool
}

type sessionGroup struct {
	section int
	first   int
	count   int
}

// Viewer is the start screen: search over a grouped session list
// beside a transcript preview of the highlighted session.
type Viewer struct {
	widgets.PickerModel

	saved func() daemon.SessionFilter

	previewFlags transcript.DisplayFlags
	active       *daemon.Session
	// Fetch loads a preview; nil disables previews.
	Fetch func(id, older string) (*daemon.HistoryPage, error)
	// Search reads a page of a transcript search; nil searches only the list.
	Search       func(ctx context.Context, search daemon.SessionSearch, next string) (daemon.SessionMatches, error)
	search       transcriptSearch
	now          func() time.Time
	previews     map[string]*cachedPreview
	section      map[string]int
	sessionIndex map[string]int
	archivedIDs  map[string]bool
	clickedAt    time.Time
	clickedID    string
	expandedID   string
	visibleRows  []sessionListRow
	Workspace    string
	notice       string
	confirm      chrome.Confirm
	// raw is the root model's listing, held rather than copied: it is one
	// slice the whole client shares, and every row here points into it.
	raw []daemon.Session
	// order is what the list shows: pointers into raw, with the active session
	// standing for itself when the daemon's recent list does not carry it.
	order  []*daemon.Session
	groups []sessionGroup
	// Filter is the chips the list is under, shown below the search.
	chipSpans                                                []chipSpan
	Filter                                                   []daemon.FilterChip
	typed                                                    daemon.SessionFilter
	typedOrder                                               []int
	suggestDismissed                                         string
	rename                                                   chrome.RenameField
	filterBounds, listBounds, detailBounds, suggestionBounds image.Rectangle
	suggestionFirst                                          int

	windowStart int

	sectionCounts [len(sectionTitles)]int
	suggestIdx    int
	// stale says order and the picker rows predate the listing SetSessions
	// kept, and first that this viewer has never built them: its first build
	// picks the session to open on. ensure does both.
	stale, first bool
	Loading      bool
	HasActive    bool
	ArchiveView  bool
	Saving       bool
	filterMenu   bool
	// TotalCost is the estimate over every stored session; nil hides it.
	TotalCost *daemon.TotalCost
}

// workspacePlace is the viewer's folder as text, its host labelled the way
// the daemon labels it on any session there.
func (m *Viewer) workspacePlace() string {
	if i := slices.IndexFunc(m.raw, func(s daemon.Session) bool { return s.Workspace == m.Workspace }); i >= 0 {
		return folder.SessionPlace(m.raw[i])
	}
	return folder.PlaceText(m.Workspace, "", "")
}

func New(workspace string) Viewer {
	p := widgets.NewPickerModel("", sessionViewerActions(workspace), true, "new")
	p.SearchInput.Placeholder = "search sessions, models, folders…"
	st := p.SearchInput.Styles()
	st.Focused.Placeholder, st.Blurred.Placeholder = chrome.DefaultStyles.Faint, chrome.DefaultStyles.Faint
	p.SearchInput.SetStyles(st)
	p.Text = func(search string) string {
		text, _ := daemon.ParseSessionQuery(search)
		return text
	}
	m := Viewer{
		PickerModel: p,
		Workspace:   workspace,
		Loading:     true,
		section:     map[string]int{},
		previews:    map[string]*cachedPreview{},
		now:         time.Now,
		stale:       true,
		first:       true,
	}
	m.rebuildGroups()
	return m
}

// ForWorkspace binds preview and search reads and the saved filter before
// the first listing starts.
func ForWorkspace(conn *daemon.Connection, workspace string, saved func() daemon.SessionFilter) Viewer {
	m := New(workspace)
	m.Fetch = func(id, older string) (*daemon.HistoryPage, error) {
		return daemon.NewChatClient(conn, id).HistoryWindow(context.Background(), older, 16)
	}
	m.Search = func(ctx context.Context, search daemon.SessionSearch, next string) (daemon.SessionMatches, error) {
		return daemon.SearchSessions(ctx, conn, search, next)
	}
	m.saved = saved
	m.Filter = saved().Chips(daemon.SessionFilter{})
	return m
}

func sessionViewerActions(workspace string) []widgets.PickerItem {
	return []widgets.PickerItem{
		{ID: "new", Label: "new session", Detail: workspace},
		{ID: "login", Label: "accounts", Detail: commandmenu.AccountsDescription},
		{ID: "archive", Label: "archive", Detail: "browse archived sessions"},
		{ID: "settings", Label: "settings", Detail: "connections and preferences"},
	}
}

// FinishPreferenceSave releases the picker after a workspace save. A nil
// notice keeps its current message, as when a newer read superseded the save.
func (m *Viewer) FinishPreferenceSave(notice *string) {
	m.Saving = false
	if notice != nil {
		m.notice = *notice
	}
}

func (m *Viewer) ApplyDisplayPreferences(prefs daemon.UIPreferences) {
	m.previewFlags = transcript.DisplayFlags{AssistantName: prefs.AssistantName, Thinking: prefs.Thinking, Tools: prefs.Tools}
}

func (m *Viewer) SettingsFailed(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	m.notice = text
	return text
}

func (m *Viewer) ListingFailed(err error) string {
	m.Loading = false
	return "Could not load sessions: " + err.Error()
}

func (m *Viewer) ListingLoaded(notice string) tea.Cmd {
	m.Loading = false
	if notice != "" {
		m.notice = notice
	}
	return m.PreviewCmd()
}

func (m *Viewer) ApplyRenameResult(err error) {
	if err != nil {
		m.notice = chrome.OperationError(err, "Could not rename the session: ", "The session name may have changed. Refresh the session list before trying again.")
		return
	}
	m.notice = ""
}

func (m *Viewer) ApplyDeletion(deleted []string, sessions []daemon.Session, active *daemon.Session, result *daemon.DeletionResult) {
	for _, id := range deleted {
		m.ForgetPreview(id)
	}
	m.SetSessions(sessions, active)
	if result != nil && (!result.OK || result.Truncated) {
		m.notice = result.Message
	}
}

// RecentForOpen returns the cached page only when it still describes this
// exact session; a loading, failed, or outdated preview must not seed chat.
func (m *Viewer) RecentForOpen(session daemon.Session) []transcript.Entry {
	preview := m.previews[session.ID]
	if preview == nil || preview.loading || preview.err || preview.stamp != stampOf(session) {
		return nil
	}
	return preview.recent
}

func (m *Viewer) SetSize(width, height int) {
	m.clickedID = ""
	m.listBounds = image.Rectangle{}
	m.filterBounds = image.Rectangle{}
	m.PickerModel.SetSize(width, height)
	m.SearchInput.SetWidth(max(1, width-8))
}

func (m *Viewer) clock() time.Time {
	if m.now == nil {
		return time.Now()
	}
	return m.now()
}

func dateSection(s *daemon.Session, now time.Time) int {
	if s.LastAssistantAt == nil {
		return secEarlier
	}
	t := time.Unix(*s.LastAssistantAt, 0)
	y, mo, d := now.Date()
	midnight := time.Date(y, mo, d, 0, 0, 0, 0, now.Location())
	switch {
	case !t.Before(midnight):
		return secToday
	case !t.Before(midnight.AddDate(0, 0, -6)):
		return secWeek
	}
	return secEarlier
}

// SetSessions keeps the listing the client owns. Until the screen has been
// drawn once it keeps nothing else: the rows it shows (the order, its items,
// the groups) are built when it opens or is drawn (ensure), so a refresh in a
// chat that never opens the screen costs one slice header. Once the rows exist
// they are kept current, since something may be reading them.
func (m *Viewer) SetSessions(sessions []daemon.Session, active *daemon.Session) {
	m.Loading = false
	m.HasActive = active != nil
	m.raw = sessions
	m.active = nil
	if active != nil {
		captured := *active
		m.active = &captured
	}
	m.stale = true
	if !m.first {
		m.ensure()
	}
}

// ensure builds the rows the list draws, once per listing: the order, the
// picker items, and the grouped ranges. The first build picks the session to
// open on; later ones keep the cursor and the highlighted session.
func (m *Viewer) ensure() {
	if !m.stale {
		return
	}
	first := m.first
	m.first, m.stale = false, false
	previous, ok := m.Highlighted()
	m.rebuild()
	target := ""
	switch {
	case first && m.active != nil && !m.archivedIDs[m.active.ID] && !m.ArchiveView:
		target = m.active.ID
	case ok && m.section[previous.ID] != secAction:
		target = previous.ID
	default:
		if i := slices.IndexFunc(m.order, func(s *daemon.Session) bool { return m.section[s.ID] >= secToday }); i >= 0 {
			target = m.order[i].ID
		}
	}
	m.focus(target)
	item, _ := m.Highlighted()
	m.trimExpandedPreview(item.ID)
}

// rebuild orders the listing into sections and refreshes the picker items,
// keeping the search and the highlighted item.
func (m *Viewer) rebuild() {
	highlighted, ok := m.Highlighted()
	slot := m.Cursor
	listed := m.indexSessions()
	now := m.clock()
	clear(m.section)
	ordered := m.collectTopSections(listed, now)
	showArchived := slices.ContainsFunc(m.Filter, func(c daemon.FilterChip) bool { return c.Token == "is:archived" })
	active, rest, archived := m.partitionSessions(listed, now, showArchived)
	m.order = slices.Concat(ordered, active, rest, archived)
	m.Items = m.buildPickerItems(listed, showArchived)
	m.ApplyFilter()
	// A session that left the list (archived, restored, deleted) leaves its
	// slot to the next one rather than sending the cursor to the top.
	if gone := ok && !slices.ContainsFunc(m.Filtered, func(item widgets.PickerItem) bool { return item.ID == highlighted.ID }); gone {
		m.Cursor = max(0, min(slot, len(m.Filtered)-1))
	}
	m.rebuildGroups()
}

func (m *Viewer) indexSessions() []*daemon.Session {
	if m.section == nil {
		m.section = map[string]int{}
	}
	// Session indexes refer to the daemon listing in raw.
	m.sessionIndex = make(map[string]int, len(m.raw))
	for i, session := range m.raw {
		if _, exists := m.sessionIndex[session.ID]; !exists {
			m.sessionIndex[session.ID] = i
		}
	}
	m.archivedIDs = make(map[string]bool)
	for _, session := range m.raw {
		if session.Archived {
			m.archivedIDs[session.ID] = true
		}
	}
	if m.active != nil && m.active.Archived {
		m.archivedIDs[m.active.ID] = true
	}
	// listed is every session the list knows, in the daemon's order, with the
	// active one ahead of it when the recent list does not carry it.
	listed := make([]*daemon.Session, 0, len(m.raw)+1)
	if m.active != nil {
		if _, exists := m.sessionIndex[m.active.ID]; !exists {
			listed = append(listed, m.active)
		}
	}
	for i := range m.raw {
		listed = append(listed, &m.raw[i])
	}
	return listed
}

func (m *Viewer) collectTopSections(listed []*daemon.Session, now time.Time) []*daemon.Session {
	var ordered []*daemon.Session
	for _, s := range listed {
		if s.Pinned && !m.archivedIDs[s.ID] {
			m.section[s.ID] = secPinned
			ordered = append(ordered, s)
		}
	}
	var frequent []*daemon.Session
	for _, s := range listed {
		if _, taken := m.section[s.ID]; !taken && !m.archivedIDs[s.ID] && s.Opens >= frequentMinOpens {
			frequent = append(frequent, s)
		}
	}
	slices.SortStableFunc(frequent, func(a, b *daemon.Session) int {
		return cmp.Compare(b.Opens, a.Opens)
	})
	frequent = frequent[:min(len(frequent), frequentLimit)]
	slices.SortStableFunc(frequent, byWarm(now))
	for _, s := range frequent {
		m.section[s.ID] = secFrequent
		ordered = append(ordered, s)
	}
	return ordered
}

func (m *Viewer) partitionSessions(listed []*daemon.Session, now time.Time, showArchived bool) (active, rest, archived []*daemon.Session) {
	// A session with no reply yet has no date of its own. The daemon lists by
	// activity, so it takes the group of the next older dated session; the
	// session in use is always today's and leads the list.
	dated := make([]int, len(listed))
	older := secEarlier
	for i := len(listed) - 1; i >= 0; i-- {
		if listed[i].LastAssistantAt != nil {
			older = dateSection(listed[i], now)
		}
		dated[i] = older
	}
	for i, s := range listed {
		if m.archivedIDs[s.ID] {
			m.section[s.ID] = secArchived
			if showArchived {
				archived = append(archived, s)
			}
			continue
		}
		if _, taken := m.section[s.ID]; taken {
			continue
		}
		m.section[s.ID] = dated[i]
		if m.active != nil && s.ID == m.active.ID {
			m.section[s.ID] = secToday
			active = []*daemon.Session{s}
			continue
		}
		rest = append(rest, s)
	}
	// Navigation follows the grouping. Within a group warm sessions lead the
	// rest, and the daemon's order holds otherwise.
	warmFirst := byWarm(now)
	slices.SortStableFunc(rest, func(a, b *daemon.Session) int {
		return cmp.Or(cmp.Compare(m.section[a.ID], m.section[b.ID]), warmFirst(a, b))
	})
	return active, rest, archived
}

func (m *Viewer) buildPickerItems(listed []*daemon.Session, showArchived bool) []widgets.PickerItem {
	var items []widgets.PickerItem
	visible := m.order
	if m.ArchiveView {
		visible = listed
	} else {
		items = sessionViewerActions(m.Workspace)
	}
	for _, s := range visible {
		if m.ArchiveView == m.archivedIDs[s.ID] || (!m.ArchiveView && showArchived) {
			items = append(items, widgets.PickerItem{ID: s.ID, Label: chrome.SessionTitle(s.Title), Detail: chrome.SingleLine(s.Workspace + " " + s.Model + " " + s.Provider), Search: []string{s.Workspace}})
		}
	}
	return items
}

// Group ranges index Filtered, so cursor movement and resizing can derive
// physical rows without rebuilding or formatting the rest of the list.
func (m *Viewer) rebuildGroups() {
	m.groups = nil
	clear(m.sectionCounts[:])
	for i, item := range m.Filtered {
		section := m.section[item.ID]
		m.sectionCounts[section]++
		if len(m.groups) == 0 || m.groups[len(m.groups)-1].section != section {
			m.groups = append(m.groups, sessionGroup{section: section, first: i})
		}
		m.groups[len(m.groups)-1].count++
	}
}

// warmFor is how long a session stays active after its last turn: the
// provider's prompt cache has expired by then, and the daemon unloads it.
const warmFor = time.Hour

// warm reports whether the daemon holds the session live and its last turn
// ran within warmFor.
func warm(s daemon.Session, now time.Time) bool {
	return s.Cursor != nil && s.LastAssistantAt != nil && now.Sub(time.Unix(*s.LastAssistantAt, 0)) < warmFor
}

// byWarm orders warm sessions before the rest.
func byWarm(now time.Time) func(a, b *daemon.Session) int {
	return func(a, b *daemon.Session) int {
		switch {
		case warm(*a, now) == warm(*b, now):
			return 0
		case warm(*a, now):
			return -1
		}
		return 1
	}
}

const sessionDeletePrompt = "This permanently deletes the session, its child sessions, and their history. Delete?"

func (m *Viewer) focus(id string) {
	if i := slices.IndexFunc(m.Filtered, func(item widgets.PickerItem) bool { return item.ID == id }); i >= 0 {
		m.Cursor = i
	}
}

func (m *Viewer) session(id string) (daemon.Session, bool) {
	if index, ok := m.sessionIndex[id]; ok {
		return m.raw[index], true
	}
	if m.active != nil && m.active.ID == id {
		return *m.active, true
	}
	return daemon.Session{}, false
}

// favourite reports whether a Filtered index belongs to the leading groups
// (actions, pins, most used) rather than the dated groups.
func (m *Viewer) favourite(i int) bool {
	return i >= 0 && i < len(m.Filtered) && m.section[m.Filtered[i].ID] <= secFrequent
}

// switchGroup jumps between the leading and dated groups.
func (m *Viewer) switchGroup() {
	toFavourites := !m.favourite(m.Cursor)
	first := -1
	for i := range m.Filtered {
		if m.favourite(i) != toFavourites {
			continue
		}
		if first < 0 {
			first = i
		}
		// Prefer a pinned or frequent session over the actions.
		if !toFavourites || m.section[m.Filtered[i].ID] != secAction {
			m.Cursor = i
			return
		}
	}
	if first >= 0 {
		m.Cursor = first
	}
}

// PreferenceMsg requests a single explicit change; the root model owns I/O.
type PreferenceMsg struct {
	ID, Field, ETag string
	Value           bool
}

func (m *Viewer) togglePin() tea.Cmd {
	item, ok := m.Highlighted()
	if !ok || m.section[item.ID] == secAction || m.ArchiveView || m.Saving {
		return nil
	}
	session, _ := m.session(item.ID)
	value := !session.Pinned
	m.Saving = true
	return func() tea.Msg {
		return PreferenceMsg{ID: item.ID, Field: "pinned", Value: value, ETag: session.ETag}
	}
}

type DeleteMsg struct {
	ID        string
	Condition daemon.SessionCondition
}

// FoldersMsg browses sessions by folder, starting from Query.
type FoldersMsg struct{ Query string }

// startRename opens the highlighted session's name for editing, starting
// from the title it shows now.
func (m *Viewer) startRename() {
	item, ok := m.Highlighted()
	s, isSession := m.session(item.ID)
	if !ok || !isSession {
		return
	}
	current := chrome.SessionTitle(s.Title)
	if current == chrome.UntitledSession {
		current = ""
	}
	m.rename.Open(s.ID, current, "Name this session", s.ETag)
}

func (m *Viewer) toggleArchive() tea.Cmd {
	item, ok := m.Highlighted()
	if !ok || m.section[item.ID] == secAction || m.Saving {
		return nil
	}
	value := !m.archivedIDs[item.ID]
	session, _ := m.session(item.ID)
	m.Saving = true
	return func() tea.Msg {
		return PreferenceMsg{ID: item.ID, Field: "archived", Value: value, ETag: session.ETag}
	}
}

func (m *Viewer) OpenArchive() { m.setArchive(true) }

func (m *Viewer) CloseArchive() { m.setArchive(false) }

// setArchive enters or leaves the archive view, which always drops the
// delete confirmation and the search.
func (m *Viewer) setArchive(open bool) {
	m.ArchiveView = open
	m.confirm.Dismiss()
	m.SearchInput.SetValue("")
	m.search.stop()
	m.Found = nil
	m.filterMenu = false
	if !open {
		m.SyncChips()
	}
	m.stale = true
	m.ensure()
	m.Cursor = 0
	if !open {
		m.focus("archive")
	}
	item, _ := m.Highlighted()
	m.trimExpandedPreview(item.ID)
}

func (m *Viewer) ForgetPreview(id string) {
	delete(m.previews, id)
	m.confirm.Dismiss()
}

// Init is the sessions screen opening: it builds the rows it draws.
func (m *Viewer) Init() tea.Cmd {
	m.clickedID = ""
	m.ensure()
	return m.PickerModel.Init()
}

func (m *Viewer) Update(msg tea.Msg) (Viewer, tea.Cmd) {
	next, cmd := m.update(msg)
	search := next.followSearch(msg)
	return next, tea.Batch(cmd, search)
}

func (m *Viewer) update(msg tea.Msg) (Viewer, tea.Cmd) {
	m.ensure()
	before, _ := m.Highlighted()
	var handled bool
	var cmd tea.Cmd
	switch typed := msg.(type) {
	case tea.MouseClickMsg:
		*m, msg, cmd, handled = m.handleMouseClick(typed, before)
		if handled {
			return *m, cmd
		}
	case tea.MouseWheelMsg:
		m.clickedID = ""
		*m, msg, cmd, handled = m.handleMouseWheel(typed, before)
		if handled {
			return *m, cmd
		}
	case tea.KeyPressMsg, tea.BlurMsg:
		m.clickedID = ""
	}
	switch msg := msg.(type) {
	case PreviewMsg:
		return m.handlePreviewMsg(msg)
	case SearchDueMsg:
		cmd := m.handleSearchDue(msg)
		return *m, cmd
	case SearchMsg:
		cmd := m.handleSearchMsg(msg)
		return *m, cmd
	case sessionPreviewTickMsg:
		if item, ok := m.Highlighted(); ok && item.ID == msg.ID {
			return *m, m.fetchPreview(msg.ID)
		}
		return *m, nil
	case tea.KeyPressMsg:
		if next, keyCmd, done := m.handleKeyPress(msg, before); done {
			return next, keyCmd
		}
	}
	return m.updatePicker(msg, before)
}

func (m *Viewer) handleMouseClick(click tea.MouseClickMsg, before widgets.PickerItem) (Viewer, tea.Msg, tea.Cmd, bool) {
	if click.Button != tea.MouseLeft || m.rename.Active() || m.confirm.Asking() {
		m.clickedID = ""
		return *m, nil, nil, true
	}
	if m.clickFilterChip(click.X, click.Y) {
		return *m, nil, nil, true
	}
	if next, cmd, handled := m.clickSuggestions(click); handled {
		return next, nil, cmd, true
	}
	return m.clickListRow(click, before)
}

func (m *Viewer) clickFilterChip(x, y int) bool {
	token := m.filterChipAt(x, y)
	if token == "" {
		return false
	}
	for i, item := range daemon.SessionFilterOptions() {
		if item.Token == token {
			m.filterMenu, m.suggestIdx, m.clickedID = true, i, ""
			return true
		}
	}
	return false
}

func (m *Viewer) clickSuggestions(click tea.MouseClickMsg) (Viewer, tea.Cmd, bool) {
	_, _, suggestions := m.suggestions()
	if !m.filterMenu && len(suggestions) == 0 {
		return *m, nil, false
	}
	key := tea.KeyEscape
	if image.Pt(click.X, click.Y).In(m.suggestionBounds) {
		m.suggestIdx = m.suggestionFirst + click.Y - m.suggestionBounds.Min.Y
		key = tea.KeyTab
		if m.filterMenu {
			key = tea.KeySpace
		}
	}
	next, cmd := m.update(tea.KeyPressMsg{Code: key})
	return next, cmd, true
}

func (m *Viewer) clickListRow(click tea.MouseClickMsg, before widgets.PickerItem) (Viewer, tea.Msg, tea.Cmd, bool) {
	if !image.Pt(click.X, click.Y).In(m.listBounds) {
		m.clickedID = ""
		return *m, nil, nil, true
	}
	row := click.Y - m.listBounds.Min.Y
	if row >= len(m.visibleRows) {
		return *m, nil, nil, true
	}
	id := m.visibleRows[row].id
	// Use the painted ID even if a listing refresh reordered the rows.
	m.focus(id)
	item, ok := m.Highlighted()
	if id == "" || !ok || item.ID != id {
		m.clickedID = ""
		return *m, nil, nil, true
	}
	now := time.Now()
	open := id == before.ID && m.clickedID == id && now.Sub(m.clickedAt) <= 500*time.Millisecond
	m.clickedID, m.clickedAt = id, now
	if !open {
		cmd := m.previewAfter(before.ID)
		return *m, nil, cmd, true
	}
	m.clickedID = ""
	return *m, tea.KeyPressMsg{Code: tea.KeyEnter}, nil, false
}

func (m *Viewer) handleMouseWheel(wheel tea.MouseWheelMsg, before widgets.PickerItem) (Viewer, tea.Msg, tea.Cmd, bool) {
	step, key := 1, tea.KeyUp
	if wheel.Button == tea.MouseWheelDown {
		step, key = -1, tea.KeyDown
	} else if wheel.Button != tea.MouseWheelUp {
		return *m, nil, nil, true
	}
	if m.canScrollPreview(wheel.X, wheel.Y) {
		return *m, nil, m.scrollPreview(before.ID, step), true
	}
	return *m, tea.KeyPressMsg{Code: key}, nil, false
}

func (m *Viewer) canScrollPreview(x, y int) bool {
	if m.filterMenu || m.confirm.Asking() || m.rename.Active() {
		return false
	}
	_, _, suggestions := m.suggestions()
	return len(suggestions) == 0 && image.Pt(x, y).In(m.detailBounds)
}

func (m *Viewer) scrollPreview(sessionID string, step int) tea.Cmd {
	preview := m.previews[sessionID]
	if preview == nil {
		return nil
	}
	if step > 0 {
		preview.offset = min(preview.maxOffset, preview.offset+3)
	} else if preview.offset > 0 {
		preview.offset = max(0, preview.offset-3)
	}
	if step > 0 && preview.offset == preview.maxOffset && preview.older != "" && preview.request == nil && m.Fetch != nil {
		return m.readPreview(sessionID, preview, preview.older)
	}
	return nil
}

func (m *Viewer) handlePreviewMsg(msg PreviewMsg) (Viewer, tea.Cmd) {
	c := m.previews[msg.ID]
	if c == nil || c.request != msg.request || msg.request == nil {
		return *m, nil
	}
	c.request = nil
	s, ok := m.session(msg.ID)
	if !ok || stampOf(s) != c.stamp {
		delete(m.previews, msg.ID)
		cmd := m.PreviewCmd()
		return *m, cmd
	}
	c.loading = false
	older := msg.request.older != ""
	if msg.Err != nil {
		c.olderFailed = older
		c.err = !older
		return *m, nil
	}
	page := msg.page
	c.older = page.Older
	if c.older == msg.request.older {
		c.older = ""
	}
	c.events = slices.Concat(page.Events, c.events)
	entries, tail := transcript.ReplayTranscript(c.events, "albedo")
	if s.Status.Idle && tail != nil {
		entries = append(entries, tail.RecoveredSignoff()...)
	}
	if !older {
		c.recent = entries
	}
	c.entries = entries
	c.width = 0
	if c.older == "" {
		c.events = nil
	}
	return *m, nil
}

func (m *Viewer) handleKeyPress(msg tea.KeyPressMsg, before widgets.PickerItem) (Viewer, tea.Cmd, bool) {
	if m.rename.Active() {
		return *m, m.rename.Key(msg), true
	}
	if m.confirm.Asking() {
		return m.handleConfirmKey(msg)
	}
	if m.ArchiveView && msg.String() == "esc" {
		m.CloseArchive()
		return *m, nil, true
	}
	if !m.ArchiveView && msg.String() == "ctrl+t" {
		m.filterMenu = !m.filterMenu
		m.suggestIdx = 0
		return *m, nil, true
	}
	if m.filterMenu && !m.ArchiveView {
		if next, cmd, done := m.handleFilterMenuKey(msg, before); done {
			return next, cmd, true
		}
	}
	if !m.ArchiveView && msg.String() == "backspace" && m.SearchInput.Value() == "" && len(m.typedOrder) > 0 {
		last := m.typedOrder[len(m.typedOrder)-1]
		m.typedOrder = m.typedOrder[:len(m.typedOrder)-1]
		m.typed = m.typed.ClearField(last)
		m.SyncChips()
		m.ApplyFilter()
		m.rebuildGroups()
		cmd := m.previewAfter(before.ID)
		return *m, cmd, true
	}
	if next, cmd, done := m.handleSuggestionKey(msg, before); done {
		return next, cmd, true
	}
	return m.handleShortcutKey(msg, before)
}

func (m *Viewer) handleConfirmKey(msg tea.KeyPressMsg) (Viewer, tea.Cmd, bool) {
	if !m.confirm.Key(msg) {
		return *m, nil, true
	}
	id := m.confirm.Target
	m.confirm.Dismiss()
	s, _ := m.session(id)
	return *m, func() tea.Msg {
		return DeleteMsg{ID: id, Condition: daemon.SessionCondition{ETag: s.ETag, FamilyRevision: s.FamilyRevision}}
	}, true
}

func (m *Viewer) handleFilterMenuKey(msg tea.KeyPressMsg, before widgets.PickerItem) (Viewer, tea.Cmd, bool) {
	items := daemon.SessionFilterOptions()
	idx := max(0, min(m.suggestIdx, len(items)-1))
	switch msg.String() {
	case "up", "ctrl+p", "shift+tab":
		m.suggestIdx = (idx - 1 + len(items)) % len(items)
		return *m, nil, true
	case "down", "ctrl+n", "tab":
		m.suggestIdx = (idx + 1) % len(items)
		return *m, nil, true
	case "esc":
		m.filterMenu = false
		return *m, nil, true
	case " ", "space", "enter":
		m.toggleMenuToken(items[idx].Token)
		if msg.String() == "enter" {
			m.filterMenu = false
		}
		m.ApplyFilter()
		m.rebuildGroups()
		cmd := m.previewAfter(before.ID)
		return *m, cmd, true
	default:
		m.filterMenu = false
		return *m, nil, false
	}
}

func (m *Viewer) handleSuggestionKey(msg tea.KeyPressMsg, before widgets.PickerItem) (Viewer, tea.Cmd, bool) {
	start, end, items := m.suggestions()
	if len(items) == 0 {
		return *m, nil, false
	}
	switch msg.String() {
	case "tab":
		idx := max(0, min(m.suggestIdx, len(items)-1))
		m.promoteToken(items[idx].Token, start, end)
		m.suggestIdx = 0
		m.suggestDismissed = ""
		m.ApplyFilter()
		m.rebuildGroups()
		cmd := m.previewAfter(before.ID)
		return *m, cmd, true
	case "shift+tab":
		m.suggestIdx = (m.suggestIdx + 1) % len(items)
		return *m, nil, true
	case "esc":
		m.suggestDismissed = m.SearchInput.Value()
		return *m, nil, true
	}
	return *m, nil, false
}

func (m *Viewer) handleShortcutKey(msg tea.KeyPressMsg, before widgets.PickerItem) (Viewer, tea.Cmd, bool) {
	switch key := msg.String(); {
	case (key == "ctrl+d" || key == "ctrl+x") && m.ArchiveView:
		if item, ok := m.Highlighted(); ok {
			m.confirm.Ask("delete", item.ID, "delete", sessionDeletePrompt)
		}
		return *m, nil, true
	case key == "ctrl+a":
		return *m, m.toggleArchive(), true
	case key == "ctrl+s":
		return *m, m.togglePin(), true
	case key == "ctrl+r":
		m.startRename()
		return *m, nil, true
	case m.isFolderShortcut(msg, key):
		// A path or @host typed into an empty search opens the folder picker.
		query := msg.Text
		return *m, func() tea.Msg { return FoldersMsg{Query: query} }, true
	case m.isGroupSwitchKey(key):
		m.switchGroup()
		return *m, m.previewAfter(before.ID), true
	}
	return *m, nil, false
}

func (m *Viewer) isFolderShortcut(msg tea.KeyPressMsg, key string) bool {
	if m.ArchiveView {
		return false
	}
	if key == "ctrl+f" {
		return true
	}
	return m.SearchInput.Value() == "" && (msg.Text == "~" || msg.Text == "/" || msg.Text == "@")
}

func (m *Viewer) isGroupSwitchKey(key string) bool {
	if key == "tab" || key == "shift+tab" {
		return true
	}
	return (key == "left" || key == "right") && m.SearchInput.Value() == ""
}

func (m *Viewer) updatePicker(msg tea.Msg, before widgets.PickerItem) (Viewer, tea.Cmd) {
	query := m.SearchInput.Value()
	picker, cmd := m.PickerModel.Update(msg)
	m.PickerModel = picker
	if m.SearchInput.Value() != query {
		m.suggestIdx = 0
		m.suggestDismissed = ""
		if !m.ArchiveView {
			if clean, promoted, order, changed := daemon.ExtractCompletedTokens(m.SearchInput.Value()); changed {
				m.typed = m.typed.Over(promoted)
				for _, field := range order {
					m.recordOrder(field, true)
				}
				m.SearchInput.SetValue(clean)
				m.SearchInput.CursorEnd()
				m.ApplyFilter()
			}
			m.SyncChips()
		}
		m.rebuildGroups()
	}
	preview := m.previewAfter(before.ID)
	return *m, tea.Batch(cmd, preview)
}

// TypedFilter returns the filter chips currently toggled or completed on the viewer.
func (m *Viewer) TypedFilter() daemon.SessionFilter { return m.typed }

func (m *Viewer) recordOrder(field int, add bool) {
	m.typedOrder = slices.DeleteFunc(m.typedOrder, func(f int) bool { return f == field })
	if add {
		m.typedOrder = append(m.typedOrder, field)
	}
}

func (m *Viewer) savedFilter() daemon.SessionFilter {
	if m.saved != nil {
		return m.saved()
	}
	_, filter := daemon.ParseSessionQuery(DefaultFilter)
	return filter
}

// AppliedFilter is the filter the start screen lists under: the saved one,
// each field replaced by the tokens typed in the search, and those typed tokens.
func (m *Viewer) AppliedFilter() (filter, typed daemon.SessionFilter) {
	text, inline := daemon.ParseSessionQuery(m.SearchInput.Value())
	typed = m.typed.Over(inline)
	return daemon.AppliedFilter(m.savedFilter(), typed, text), typed
}

func (m *Viewer) SyncChips() (filter, typed daemon.SessionFilter) {
	filter, typed = m.AppliedFilter()
	m.Filter = filter.Chips(typed)
	return filter, typed
}

func (m *Viewer) toggleMenuToken(token string) {
	query := m.SearchInput.Value()
	if clean, inline, order, changed := daemon.ExtractCompletedTokens(query + " "); changed {
		m.typed = m.typed.Over(inline)
		for _, field := range order {
			m.recordOrder(field, true)
		}
		m.SearchInput.SetValue(strings.TrimSpace(clean))
	}
	text, inline := daemon.ParseSessionQuery(m.SearchInput.Value())
	next, field, added := m.typed.ToggleToken(token, daemon.InheritedDefaults(m.savedFilter(), m.typed.Over(inline), text))
	m.typed = next
	m.recordOrder(field, added)
	m.SyncChips()
}

func (m *Viewer) promoteToken(token string, start, end int) {
	next, field, ok := m.typed.SetToken(token)
	if !ok {
		return
	}
	m.typed = next
	m.recordOrder(field, true)
	cleaned, pos := daemon.RemoveSessionSpan(m.SearchInput.Value(), start, end)
	m.SearchInput.SetValue(cleaned)
	m.SearchInput.SetCursor(pos)
	m.SyncChips()
}

func (m *Viewer) suggestions() (int, int, []daemon.FilterSuggestion) {
	if m.ArchiveView || m.SearchInput.Value() == m.suggestDismissed {
		return 0, 0, nil
	}
	return daemon.SuggestSessionTokensAt(m.SearchInput.Value(), m.SearchInput.Position())
}

// previewAfter schedules a preview once the highlight moves to a new row.
func (m *Viewer) previewAfter(before string) tea.Cmd {
	item, ok := m.Highlighted()
	if ok && item.ID == before {
		return nil
	}
	if c := m.previews[item.ID]; ok && c != nil && c.err {
		delete(m.previews, item.ID)
	}
	return m.PreviewCmd()
}

// PreviewCmd requests the highlighted session's preview after a short pause,
// so scrolling through the list does not fire a request per row.
func (m *Viewer) PreviewCmd() tea.Cmd {
	m.ensure()
	item, ok := m.Highlighted()
	m.trimExpandedPreview(item.ID)
	if !ok || m.Fetch == nil || m.fresh(item.ID) {
		return nil
	}
	id := item.ID
	return tea.Tick(screenstate.PreviewDebounce, func(time.Time) tea.Msg { return sessionPreviewTickMsg{ID: id} })
}

func (m *Viewer) fresh(id string) bool {
	s, ok := m.session(id)
	if !ok {
		return true // actions have no transcript
	}
	c := m.previews[id]
	return c != nil && c.stamp == stampOf(s)
}

func stampOf(s daemon.Session) previewStamp {
	var activity int64
	if s.ActivityAt != nil {
		activity = *s.ActivityAt
	} else if s.LastAssistantAt != nil {
		activity = *s.LastAssistantAt * 1000
	}
	return previewStamp{activity: activity, count: s.TranscriptCount}
}

func (m *Viewer) fetchPreview(id string) tea.Cmd {
	s, ok := m.session(id)
	if !ok || m.Fetch == nil || m.fresh(id) {
		return nil
	}
	if m.previews == nil {
		m.previews = map[string]*cachedPreview{}
	}
	c := &cachedPreview{stamp: stampOf(s), loading: true}
	m.previews[id] = c
	return m.readPreview(id, c, "")
}

// A long scroll grows only the active session's preview. Keep the usual
// one-page cache for other sessions, and invalidate any pending prepend.
func (m *Viewer) trimExpandedPreview(keep string) {
	if m.expandedID != "" && m.expandedID != keep {
		delete(m.previews, m.expandedID)
		m.expandedID = ""
	}
}

func (m *Viewer) readPreview(id string, c *cachedPreview, older string) tea.Cmd {
	if older != "" {
		m.trimExpandedPreview(id)
		m.expandedID = id
	}
	req := &previewRequest{older: older}
	c.request = req
	c.olderFailed = false
	c.expanded = older != ""
	fetch := m.Fetch
	return func() tea.Msg {
		page, err := fetch(id, older)
		return PreviewMsg{ID: id, request: req, page: page, Err: err}
	}
}
