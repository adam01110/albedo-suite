// Package tui implements the interactive CLI and its terminal views.
package tui

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"albedo/cli/internal/attach"
	"albedo/cli/internal/config"
	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient"

	"albedo/cli/internal/tui/agents"
	"albedo/cli/internal/tui/chrome"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type AppState = terminalclient.Route

const (
	AppStateSettings         = terminalclient.Settings
	AppStateChat             = terminalclient.Chat
	AppStateSessionPicker    = terminalclient.Sessions
	AppStateModelPicker      = terminalclient.Models
	AppStateExtensionPicker  = terminalclient.Extensions
	AppStateTreePicker       = terminalclient.Tree
	AppStateContextInspector = terminalclient.Context
	AppStatePageView         = terminalclient.Page
	AppStateLogin            = terminalclient.Accounts
	AppStateCapabilityPage   = terminalclient.Capabilities
	AppStateWebhooksPage     = terminalclient.Webhooks
	AppStateDiscordPage      = terminalclient.Discord
	AppStateConfigPage       = terminalclient.Config
	AppStateAgents           = terminalclient.Agents
	AppStateFolderPicker     = terminalclient.Folders
	AppStateQuota            = terminalclient.Quota
	AppStateUsage            = terminalclient.Usage
	AppStatePersonaPicker    = terminalclient.PersonaPicker
	AppStatePersonasPage     = terminalclient.PersonasPage
)

type pendingSessionIntents struct {
	continuations map[string]pendingOperation
	users         []PendingUserTurn
}

type Workspace struct {
	UI               daemon.UIPreferences
	Client           *terminalclient.Client
	Conn             *daemon.Connection
	ActiveSession    *daemon.Session
	SettingsETags    map[string]string
	pendingBySession map[string]pendingSessionIntents
	pendingCreations map[string]pendingOperation
	Tick             TickFunc
	openBrowser      func(url string)
	// cd is the /cd question while it is open or its move goes on.
	cd *cdQuestion
	// attachedTo is a moved session's new daemon while its view is open; it
	// takes every message until it quits.
	attachedTo *attachedApp
	// openAttachment reaches a daemon on another host; nil uses ssh.
	openAttachment func(ctx context.Context, host, home string) (*attach.Attachment, error)
	Profiles       config.Profiles
	Workspace      string
	// afterReset is a note for the chat to show once its stream's first reset has
	// hydrated it, which clears any notice added sooner.
	afterReset     string
	Sessions       []daemon.Session
	Notices        Notices
	CommandCatalog []daemon.SessionCommand
	// signIns are the daemon's sign-ins, read once for their terms warnings.
	signIns          []daemon.SignIn
	Usage            UsageModel
	Quota            QuotaModel
	ContextInspector ContextInspectorModel
	ConfigPage       ConfigPageModel
	Settings         settingsIndex
	settingsPath     []AppState
	CapabilityPage   CapabilityPageModel
	WebhooksPage     WebhooksPageModel
	ExtensionPicker  ExtensionPickerModel
	TreePicker       TreePickerModel
	DiscordPage      DiscordPageModel
	ModelPicker      ModelPickerModel
	FolderPicker     FolderPicker
	PageView         PageViewModel
	Login            LoginModel
	Agents           agents.Model
	PersonaPicker    PickerModel
	PersonasPage     PersonasPageModel
	// listedFilter is the filter the last listing was asked under.
	listedFilter   daemon.SessionFilter
	Chat           ChatModel
	SessionPicker  SessionViewer
	Width          int
	Height         int
	State          AppState
	settingsReturn AppState
	// folderReturn is the screen the folder picker goes back to.
	folderReturn AppState

	personaWorkspace   string
	personaReturnState AppState
	personaLoading     bool
	personaChanging    bool
	personaForSession  bool
	personaDefaults    bool
	personaGen         int
	personaSession     daemon.Session
	personaError       string
	personasPageReturn AppState

	titleMode   titleMode
	SettingsGen int
	// SessionGen invalidates earlier session-list and session-creation replies.
	SessionGen      int
	SessionFactsGen int
	CatalogGen      int
	ModelGen        int
	CommandGen      int
	ProfileGen      int
	UISaving        bool
	StandaloneLogin bool
	UserQuit        bool // The outer TUI was explicitly closed by the user.
	// Graphemes says the terminal measures grapheme clusters; see ChatModel.
	Graphemes bool
	// nested marks the model of an attached view, whose quitting returns to
	// the view it is attached under.
	nested bool
	// listingSessions says a session listing is in flight.
	listingSessions bool
	// refreshingSession says a session read is in flight, and SessionFactsGen
	// dates the reply. A read asked for meanwhile is read once more when the
	// answer arrives.
	refreshingSession     bool
	sessionRefreshPending bool
}

func (m *Workspace) newChatModel(session *daemon.Session) ChatModel {
	chat := NewChatModel(session, daemon.NewChatClient(m.Conn, session.ID))
	chat.artifactConn = m.Conn
	chat.openBrowser = m.openBrowser
	chat.termsFor = m.termsFor
	chat.notifyTitle = func() string {
		if m.ActiveSession != nil && m.ActiveSession.ID == session.ID {
			return m.ActiveSession.Title
		}
		return session.Title
	}
	if pending, ok := m.pendingBySession[session.ID]; ok {
		chat.pendingUsers = slices.Clone(pending.users)
		chat.pendingContinuations = maps.Clone(pending.continuations)
		delete(m.pendingBySession, session.ID)
	}
	chat.Flags.AssistantName = m.UI.AssistantName
	chat.Flags.Thinking = m.UI.Thinking
	chat.Flags.Tools = m.UI.Tools
	chat.Notices = slices.Clone(m.Notices)
	chat.graphemes = m.Graphemes
	m.Notices = nil
	return chat
}

// NewWorkspace requires an established daemon connection and panics if conn is nil.
func NewWorkspace(conn *daemon.Connection, bootstrap Bootstrap, initialSession *daemon.Session, workspace string, needsLogin bool, openBrowser func(string)) *Workspace {
	if conn == nil {
		panic("tui.NewWorkspace requires a daemon connection")
	}
	m := &Workspace{
		titleMode:     windowTitleMode(),
		Conn:          conn,
		Profiles:      bootstrap.Settings.Profiles,
		ActiveSession: initialSession,
		Workspace:     workspace,
		openBrowser:   openBrowser,
		Tick:          tea.Tick,
	}

	// Seed the shared owner before constructing a screen that reads preferences.
	m.SessionPicker = NewSessionViewer(workspace)
	m.SessionPicker.Fetch = func(id, older string) (*daemon.HistoryPage, error) {
		return daemon.NewChatClient(conn, id).HistoryWindow(context.Background(), older, 16)
	}
	baseFilter := prefs.sessionFilter()
	m.SessionPicker.Filter = baseFilter.Chips(daemon.SessionFilter{})
	m.listedFilter = baseFilter
	m.SettingsETags = maps.Clone(bootstrap.Settings.ETags)
	m.applySessionList(bootstrap.Sessions)
	m.ApplyUI(bootstrap.Settings.UI)
	switch {
	case needsLogin:
		m.State = AppStateLogin
		m.Login = NewLoginModel(conn, "", openBrowser)
	case initialSession != nil:
		m.State = AppStateChat
		m.Chat = m.newChatModel(m.ActiveSession)
	default:
		m.State = AppStateSessionPicker
	}

	m.mount()
	return m
}

// NewLoginWorkspace starts the standalone login flow, which exits when finished.
func NewLoginWorkspace(conn *daemon.Connection, bootstrap Bootstrap, workspace, nameHint string, openBrowser func(string)) *Workspace {
	m := NewWorkspace(conn, bootstrap, nil, workspace, false, openBrowser)
	m.State = AppStateLogin
	m.StandaloneLogin = true
	m.Login = NewLoginModel(conn, nameHint, openBrowser)
	return m
}

func (m *Workspace) Start() tea.Cmd {
	return tea.Batch(m.initScreen(), m.loadTermsCmd())
}

func (m *Workspace) AddNotice(message string) {
	if m.ActiveSession != nil && m.Chat.History != nil {
		m.Chat.AddNotice(message)
		return
	}
	m.Notices.AddNotice(message)
}

func (m *Workspace) AddError(message string) {
	if m.ActiveSession != nil && m.Chat.History != nil {
		m.Chat.AddError(message)
		return
	}
	m.Notices.AddError(message)
}

func (m *Workspace) ClearNotices() {
	m.Notices.Clear()
	if m.ActiveSession != nil && m.Chat.History != nil {
		m.Chat.ClearNotices()
	}
}

func (m *Workspace) Receive(msg tea.Msg) (handled bool, resultCmd tea.Cmd) {
	previous := m.Chat
	defer func() {
		if previous.Generation != m.Chat.Generation || previous.streamCtx != nil && previous.streamCtx.Err() != nil {
			var cleanup strings.Builder
			for _, preview := range previous.Renderer.ToolImages {
				cleanup.WriteString(deleteToolPreview(preview, terminalGraphics()))
			}
			if previous.Generation == m.Chat.Generation {
				m.Chat.Renderer.ToolImages = nil
			}
			if cleanup.Len() > 0 {
				resultCmd = tea.Sequence(tea.Raw(cleanup.String()), resultCmd)
			}
		}
	}()
	if cmd, handled := m.receiveWorkflowMsgs(msg); handled {
		return true, cmd
	}
	if cmd, handled := m.receiveScreenMsgs(msg); handled {
		return true, cmd
	}
	return false, nil
}

func (m *Workspace) receiveWorkflowMsgs(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, handled := m.updateAttached(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handleCD(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handleCommandInvocation(msg); handled {
		return cmd, true
	}
	if handled, cmd := m.handleLoginOutcome(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handleChatLifecycle(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handlePreferences(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handleTerms(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handleSessionResults(msg); handled {
		return cmd, true
	}
	return m.handleCommandResults(msg)
}

func (m *Workspace) receiveScreenMsgs(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, handled := m.handleCoreWorkspaceMsgs(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handleSettingsAndOpenMsgs(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handleFolderAndCloseMsgs(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handleTreeAndPageMsgs(msg); handled {
		return cmd, true
	}
	if cmd, handled := m.handlePersonaPickerMsgs(msg); handled {
		return cmd, true
	}
	return m.handleLoginAndPickerMsgs(msg)
}

func (m *Workspace) handleCoreWorkspaceMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case tea.FocusMsg:
		// the chat is the one screen that wakes up for input
		return m.Chat.focus(true), true
	case tea.BlurMsg:
		return m.Chat.focus(false), true
	case tea.ModeReportMsg:
		m.handleModeReportMsg(msg)
		return nil, true
	case SessionDeleteMsg:
		return m.handleSessionDeleteMsg(msg), true
	case commandCatalogLoadedMsg:
		m.handleCommandCatalogLoadedMsg(msg)
		return nil, true
	case ChatQuitMsg:
		m.Chat.Close()
		return m.quit(), true
	case ChatBackToSessionsMsg:
		return m.openSessions(), true
	case ChatNewSessionMsg:
		return m.newSessionCmd(), true
	}
	return m.handleModelPickerMsgs(msg)
}

func (m *Workspace) handleModeReportMsg(msg tea.ModeReportMsg) {
	// the reply Bubble Tea switches to grapheme widths on
	if msg.Mode != ansi.ModeUnicodeCore {
		return
	}
	switch msg.Value {
	case ansi.ModeReset, ansi.ModeSet, ansi.ModePermanentlySet:
		m.Graphemes = true
		m.Chat.graphemes = true
	case ansi.ModeNotRecognized, ansi.ModePermanentlyReset:
	}
}

func (m *Workspace) handleSessionDeleteMsg(msg SessionDeleteMsg) tea.Cmd {
	if m.State != AppStateSessionPicker || !m.SessionPicker.ArchiveView || m.ActiveSession != nil && m.ActiveSession.ID == msg.ID {
		return nil
	}
	return m.deleteSessionCmd(msg.ID, msg.Condition)
}

func (m *Workspace) handleModelPickerMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOpenModelPickerMsg:
		return m.openModelPicker(), true
	case ModelPickerSelectMsg:
		m.ModelPicker.Close()
		m.ModelPicker.Saving = true
		m.ModelPicker.Error = ""
		m.ModelGen++
		return m.changeModelAccessCmd(msg.Model, msg.Provider, msg.Effort, new(msg.CyberAccess), msg.MakeDefault, m.ModelGen), true
	case ModelPickerCapsMsg:
		return m.saveCapsCmd(msg), true
	case modelCapsSavedMsg:
		if msg.Err == nil {
			if m.SettingsETags == nil {
				m.SettingsETags = map[string]string{}
			}
			m.SettingsETags["models"] = msg.ETag
		}
		var cmd tea.Cmd
		m.ModelPicker, cmd = m.ModelPicker.Update(msg)
		return cmd, true
	}
	return nil, false
}

func (m *Workspace) handleCommandCatalogLoadedMsg(msg commandCatalogLoadedMsg) {
	if msg.Gen != m.CatalogGen {
		return
	}
	if msg.Err != nil {
		if _, ok := errors.AsType[*daemon.UpgradeRequiredError](msg.Err); ok {
			m.AddError("Could not load commands: " + msg.Err.Error())
		}
		return
	}
	m.CommandCatalog = msg.Commands
	m.Chat.CommandMenu.Catalog = msg.Commands
	if m.ActiveSession != nil {
		m.Chat.syncLayout()
	}
}

func (m *Workspace) handleSettingsAndOpenMsgs(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, handled := m.handleSettingsMsgs(msg); handled {
		return cmd, true
	}
	return m.handleExtensionOpenMsgs(msg)
}

func (m *Workspace) handleSettingsMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case refreshSettingsPanesMsg:
		return m.loadSettingsPanes(), true
	case settingsPanesMsg:
		m.handleSettingsPanesMsg(msg)
		return nil, true
	case openToolAccountMsg:
		if m.State == AppStateConfigPage && msg.owner == m.ConfigPage.paneOwner && m.ConfigPage.hasAccount {
			return m.openToolAccount(msg.owner), true
		}
		return nil, true
	case openSettingsMsg:
		return m.openSettings(), true
	case closeSettingsMsg:
		if m.State == AppStateSettings {
			m.State = m.settingsReturn
			m.settingsPath = nil
		}
		return nil, true
	case settingsDestination:
		return m.openSettingsDestination(msg), true
	case ChatOpenConfigPageMsg:
		return m.openConfigPage(), true
	}
	return nil, false
}

func (m *Workspace) handleExtensionOpenMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOpenExtensionPickerMsg:
		return m.openExtensionPicker(), true
	case ChatOpenWebhooksPageMsg:
		if m.ActiveSession != nil {
			m.WebhooksPage = NewWebhooksPageModel(m.Conn, m.ActiveSession.ID)
			return m.openScreen(AppStateWebhooksPage, &m.WebhooksPage), true
		}
	case ChatOpenDiscordPageMsg:
		if m.ActiveSession != nil {
			m.DiscordPage = NewDiscordPageModel(m.Conn, m.ActiveSession.ID)
			return m.openScreen(AppStateDiscordPage, &m.DiscordPage), true
		}
	case ChatOpenAgentsMsg:
		if m.ActiveSession != nil {
			m.Agents.Reopen(m.Conn, m.ActiveSession.ID)
			return m.openScreen(AppStateAgents, &m.Agents), true
		}
	case agents.OperationResultMsg:
		if m.State != AppStateAgents && msg.Handle != nil {
			var cmd tea.Cmd
			m.Agents, cmd = m.Agents.Update(msg)
			return cmd, true
		}
	}
	return nil, false
}

func (m *Workspace) handleSettingsPanesMsg(msg settingsPanesMsg) {
	if msg.gen != m.Settings.generation {
		return
	}
	if msg.err == nil || msg.panes != nil {
		m.Settings.panes = msg.panes
		m.Settings.setDestinations(m.ActiveSession != nil)
	}
	if msg.err != nil {
		m.Settings.problem = "couldn’t load extension panes: " + msg.err.Error()
	} else {
		m.Settings.problem = ""
	}
}

func (m *Workspace) handleFolderAndCloseMsgs(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, handled := m.handleFolderMsgs(msg); handled {
		return cmd, true
	}
	return m.handleScreenDoneMsgs(msg)
}

func (m *Workspace) handleFolderMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOpenFolderPickerMsg:
		return m.openFolderPicker(msg.Retry), true
	case FolderMovedMsg:
		return m.moved(msg), true
	case FolderPickerCancelMsg:
		m.FolderPicker.Close()
		m.State = m.folderReturn
		return nil, true
	case SessionFoldersMsg:
		return m.openFolderBrowser(msg.Query), true
	case FolderOpenSessionMsg:
		m.FolderPicker.Close()
		return m.openSession(msg.Session), true
	case FolderNewSessionMsg:
		m.FolderPicker.Close()
		return m.newSessionCmdFor(msg.Workspace), true
	}
	return nil, false
}

func (m *Workspace) handleScreenDoneMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case agents.DoneMsg:
		m.Agents.Close()
		m.State = AppStateChat
		return nil, true
	case agents.AttachMsg:
		return m.handleAgentsAttachMsg(msg), true
	case ModelPickerCancelMsg:
		m.ModelPicker.Close()
		m.State = AppStateChat
		return nil, true
	case WebhooksPageDoneMsg, DiscordPageDoneMsg, ExtensionPickerDoneMsg,
		TreeCancelMsg, ContextDoneMsg, CapabilityPageDoneMsg, PageCancelMsg,
		QuotaCancelMsg, UsageCancelMsg:
		if !m.restoreSettings() {
			m.State = AppStateChat
		}
		return nil, true
	case PersonasPageDoneMsg:
		if m.State == AppStatePersonasPage && msg.Gen == m.PersonasPage.Generation {
			m.State = m.personasPageReturn
		}
		return nil, true
	case ConfigPageDoneMsg:
		if !m.restoreSettings() {
			m.State = AppStateChat
		}
		return m.refreshSettingsCmd(), true
	case ExtensionPickerChangedMsg:
		m.CatalogGen++
		cmd := m.loadCommandCatalogCmd(m.CatalogGen)
		if len(m.settingsPath) > 0 {
			cmd = tea.Batch(cmd, m.loadSettingsPanes())
		}
		return cmd, true
	case CapabilityPageChangedMsg:
		m.CatalogGen++
		return m.loadCommandCatalogCmd(m.CatalogGen), true
	}
	return nil, false
}

func (m *Workspace) handleAgentsAttachMsg(msg agents.AttachMsg) tea.Cmd {
	m.Agents.Close()
	session := msg.Session
	if i := slices.IndexFunc(m.Sessions, func(s daemon.Session) bool { return s.ID == session.ID }); i >= 0 {
		session = m.Sessions[i]
	}
	return m.openSession(session)
}

func (m *Workspace) handleTreeAndPageMsgs(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, handled := m.handleTreeMsgs(msg); handled {
		return cmd, true
	}
	return m.handlePageAndInspectorMsgs(msg)
}

func (m *Workspace) handleTreeMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOpenTreePickerMsg:
		return m.openTreePicker(false), true
	case ChatOpenForkPickerMsg:
		return m.openTreePicker(true), true
	case TreeRewindSuccessMsg:
		return m.handleTreeRewindSuccessMsg(msg), true
	case TreeRewindReloadMsg:
		return m.handleTreeRewindReloadMsg(msg), true
	case TreeForkSuccessMsg:
		if m.State != AppStateTreePicker || msg.Generation != m.TreePicker.Generation {
			return nil, true
		}
		return m.setChatSession(msg.Session, true), true
	}
	return nil, false
}

func (m *Workspace) handleTreeRewindSuccessMsg(msg TreeRewindSuccessMsg) tea.Cmd {
	if m.State != AppStateTreePicker || msg.Generation != m.TreePicker.Generation || m.ActiveSession == nil {
		return nil
	}
	conn, id, outcome, gen := m.Conn, m.ActiveSession.ID, msg.Outcome, msg.Generation
	return func() tea.Msg {
		s, err := daemon.GetSession(context.Background(), conn, id)
		return TreeRewindReloadMsg{Session: s, Outcome: outcome, Generation: gen, Err: err}
	}
}

func (m *Workspace) handlePageAndInspectorMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOpenQuotaMsg:
		return m.openQuota(), true
	case ChatOpenUsageMsg:
		return m.openUsage(), true
	case ChatSideQuestionOpenMsg:
		return m.handleSideQuestionOpenMsg(msg), true
	case ChatOpenContextInspectorMsg:
		return m.openContextInspector(), true
	case ChatOpenCapabilityPageMsg:
		if m.ActiveSession != nil {
			m.CapabilityPage = NewCapabilityPageModel(m.Conn, m.ActiveSession.ID, msg.Kind)
			m.CapabilityPage.openBrowser = m.openBrowser
			return m.openScreen(AppStateCapabilityPage, &m.CapabilityPage), true
		}
	case ChatOpenPageMsg:
		if m.ActiveSession != nil {
			m.PageView = NewPageViewModel(m.Conn, m.ActiveSession.ID, msg.Command)
			return m.openScreen(AppStatePageView, &m.PageView), true
		}
	case PageViewChangedMsg:
		m.Chat.statusRevision++
		return m.Chat.statusCmd(), true
	}
	return nil, false
}

func (m *Workspace) handleTreeRewindReloadMsg(msg TreeRewindReloadMsg) tea.Cmd {
	if msg.Err != nil {
		m.AddError(chrome.OperationError(msg.Err, "Could not reload rewound session: ", "Reconnect to refresh this session."))
		m.State = AppStateChat
		return nil
	}
	note := "Rewound. The earlier conversation is archived as " + msg.Outcome.ArchiveSessionID[:min(8, len(msg.Outcome.ArchiveSessionID))] + "."
	if msg.Outcome.Summary != "" {
		note += " Summary added."
	}
	draft := m.Chat.TextArea.Value()
	cmd := m.setChatSession(msg.Session, false)
	m.afterReset = note
	// A draft the person was writing outranks the message taken back.
	switch {
	case draft != "":
		m.Chat.TextArea.SetValue(draft)
	case msg.Outcome.HasInput:
		m.Chat.TextArea.SetValue(msg.Outcome.Input)
	}
	return cmd
}

func (m *Workspace) handleSideQuestionOpenMsg(msg ChatSideQuestionOpenMsg) tea.Cmd {
	if m.ActiveSession == nil || msg.SessionID != m.ActiveSession.ID || msg.Generation != m.Chat.Generation {
		return nil
	}
	if m.State == AppStatePersonasPage {
		if !slices.ContainsFunc(m.Sessions, func(session daemon.Session) bool { return session.ID == msg.Session.ID }) {
			m.Sessions = append(m.Sessions, msg.Session)
		}
		m.updateSessionPickerItems()
		m.AddNotice("The side-question session is ready in /sessions.")
		return nil
	}
	return m.openSession(msg.Session)
}

func (m *Workspace) handlePersonaPickerMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case personasLoadedMsg:
		return m.handlePersonasLoadedMsg(msg), true
	case personaSelectedMsg:
		return m.handlePersonaSelectedMsg(msg), true
	case sessionPersonaUpdatedMsg:
		if m.State != AppStatePersonaPicker || !m.personaForSession || !m.personaChanging || msg.Gen != m.personaGen ||
			m.ActiveSession == nil || msg.SessionID != m.ActiveSession.ID {
			return nil, true
		}
		m.personaChanging = false
		if msg.Err != nil {
			m.personaError = "Could not change persona: " + msg.Err.Error()
			return m.refusedConfigurationCmd(msg.Err), true
		}
		m.personaForSession = false
		return m.setChatSession(msg.Session, false), true
	}
	return nil, false
}

func (m *Workspace) handlePersonasLoadedMsg(msg personasLoadedMsg) tea.Cmd {
	if m.State != AppStatePersonaPicker || !m.personaLoading || msg.ForSession != m.personaForSession || msg.Gen != m.personaPickerGen() {
		return nil
	}
	m.personaLoading = false
	if msg.Err != nil {
		if m.personaForSession {
			m.personaForSession = false
			m.State = AppStateChat
			m.Chat.AddError("Could not load personas: " + msg.Err.Error())
		} else {
			m.State = AppStateSessionPicker
			m.Notices.AddError("Could not load personas: " + msg.Err.Error())
		}
		return nil
	}
	if len(msg.Personas) == 0 && !m.personaForSession {
		m.State = m.personaReturnState
		return m.createSessionCmd(m.SessionGen, m.personaWorkspace, "")
	}
	items := []PickerItem{{ID: "", Label: "No persona", Detail: "Use the standard instructions"}}
	for _, p := range msg.Personas {
		detail := p.Description
		if p.Model != nil {
			detail += " · " + *p.Model
		}
		items = append(items, PickerItem{ID: p.ID, Label: p.Name, Detail: detail})
	}
	title := "Choose a persona for the new session"
	if m.personaForSession {
		title = "Choose a persona for this session"
		for i, persona := range msg.Personas {
			if m.personaSession.HasPromptSource(persona) {
				items[i+1].Detail += " · current"
			}
		}
	}
	m.PersonaPicker = NewPickerModel(title, items, true, "")
	m.PersonaPicker.SetSize(m.Width, m.Height)
	return m.PersonaPicker.Init()
}

func (m *Workspace) handlePersonaSelectedMsg(msg personaSelectedMsg) tea.Cmd {
	if m.State != AppStatePersonaPicker || m.personaLoading || m.personaChanging || msg.ForSession != m.personaForSession || msg.Gen != m.personaPickerGen() {
		return nil
	}
	if m.personaForSession {
		if m.ActiveSession == nil || m.ActiveSession.ID != m.personaSession.ID {
			return nil
		}
		m.personaChanging = true
		m.personaError = ""
		// Invalidate choices queued before the mutation, even if it fails.
		m.personaGen++
		gen, conn, session, defaults := m.personaGen, m.Conn, m.personaSession, m.personaDefaults && msg.ID != ""
		return func() tea.Msg {
			updated, err := daemon.SelectSessionPersona(context.Background(), conn, session, msg.ID, defaults)
			return sessionPersonaUpdatedMsg{Session: updated, Err: err, Gen: gen, SessionID: session.ID}
		}
	}
	m.State = m.personaReturnState
	m.SessionGen++
	return m.createSessionCmd(m.SessionGen, m.personaWorkspace, msg.ID)
}

func (m *Workspace) handleLoginAndPickerMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOpenLoginMsg:
		return m.openLogin(msg.Name), true
	case LoginCancelMsg:
		return m.handleLoginCancelMsg(), true
	case LoginDoneMsg:
		if m.State != AppStateLogin || msg.Gen != m.Login.Generation {
			return nil, true
		}
		cleanup := m.Login.Close()
		if len(m.Login.SignIns) > 0 {
			m.signIns = m.Login.SignIns
		}
		m.ProfileGen++
		if m.restoreSettings() {
			return tea.Batch(cleanup, m.refreshSettingsCmd(), m.loadSettingsPanes()), true
		}
		return tea.Batch(cleanup, m.loadProfilesCmd(msg.Name, m.ProfileGen)), true
	case PickerSelectMsg:
		return m.handleSessionPickerSelectMsg(msg)
	case PickerCancelMsg:
		return m.handleWorkspacePickerCancelMsg()
	}
	return nil, false
}

func (m *Workspace) handleLoginCancelMsg() tea.Cmd {
	cleanup := m.Login.Close()
	m.ProfileGen++
	if m.restoreSettings() {
		return tea.Batch(cleanup, m.refreshSettingsCmd(), m.loadSettingsPanes())
	}
	// /login may have removed providers even when it ends without a choice.
	if m.StandaloneLogin {
		return tea.Batch(cleanup, tea.Quit)
	}
	if m.ActiveSession != nil {
		return tea.Batch(cleanup, m.returnToChat(), m.loadProfilesCmd("", m.ProfileGen))
	}
	m.State = AppStateSessionPicker
	m.updateSessionPickerItems()
	m.SessionGen++
	return tea.Batch(cleanup, m.SessionPicker.Init(), m.loadSessionsCmd(m.SessionGen))
}

func (m *Workspace) handleSessionPickerSelectMsg(msg PickerSelectMsg) (tea.Cmd, bool) {
	if m.State != AppStateSessionPicker {
		return nil, false
	}
	switch msg.ID {
	case "new":
		return m.newSessionCmd(), true
	case "archive":
		m.SessionPicker.OpenArchive()
		return nil, true
	case "settings":
		return m.openSettings(), true
	case "login":
		return m.openLogin(""), true
	default:
		// The active session may not yet appear in the daemon's recent list.
		listed := m.Sessions
		if m.ActiveSession != nil && !slices.ContainsFunc(m.Sessions, func(s daemon.Session) bool { return s.ID == m.ActiveSession.ID }) {
			listed = append([]daemon.Session{*m.ActiveSession}, listed...)
		}
		if i := slices.IndexFunc(listed, func(s daemon.Session) bool { return s.ID == msg.ID }); i >= 0 {
			return m.openSession(listed[i]), true
		}
	}
	return nil, false
}

func (m *Workspace) handleWorkspacePickerCancelMsg() (tea.Cmd, bool) {
	if m.State == AppStatePersonaPicker {
		if m.personaChanging {
			return nil, true
		}
		if m.personaForSession {
			m.personaForSession = false
			m.personaGen++
		} else {
			m.SessionGen++
		}
		m.State = m.personaReturnState
		m.personaLoading = false
		return nil, true
	}
	if m.State == AppStateSessionPicker {
		if m.SessionPicker.ArchiveView {
			m.SessionPicker.CloseArchive()
			return nil, true
		}
		if m.ActiveSession != nil {
			m.State = AppStateChat
			return nil, true
		}
		return m.quit(), true
	}
	return nil, false
}

func (m *Workspace) personaPickerGen() int {
	if m.personaForSession {
		return m.personaGen
	}
	return m.SessionGen
}

func (m *Workspace) personaPickerInput(msg tea.Msg) tea.Cmd {
	if m.personaChanging {
		if key, ok := msg.(tea.KeyPressMsg); ok && key.String() == "ctrl+c" {
			return tea.Quit
		}
		return nil
	}
	if m.personaLoading {
		if key, ok := msg.(tea.KeyPressMsg); ok {
			switch key.String() {
			case "esc", "ctrl+c", "ctrl+d":
				return func() tea.Msg { return PickerCancelMsg{} }
			}
		}
		return nil
	}
	if key, ok := msg.(tea.KeyPressMsg); ok && m.personaForSession && key.String() == "ctrl+o" {
		m.personaDefaults = !m.personaDefaults
		return nil
	}
	next, cmd := m.PersonaPicker.Update(msg)
	m.PersonaPicker = next
	if cmd == nil {
		return nil
	}
	gen, forSession := m.personaPickerGen(), m.personaForSession
	return func() tea.Msg {
		result := cmd()
		if choice, ok := result.(PickerSelectMsg); ok {
			return personaSelectedMsg{ID: choice.ID, Gen: gen, ForSession: forSession}
		}
		return result
	}
}

func (m *Workspace) chatInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	beforePending := len(m.Chat.pendingUsers)
	before := m.Chat.Flags
	m.Chat, cmd = m.Chat.Update(msg)
	if len(m.Chat.pendingUsers) > beforePending {
		m.ClearNotices()
	}
	if m.Chat.Flags.Thinking != before.Thinking || m.Chat.Flags.Tools != before.Tools {
		draft := m.Chat.Flags
		m.Chat.Flags = before
		if !m.UISaving {
			m.UISaving = true
			m.SettingsGen++
			patch := daemon.UIPreferencesPatch{}
			if draft.Thinking != before.Thinking {
				patch.Thinking = &draft.Thinking
			}
			if draft.Tools != before.Tools {
				patch.Tools = &draft.Tools
			}
			cmd = tea.Batch(cmd, m.patchUICmd("", patch, m.SettingsGen))
		}
	}
	return cmd
}

func (m *Workspace) mount() {
	chat := terminalclient.Screen{Keys: func(w int, r chrome.FooterRenderer) string { return m.Chat.Keys(w, r) }, Input: m.chatInput, Draw: m.Chat.ViewWithFooter, Resize: func(w, h int) {
		if m.ActiveSession != nil && m.Chat.History != nil {
			m.Chat.SetSize(w, h)
		}
	}}
	sessions := terminalclient.BindPage(&m.SessionPicker)
	input := sessions.Input
	sessions.Input = func(msg tea.Msg) tea.Cmd {
		cmd := input(msg)
		switch msg.(type) {
		case tea.KeyPressMsg, tea.PasteMsg:
			cmd = tea.Batch(cmd, m.relistForFilter())
		}
		return cmd
	}
	sessions.Page = nil
	sessions.Draw = func(render chrome.FooterRenderer) string {
		base := m.sessionsPageWithFooter(render).Render(m.Width, m.Height, pageTheme())
		return m.SessionPicker.filterOverlay(base)
	}
	folders := terminalclient.BindPage(&m.FolderPicker)
	folders.Page = nil
	folders.Draw = func(render chrome.FooterRenderer) string {
		return m.FolderPicker.PageWithFooter(render).Render(m.Width, m.Height, pageTheme())
	}
	m.Client = terminalclient.New(m, [terminalclient.RouteCount]terminalclient.Screen{
		terminalclient.Chat:         chat,
		terminalclient.Sessions:     sessions,
		terminalclient.Models:       terminalclient.BindPage(&m.ModelPicker),
		terminalclient.Extensions:   terminalclient.BindPage(&m.ExtensionPicker),
		terminalclient.Tree:         terminalclient.BindPage(&m.TreePicker),
		terminalclient.Context:      terminalclient.BindPage(&m.ContextInspector),
		terminalclient.Page:         terminalclient.BindPage(&m.PageView),
		terminalclient.Accounts:     terminalclient.BindPage(&m.Login),
		terminalclient.Capabilities: terminalclient.BindPage(&m.CapabilityPage),
		terminalclient.Webhooks:     terminalclient.BindPage(&m.WebhooksPage),
		terminalclient.Discord:      terminalclient.BindPage(&m.DiscordPage),
		terminalclient.Config:       terminalclient.BindPage(&m.ConfigPage),
		terminalclient.Settings:     terminalclient.BindPage(&m.Settings),
		terminalclient.Agents: {
			Keys:   func(w int, r chrome.FooterRenderer) string { return m.Agents.Keys(w, r) },
			Draw:   func(r chrome.FooterRenderer) string { return m.Agents.ViewWithFooter(r) },
			Resize: m.Agents.SetSize,
			Input: func(msg tea.Msg) tea.Cmd {
				next, cmd := m.Agents.Update(msg)
				m.Agents = next
				return cmd
			},
		},
		terminalclient.Folders:      folders,
		terminalclient.Quota:        terminalclient.BindPage(&m.Quota),
		terminalclient.Usage:        terminalclient.BindPage(&m.Usage),
		terminalclient.PersonasPage: terminalclient.BindPage(&m.PersonasPage),
		terminalclient.PersonaPicker: {
			Keys:   m.personaPickerKeys,
			Draw:   m.personaPickerView,
			Input:  m.personaPickerInput,
			Resize: m.PersonaPicker.SetSize,
		},
	}, pageTheme)
}
