package tui

import (
	"cmp"
	"context"
	"image"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/daemon"

	"albedo/cli/internal/tui/chrome"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
)

// WorkspaceRetry is a turn refused because the session's folder had gone
// missing; it goes out again once the session moves.
type WorkspaceRetry struct {
	Missing  string
	Prompt   string
	Images   []daemon.ImageAttachment
	Pastes   []string
	Continue bool
}

// FolderMovedMsg is the daemon's answer to moving a session.
type FolderMovedMsg struct {
	Err       error
	Retry     *WorkspaceRetry
	Location  *daemon.Location
	Session   *daemon.Session
	SessionID string
	Workspace string
}

type FolderPickerCancelMsg struct{}

// FolderOpenSessionMsg opens a session picked from a folder's preview.
type FolderOpenSessionMsg struct{ Session daemon.Session }

// FolderNewSessionMsg starts a session in a folder picked while browsing.
type FolderNewSessionMsg struct{ Workspace string }

type folderListMsg struct {
	Err  error
	Path string
	List daemon.FolderList
	Gen  int64
}

type folderRepoMsg struct {
	Repo *daemon.Repo
	Path string
	Gen  int64
}

type folderPreviewMsg struct {
	Err     error
	Path    string
	Preview daemon.FolderPreview
	Gen     int64
}

type folderPreviewTickMsg struct {
	Path string
	Gen  int64
}

type hostsMsg struct {
	Err   error
	Hosts []daemon.KnownHost
	Gen   int64
}

// hostStatusMsg is a host's probe as the daemon answered it; Warmed marks
// the answer to warming it, which has always settled.
type hostStatusMsg struct {
	Err    error
	Status daemon.HostStatus
	Host   string
	Gen    int64
	Warmed bool
}

type hostPollMsg struct {
	Host string
	Gen  int64
}

// connectTickMsg advances the connecting face; Gen is the picker's, so a
// closed picker's tick never speeds up the next one.
type connectTickMsg struct{ Gen int64 }

type hostSignedInMsg struct {
	Err  error
	Host string
	Gen  int64
}

type folderSessionsMsg struct {
	Err      error
	Sessions []daemon.Session
	Gen      int64
}

const (
	// queryRecent filters the recent folders, and offers hosts the text
	// starts.
	queryRecent queryKind = iota
	// queryHosts completes a [user@]host before its colon.
	queryHosts
	// queryListing lists a folder, here or on a host.
	queryListing
)

// folderRow is one folder in the picker's list.
type folderRow struct {
	age        *int64
	path, name string
	// host labels a remote folder's host.
	host string
	// hostKey is the [user@]host a remote row is reached through.
	hostKey string
	// source is where a host row's host is known from: recent or config.
	source  string
	matched []int
	// recent rows show where the folder is beside its name.
	recent bool
	// repo says the folder may be in a repository worth asking about.
	repo bool
	// hostRow is a host to complete, not a folder.
	hostRow bool
}

type cachedFolderPreview struct {
	daemon.FolderPreview

	loading, err bool
}

// FolderPicker moves a session to another folder: recent workspaces, or a
// typed path listed through the daemon, beside a preview of the highlighted
// folder. Browsing, from the sessions view, it starts a session in the
// folder instead. Either way → steps into the folder's sessions to open one.
type FolderPicker struct {
	// session is the one being moved; browsing, only its workspace is set.
	session     daemon.Session
	readCtx     context.Context
	src         folderSource
	cancelReads context.CancelFunc
	Tick        TickFunc
	asked       map[string]bool
	retry       *WorkspaceRetry
	previews    map[string]*cachedFolderPreview
	repos       map[string]*daemon.Repo
	listings    map[string]*folderListMsg
	// homes are the folders ~ names: the daemon's under "", a remote
	// host's under its [user@]host, as listings and probes report them.
	homes map[string]string
	// labels are how hosts read, by [user@]host; aliases name the host a
	// typed one turned out to be.
	labels  map[string]string
	aliases map[string]string
	// probes are hosts' reachability, warmed once each per picker.
	probes map[string]daemon.HostStatus
	warmed map[string]bool
	// Session failures survive query edits; a reopened picker rejects the old load.
	listHits                 map[int]int
	sessionHits              map[int]string
	sessionsError            string
	section                  string
	listed                   string
	notice                   string
	hosts                    []daemon.KnownHost
	sessions                 []daemon.Session
	zoxide                   map[string][]string
	rows                     []folderRow
	input                    textinput.Model
	listBounds, detailBounds image.Rectangle
	sessionsGeneration       int64
	Width, Height            int
	cursor                   int
	sessionCursor            int
	// frame animates the face beside a host still connecting; ticking is
	// whether its next tick is already on its way.
	frame           int
	browse          bool
	sessionsLoading bool
	moving          bool
	// inSessions moves the cursor through the highlighted folder's sessions.
	inSessions bool
	ticking    bool
}

func NewFolderPicker(src folderSource, session daemon.Session, retry *WorkspaceRetry) FolderPicker {
	ti := chrome.NewTextInput()
	ti.Prompt = ""
	ti.Placeholder = "Type a path, host:path, or @host"
	st := ti.Styles()
	st.Focused.Placeholder, st.Blurred.Placeholder = chrome.DefaultStyles.Faint, chrome.DefaultStyles.Faint
	ti.SetStyles(st)
	ti.Focus()
	readCtx, cancelReads := context.WithCancel(context.Background())
	m := FolderPicker{
		readCtx:            readCtx,
		cancelReads:        cancelReads,
		input:              ti,
		session:            session,
		retry:              retry,
		src:                src,
		zoxide:             map[string][]string{},
		Tick:               tea.Tick,
		listings:           map[string]*folderListMsg{},
		repos:              map[string]*daemon.Repo{},
		asked:              map[string]bool{},
		previews:           map[string]*cachedFolderPreview{},
		homes:              map[string]string{},
		labels:             map[string]string{},
		aliases:            map[string]string{},
		probes:             map[string]daemon.HostStatus{},
		warmed:             map[string]bool{},
		sessionsLoading:    true,
		sessionsGeneration: int64(nextPageGeneration()),
	}
	m.rebuild()
	return m
}

// NewFolderBrowser picks a folder to start a session in or to open one of
// its sessions, starting from query.
func NewFolderBrowser(src folderSource, workspace, query string) FolderPicker {
	m := NewFolderPicker(src, daemon.Session{Workspace: workspace}, nil)
	m.browse = true
	m.setQuery(query)
	return m
}

func (m *FolderPicker) SetSize(width, height int) {
	m.Width, m.Height = width, height
	m.input.SetWidth(max(1, width-8))
}

func (m *FolderPicker) Close() {
	if m.cancelReads != nil {
		m.cancelReads()
	}
	m.sessionsGeneration = int64(nextPageGeneration())
}

func (m *FolderPicker) Init() tea.Cmd {
	return tea.Batch(m.loadSessionsCmd(), m.loadHostsCmd(), m.fetch(), m.previewCmd(), m.zoxideCmd())
}

func (m *FolderPicker) Update(msg tea.Msg) (FolderPicker, tea.Cmd) {
	switch msg := msg.(type) {
	case zoxideTickMsg:
		if msg.Gen != m.sessionsGeneration {
			return *m, nil
		}
		if msg.Query != m.input.Value() {
			delete(m.asked, "zoxide:"+msg.Query)
			return *m, nil
		}
		ctx, gen, query := m.readCtx, m.sessionsGeneration, msg.Query
		return *m, func() tea.Msg {
			return zoxideFoldersMsg{Gen: gen, Query: query, Paths: queryZoxide(ctx, query)}
		}
	case zoxideFoldersMsg:
		if msg.Gen != m.sessionsGeneration {
			return *m, nil
		}
		m.zoxide[msg.Query] = msg.Paths
		if msg.Query == m.input.Value() {
			m.rebuild()
		}
	case tea.MouseClickMsg:
		return m.handleMouseClick(msg)
	case tea.MouseWheelMsg:
		return m.handleMouseWheel(msg)
	case folderSessionsMsg:
		return m.handleSessionsMsg(msg)
	case hostsMsg:
		return m.handleHostsMsg(msg)
	case hostPollMsg, hostStatusMsg, connectTickMsg, hostSignedInMsg,
		folderListMsg, folderRepoMsg, folderPreviewMsg, folderPreviewTickMsg:
		return m.handleAsyncMsg(msg)
	case tea.KeyPressMsg:
		return m.handleKey(msg)
	case tea.PasteMsg:
		return m.typed(msg)
	}
	return *m, m.follow()
}

func (m *FolderPicker) handleMouseClick(msg tea.MouseClickMsg) (FolderPicker, tea.Cmd) {
	if msg.Button != tea.MouseLeft || m.moving {
		return *m, nil
	}
	pt := image.Pt(msg.X, msg.Y)
	switch {
	case pt.In(m.listBounds):
		if i, ok := m.listHits[pt.Y-m.listBounds.Min.Y]; ok && i < len(m.rows) {
			m.inSessions = false
			m.cursor = i
			return *m, m.follow()
		}
	case pt.In(m.detailBounds):
		id := m.sessionHits[pt.Y-m.detailBounds.Min.Y]
		row, _ := m.highlighted()
		if i := slices.IndexFunc(m.sessionsFor(row), func(s daemon.Session) bool { return s.ID == id && id != "" }); i >= 0 {
			m.inSessions, m.sessionCursor = true, i
		}
	}
	return *m, nil
}

func (m *FolderPicker) handleMouseWheel(msg tea.MouseWheelMsg) (FolderPicker, tea.Cmd) {
	d := 1
	if msg.Button == tea.MouseWheelUp {
		d = -1
	} else if msg.Button != tea.MouseWheelDown {
		return *m, nil
	}
	if m.moving {
		return *m, nil
	}
	if image.Pt(msg.X, msg.Y).In(m.detailBounds) {
		row, _ := m.highlighted()
		if n := len(m.sessionsFor(row)); n > 0 {
			if !m.inSessions {
				m.sessionCursor = 0
			} else {
				m.sessionCursor = min(n-1, max(0, m.sessionCursor+d))
			}
			m.inSessions = true
		}
		return *m, nil
	}
	m.inSessions = false
	key := tea.KeyDown
	if d < 0 {
		key = tea.KeyUp
	}
	return m.Update(tea.KeyPressMsg{Code: key})
}

func (m *FolderPicker) handleSessionsMsg(msg folderSessionsMsg) (FolderPicker, tea.Cmd) {
	if msg.Gen != m.sessionsGeneration {
		return *m, nil
	}
	m.sessionsLoading = false
	if msg.Err != nil {
		m.sessionsError = msg.Err.Error()
		return *m, nil
	}
	m.sessionsError = ""
	m.sessions, m.inSessions = msg.Sessions, false
	for _, s := range m.sessions {
		if host, _ := daemon.SplitLocation(s.Workspace); host != "" && m.labels[host] == "" {
			m.labels[host] = sessionHost(s)
		}
	}
	if parseQuery(m.input.Value()).kind != queryListing {
		m.cursor = -1 // nothing was there to pick yet
		m.rebuild()
	}
	return *m, m.follow()
}

func (m *FolderPicker) handleHostsMsg(msg hostsMsg) (FolderPicker, tea.Cmd) {
	if msg.Gen != m.sessionsGeneration || msg.Err != nil {
		return *m, nil // a daemon without the list still has the sessions' hosts
	}
	m.hosts = msg.Hosts
	for _, h := range m.hosts {
		if h.Label != "" {
			m.labels[h.Host] = h.Label
		}
	}
	if parseQuery(m.input.Value()).kind != queryListing {
		m.rebuild()
	}
	return *m, m.follow()
}

func (m *FolderPicker) handleAsyncMsg(msg tea.Msg) (FolderPicker, tea.Cmd) {
	switch msg := msg.(type) {
	case hostPollMsg:
		return m.handleHostPollMsg(msg)
	case hostStatusMsg:
		if msg.Gen != m.sessionsGeneration {
			return *m, nil
		}
		return *m, m.probed(msg)
	case connectTickMsg:
		if msg.Gen != m.sessionsGeneration {
			return *m, nil
		}
		m.ticking = false
		m.frame++
		return *m, m.tick()
	case hostSignedInMsg:
		return m.handleHostSignedInMsg(msg)
	case folderListMsg:
		return m.handleFolderListMsg(msg)
	case folderRepoMsg:
		if msg.Gen == m.sessionsGeneration {
			m.repos[msg.Path] = msg.Repo
		}
	case folderPreviewMsg:
		m.handleFolderPreviewMsg(msg)
	case folderPreviewTickMsg:
		return m.handleFolderPreviewTickMsg(msg)
	}
	return *m, nil
}

func (m *FolderPicker) handleHostPollMsg(msg hostPollMsg) (FolderPicker, tea.Cmd) {
	if msg.Gen != m.sessionsGeneration || m.probe(msg.Host).State != "warming" {
		return *m, nil
	}
	src, ctx, gen, host := m.src, m.readCtx, m.sessionsGeneration, msg.Host
	return *m, func() tea.Msg {
		status, err := src.Host(ctx, host)
		return hostStatusMsg{Gen: gen, Host: host, Status: status, Err: err}
	}
}

func (m *FolderPicker) handleHostSignedInMsg(msg hostSignedInMsg) (FolderPicker, tea.Cmd) {
	if msg.Gen != m.sessionsGeneration {
		return *m, nil
	}
	if msg.Err != nil {
		m.notice = "Signing in to " + m.labelOf(msg.Host) + " failed: " + msg.Err.Error()
		return *m, nil
	}
	m.warmed[msg.Host], m.warmed[m.canonical(msg.Host)] = false, false
	return *m, m.warm(msg.Host)
}

func (m *FolderPicker) handleFolderListMsg(msg folderListMsg) (FolderPicker, tea.Cmd) {
	if msg.Gen != m.sessionsGeneration {
		return *m, nil
	}
	m.listings[msg.Path] = &msg
	if msg.Err == nil {
		m.learnHome(msg.Path, msg.List)
	}
	if msg.Path == m.listed {
		m.rebuild()
	}
	return *m, m.follow()
}

func (m *FolderPicker) handleFolderPreviewMsg(msg folderPreviewMsg) {
	if msg.Gen != m.sessionsGeneration {
		return
	}
	if cached := m.previews[msg.Path]; cached != nil {
		cached.loading, cached.err = false, msg.Err != nil
		cached.FolderPreview = msg.Preview
	}
}

func (m *FolderPicker) handleFolderPreviewTickMsg(msg folderPreviewTickMsg) (FolderPicker, tea.Cmd) {
	if msg.Gen != m.sessionsGeneration {
		return *m, nil
	}
	if row, ok := m.highlighted(); ok && row.path == msg.Path {
		return *m, m.fetchPreview(msg.Path)
	}
	return *m, nil
}

func (m *FolderPicker) handleKey(msg tea.KeyPressMsg) (FolderPicker, tea.Cmd) {
	if m.moving {
		return *m, nil
	}
	if msg.String() == "ctrl+r" && m.sessionsError != "" {
		return m.retrySessions()
	}
	if m.inSessions {
		if cmd, done := m.sessionKey(msg); done {
			return *m, cmd
		}
	}
	switch msg.String() {
	case "esc", "ctrl+c", "ctrl+d":
		return *m, func() tea.Msg { return FolderPickerCancelMsg{} }
	}
	return m.handleListKey(msg)
}

func (m *FolderPicker) retrySessions() (FolderPicker, tea.Cmd) {
	if m.sessionsLoading {
		return *m, nil
	}
	m.sessionsLoading = true
	return *m, m.loadSessionsCmd()
}

func (m *FolderPicker) handleListKey(msg tea.KeyPressMsg) (FolderPicker, tea.Cmd) {
	switch msg.String() {
	case "ctrl+l":
		if row, ok := m.highlighted(); ok && m.probe(row.hostKey).State == "needs_auth" {
			return *m, m.signIn(row.hostKey)
		}
	case "up", "ctrl+p":
		m.cursor = max(0, m.cursor-1)
	case "down", "ctrl+n":
		m.cursor = max(0, min(len(m.rows)-1, m.cursor+1))
	case "tab":
		m.completeHighlightedRow()
	case "shift+tab":
		m.setQuery(m.parentQuery())
	case "right":
		return m.enterSessionsOrType(msg)
	case "enter":
		return m.activateHighlightedRow()
	default:
		return m.typed(msg)
	}
	return *m, m.follow()
}

func (m *FolderPicker) completeHighlightedRow() {
	row, ok := m.highlighted()
	if !ok {
		return
	}
	if row.hostRow {
		m.setQuery(row.path)
		return
	}
	m.setQuery(m.homed(row.path) + "/")
}

func (m *FolderPicker) enterSessionsOrType(msg tea.KeyPressMsg) (FolderPicker, tea.Cmd) {
	row, _ := m.highlighted()
	if m.input.Position() < len([]rune(m.input.Value())) || len(m.sessionsFor(row)) == 0 {
		return m.typed(msg)
	}
	m.inSessions, m.sessionCursor = true, 0
	return *m, m.follow()
}

func (m *FolderPicker) activateHighlightedRow() (FolderPicker, tea.Cmd) {
	if row, ok := m.highlighted(); ok && row.hostRow {
		m.setQuery(row.path)
		return *m, m.follow()
	}
	return *m, m.move()
}

// follow asks for what the list now shows: the listing, repositories and
// the preview, and warms the hosts it reaches.
func (m *FolderPicker) follow() tea.Cmd {
	return tea.Batch(m.fetch(), m.previewCmd(), m.warmShown(), m.zoxideCmd())
}

// hostPollEvery is how often a warming host is asked again.
const hostPollEvery = 750 * time.Millisecond

// sessionKey moves through the highlighted folder's sessions; done is false
// for a key that leaves them for the folder list, which then handles it.
func (m *FolderPicker) sessionKey(msg tea.KeyPressMsg) (cmd tea.Cmd, done bool) {
	row, _ := m.highlighted()
	sessions := m.sessionsFor(row)
	switch msg.String() {
	case "up", "ctrl+p":
		m.sessionCursor = max(0, m.sessionCursor-1)
	case "down", "ctrl+n":
		m.sessionCursor = max(0, min(len(sessions)-1, m.sessionCursor+1))
	case "enter":
		if m.sessionCursor < len(sessions) {
			s := sessions[m.sessionCursor]
			return func() tea.Msg { return FolderOpenSessionMsg{Session: s} }, true
		}
	case "left", "esc":
		m.inSessions = false
	default:
		m.inSessions = false
		return nil, false
	}
	return nil, true
}

// typed hands msg to the query and lists what it asks for now.
func (m *FolderPicker) typed(msg tea.Msg) (FolderPicker, tea.Cmd) {
	value := m.input.Value()
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.input.Value() != value {
		m.notice = ""
		m.rebuild()
	}
	return *m, tea.Batch(cmd, m.follow())
}

func (m *FolderPicker) setQuery(q string) {
	m.input.SetValue(q)
	m.input.CursorEnd()
	m.notice = ""
	m.rebuild()
}

func (m *FolderPicker) move() tea.Cmd {
	target := m.target()
	host, _ := daemon.SplitLocation(target)
	probe := m.probe(host)
	switch {
	case target == "":
		return nil
	case probe.State == "unreachable" || probe.State == "unsupported":
		m.notice = m.labelOf(host) + ": " + cmp.Or(probe.Detail, strings.ReplaceAll(probe.State, "_", " "))
		return nil
	case probe.State == "needs_auth":
		m.notice = "Sign in to " + m.labelOf(host) + " first · ctrl+l"
		return nil
	case m.browse:
		return func() tea.Msg { return FolderNewSessionMsg{Workspace: target} }
	case target == m.workspace() && m.retry == nil:
		return func() tea.Msg { return FolderPickerCancelMsg{} }
	}
	if _, _, remote := splitHost(target); remote {
		// another host asks whether the agent goes too
		retry := m.retry
		return func() tea.Msg { return cdAskMsg{Target: target, Retry: retry} }
	}
	m.moving, m.notice = true, ""
	return moveCmd(m.src, m.session.ID, m.workspace(), target, m.retry)
}

// Refused shows why the daemon would not move the session and lets you
// pick again.
func (m *FolderPicker) Refused(err error) {
	m.moving, m.notice = false, err.Error()
}
