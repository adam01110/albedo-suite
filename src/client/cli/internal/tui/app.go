// Package tui implements the interactive CLI and its terminal views.
package tui

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/attach"
	"albedo/cli/internal/daemon"
	"albedo/cli/internal/platform/config"
	"albedo/cli/internal/terminalclient"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/terminalclient/widgets"
	"albedo/cli/internal/terminalui"
	"albedo/cli/internal/tui/screens/agents"
	"albedo/cli/internal/tui/screens/export"
	contextscreen "albedo/cli/internal/tui/screens/inspect/context"
	"albedo/cli/internal/tui/screens/inspect/page"
	"albedo/cli/internal/tui/screens/inspect/quota"
	statsscreen "albedo/cli/internal/tui/screens/inspect/stats"
	"albedo/cli/internal/tui/screens/inspect/usage"
	"albedo/cli/internal/tui/screens/pickers/folder"
	"albedo/cli/internal/tui/screens/pickers/folder/transfer"
	modelpicker "albedo/cli/internal/tui/screens/pickers/model"
	"albedo/cli/internal/tui/screens/pickers/personas"
	sessionlist "albedo/cli/internal/tui/screens/pickers/sessions"
	"albedo/cli/internal/tui/screens/pickers/tree"
	"albedo/cli/internal/tui/screens/screenstate"
	"albedo/cli/internal/tui/screens/settings"
	"albedo/cli/internal/tui/screens/settings/accounts"
	"albedo/cli/internal/tui/screens/settings/extensions"
	"albedo/cli/internal/tui/screens/settings/fields"
	"albedo/cli/internal/tui/screens/settings/integrations/discord"
	"albedo/cli/internal/tui/screens/settings/integrations/webhooks"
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
	AppStateStats            = terminalclient.Stats
	AppStateWrapped          = terminalclient.Wrapped
	AppStateExportPage       = terminalclient.Export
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
	Tick             screenstate.TickFunc
	openBrowser      func(url string)
	// cd is the /cd question while it is open or its move goes on.
	cd *transfer.Question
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
	Usage            usage.Model
	Stats            statsscreen.Model
	Wrapped          statsscreen.Player
	Quota            quota.Model
	ContextInspector contextscreen.Model
	ConfigPage       fields.Model
	Settings         settings.Index
	settingsPath     []AppState
	CapabilityPage   extensions.CapabilityPage
	WebhooksPage     webhooks.Model
	ExportPage       export.Model
	ExtensionPicker  extensions.Picker
	TreePicker       tree.Model
	DiscordPage      discord.Model
	ModelPicker      modelpicker.Picker
	FolderPicker     folder.Picker
	PageView         page.Model
	Login            accounts.Model
	Agents           agents.Model
	PersonaPicker    personas.Picker
	PersonasPage     personas.PageModel
	// listedFilter is the filter the last listing was asked under.
	listedFilter   daemon.SessionFilter
	Chat           ChatModel
	SessionPicker  sessionlist.Viewer
	Width          int
	Height         int
	State          AppState
	settingsReturn AppState
	// folderReturn is the screen the folder picker goes back to.
	folderReturn AppState

	personaReturnState AppState
	personasPageReturn AppState

	titleMode   titleMode
	SettingsGen int
	// ListingGen invalidates earlier session listings. A newer listing, or a
	// change an older one would undo, moves it.
	ListingGen listingGen
	// CreationGen is the user's latest session choice. Only another choice moves
	// it, so a list refresh never keeps a created session from opening.
	CreationGen     creationGen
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
	// recapReturn is the screen /stats and /wrapped go back to.
	recapReturn AppState
	// greeting is the startup check for a wrapped nobody has seen yet.
	greeting wrappedGreeting
}

func (m *Workspace) newChatModel(session *daemon.Session) ChatModel {
	chat := NewChatModel(session, daemon.NewChatClient(m.Conn, session.ID))
	pending := m.pendingBySession[session.ID]
	delete(m.pendingBySession, session.ID)
	chat.attachWorkspace(m.Conn, m.openBrowser, m.termsFor, m.UI, m.Notices, m.Graphemes, pending)
	chat.notifyTitle = func() string {
		if m.ActiveSession != nil && m.ActiveSession.ID == session.ID {
			return m.ActiveSession.Title
		}
		return session.Title
	}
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
	baseFilter := fields.CurrentPreferences().SessionFilterValue()
	m.SessionPicker = sessionlist.ForWorkspace(conn, workspace, func() daemon.SessionFilter { return fields.CurrentPreferences().SessionFilterValue() })
	m.listedFilter = baseFilter
	m.SettingsETags = maps.Clone(bootstrap.Settings.ETags)
	m.applySessionList(bootstrap.Sessions)
	m.ApplyUI(bootstrap.Settings.UI)
	switch {
	case needsLogin:
		m.State = AppStateLogin
		m.Login = accounts.New(conn, "", openBrowser)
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
	m.Login = accounts.New(conn, nameHint, openBrowser)
	return m
}

func (m *Workspace) Start() tea.Cmd {
	return tea.Batch(m.initScreen(), m.loadTermsCmd(), m.greetWrapped())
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
	defer m.cleanupToolPreviews(m.Chat.toolPreviews(), &resultCmd)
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
	if cmd, handled := m.handleWrappedGreeting(msg); handled {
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
	case sessionlist.DeleteMsg:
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
	if m.Chat.recognizeGraphemes(msg) {
		m.Graphemes = true
	}
}

func (m *Workspace) handleSessionDeleteMsg(msg sessionlist.DeleteMsg) tea.Cmd {
	if m.State != AppStateSessionPicker || !m.SessionPicker.ArchiveView || m.ActiveSession != nil && m.ActiveSession.ID == msg.ID {
		return nil
	}
	return m.deleteSessionCmd(msg.ID, msg.Condition)
}

func (m *Workspace) handleModelPickerMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOpenModelPickerMsg:
		return m.openModelPicker(), true
	case modelpicker.SelectMsg:
		m.ModelPicker.BeginSelection()
		m.ModelGen++
		return m.changeModelCmd(daemon.ModelChangeRequest{Model: msg.Model, Provider: msg.Provider, Effort: msg.Effort, CyberAccess: new(msg.CyberAccess), SaveEffort: msg.SaveEffort}, m.ModelGen), true
	case modelpicker.CapsMsg:
		return m.saveCapsCmd(msg), true
	case modelpicker.CapsSavedMsg:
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
	m.Chat.applyCommandCatalog(msg.Commands, m.ActiveSession != nil)
}

func (m *Workspace) handleSettingsAndOpenMsgs(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, handled := m.handleSettingsMsgs(msg); handled {
		return cmd, true
	}
	return m.handleExtensionOpenMsgs(msg)
}

func (m *Workspace) handleSettingsMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case settings.RefreshPanesMsg:
		return m.Settings.LoadPanes(m.Conn, m.ActiveSession != nil), true
	case settings.PanesMsg:
		m.Settings.AcceptPanes(msg, m.ActiveSession != nil)
		return nil, true
	case fields.OpenToolAccountMsg:
		if m.State == AppStateConfigPage && m.ConfigPage.AllowsAccount(msg.Owner) {
			return m.openToolAccount(msg.Owner), true
		}
		return nil, true
	case settings.OpenMsg:
		return m.openSettings(), true
	case settings.CloseMsg:
		if m.State == AppStateSettings {
			m.State = m.settingsReturn
			m.settingsPath = nil
		}
		return nil, true
	case settings.Destination:
		return m.openSettingsDestination(msg), true
	case fields.OpenMsg:
		return m.openConfigPage(), true
	}
	return nil, false
}

func (m *Workspace) handleExtensionOpenMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case extensions.OpenPickerMsg:
		return m.openExtensionPicker(), true
	case webhooks.OpenMsg:
		if m.ActiveSession != nil {
			m.WebhooksPage = webhooks.New(m.Conn, m.ActiveSession.ID)
			return m.openScreen(AppStateWebhooksPage, &m.WebhooksPage), true
		}
	case export.OpenMsg:
		if m.ActiveSession != nil {
			m.ExportPage.Close()
			m.ExportPage = export.New(m.Conn, m.ActiveSession.ID)
			return m.openScreen(AppStateExportPage, &m.ExportPage), true
		}
	case discord.OpenMsg:
		if m.ActiveSession != nil {
			m.DiscordPage = discord.New(m.Conn, m.ActiveSession.ID)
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
	case folder.MovedMsg:
		return m.moved(msg), true
	case folder.CancelMsg:
		m.FolderPicker.Close()
		m.State = m.folderReturn
		return nil, true
	case sessionlist.FoldersMsg:
		return m.openFolderBrowser(msg.Query), true
	case folder.OpenSessionMsg:
		m.FolderPicker.Close()
		return m.openSession(msg.Session), true
	case folder.NewSessionMsg:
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
	case ChatOpenStartedMsg:
		return m.openListed(msg.Session), true
	case modelpicker.CancelMsg:
		m.ModelPicker.Close()
		m.State = AppStateChat
		return nil, true
	case webhooks.DoneMsg, export.DoneMsg, discord.DoneMsg, extensions.ExtensionPickerDoneMsg,
		tree.CancelMsg, contextscreen.DoneMsg, extensions.CapabilityPageDoneMsg, page.CancelMsg,
		quota.CancelMsg, usage.CancelMsg:
		if !m.restoreSettings() {
			m.State = AppStateChat
		}
		return nil, true
	case personas.PageDoneMsg:
		if m.State == AppStatePersonasPage && m.PersonasPage.MatchesGeneration(msg.Gen) {
			m.State = m.personasPageReturn
		}
		return nil, true
	case fields.DoneMsg:
		if !m.restoreSettings() {
			m.State = AppStateChat
		}
		return m.refreshSettingsCmd(), true
	case extensions.ExtensionPickerChangedMsg:
		m.CatalogGen++
		cmd := m.loadCommandCatalogCmd(m.CatalogGen)
		if len(m.settingsPath) > 0 {
			cmd = tea.Batch(cmd, m.Settings.LoadPanes(m.Conn, m.ActiveSession != nil))
		}
		return cmd, true
	case extensions.CapabilityPageChangedMsg:
		m.CatalogGen++
		return m.loadCommandCatalogCmd(m.CatalogGen), true
	}
	return nil, false
}

func (m *Workspace) handleAgentsAttachMsg(msg agents.AttachMsg) tea.Cmd {
	m.Agents.Close()
	return m.openListed(msg.Session)
}

// openListed opens session as the session list holds it, when it does.
func (m *Workspace) openListed(session daemon.Session) tea.Cmd {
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
	case tree.RewindSuccessMsg:
		return m.handleTreeRewindSuccessMsg(msg), true
	case TreeRewindReloadMsg:
		return m.handleTreeRewindReloadMsg(msg), true
	case tree.ForkSuccessMsg:
		if m.State != AppStateTreePicker || msg.Generation != m.TreePicker.Generation {
			return nil, true
		}
		return m.setChatSession(msg.Session, true), true
	}
	return nil, false
}

func (m *Workspace) handleTreeRewindSuccessMsg(msg tree.RewindSuccessMsg) tea.Cmd {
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
	case ChatOpenStatsMsg:
		return m.openStats(0), true
	case ChatOpenWrappedMsg:
		return m.openWrapped(), true
	case statsscreen.OpenStatsMsg:
		return m.openStats(msg.Year), true
	case statsscreen.CloseMsg:
		return m.closeRecap(), true
	case ChatSideQuestionOpenMsg:
		return m.handleSideQuestionOpenMsg(msg), true
	case ChatOpenContextInspectorMsg:
		return m.openContextInspector(), true
	case extensions.OpenCapabilityMsg:
		if m.ActiveSession != nil {
			m.CapabilityPage = extensions.NewCapabilityPageWithBrowser(m.Conn, m.ActiveSession.ID, msg.Kind, m.openBrowser)
			return m.openScreen(AppStateCapabilityPage, &m.CapabilityPage), true
		}
	case ChatOpenPageMsg:
		if m.ActiveSession != nil {
			m.PageView = page.New(m.Conn, m.ActiveSession.ID, msg.Command)
			return m.openScreen(AppStatePageView, &m.PageView), true
		}
	case page.ChangedMsg:
		return m.Chat.refreshStatusAfterChange(), true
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
	draft := m.Chat.currentDraft().text
	cmd := m.setChatSession(msg.Session, false)
	m.afterReset = note
	var returned string
	if msg.Outcome.HasInput {
		returned = msg.Outcome.Input
	}
	m.Chat.restoreComposer(draft, returned)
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

func (m *Workspace) personaPickerReady(gen int) bool {
	return m.State == AppStatePersonaPicker && gen == m.PersonaPicker.Generation()
}

func (m *Workspace) personaPickerSessionReady(gen int, sessionID string) bool {
	return m.personaPickerReady(gen) && m.ActiveSession != nil && m.ActiveSession.ID == sessionID
}

func (m *Workspace) handlePersonaPickerMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case personas.LoadFailedMsg:
		if m.personaPickerReady(msg.Gen) {
			m.handlePersonaLoadFailed(msg)
		}
		return nil, true
	case personas.NewSessionMsg:
		if !m.personaPickerReady(msg.Gen) {
			return nil, true
		}
		// The picker stays up, saying so, until the session opens or fails.
		m.CreationGen++
		return m.createSessionCmd(m.CreationGen, msg.Workspace, msg.PersonaID), true
	case personas.CancelMsg:
		m.handlePersonaCancel(msg)
		return nil, true
	case personas.SessionUpdatedMsg:
		if !m.personaPickerSessionReady(msg.Gen, msg.Session.ID) {
			return nil, true
		}
		return m.setChatSession(msg.Session, false), true
	case personas.SessionUpdateFailedMsg:
		if !m.personaPickerSessionReady(msg.Gen, msg.SessionID) {
			return nil, true
		}
		return m.refusedConfigurationCmd(msg.Err), true
	}
	return nil, false
}

func (m *Workspace) handlePersonaCancel(msg personas.CancelMsg) {
	if !m.personaPickerReady(msg.Gen) || m.PersonaPicker.Changing() {
		return
	}
	if !msg.ForSession {
		m.CreationGen++
	}
	m.State = m.personaReturnState
}

func (m *Workspace) handlePersonaLoadFailed(msg personas.LoadFailedMsg) {
	if msg.ForSession {
		m.State = AppStateChat
		m.Chat.AddError("Could not load personas: " + msg.Err.Error())
		return
	}
	m.State = AppStateSessionPicker
	m.Notices.AddError("Could not load personas: " + msg.Err.Error())
}

func (m *Workspace) handleLoginAndPickerMsgs(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatOpenLoginMsg:
		return m.openLogin(msg.Name), true
	case accounts.CancelMsg:
		return m.handleLoginCancelMsg(), true
	case accounts.OpenMCPMsg:
		if m.ActiveSession == nil {
			return func() tea.Msg { return accounts.MCPNeedsSessionMsg{} }, true
		}
		return func() tea.Msg { return extensions.OpenCapabilityMsg{Kind: "mcp"} }, true
	case accounts.DoneMsg:
		if m.State != AppStateLogin || !m.Login.MatchesGeneration(msg.Gen) {
			return nil, true
		}
		cleanup := m.Login.Close()
		if catalog := m.Login.SignInCatalog(); len(catalog) > 0 {
			m.signIns = catalog
		}
		m.ProfileGen++
		if m.restoreSettings() {
			return tea.Batch(cleanup, m.refreshSettingsCmd(), m.Settings.LoadPanes(m.Conn, m.ActiveSession != nil)), true
		}
		return tea.Batch(cleanup, m.loadProfilesCmd(msg.Name, m.ProfileGen)), true
	case widgets.PickerSelectMsg:
		return m.handleSessionPickerSelectMsg(msg)
	case widgets.PickerCancelMsg:
		return m.handleWorkspacePickerCancelMsg()
	}
	return nil, false
}

func (m *Workspace) handleLoginCancelMsg() tea.Cmd {
	cleanup := m.Login.Close()
	m.ProfileGen++
	if m.restoreSettings() {
		return tea.Batch(cleanup, m.refreshSettingsCmd(), m.Settings.LoadPanes(m.Conn, m.ActiveSession != nil))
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
	return tea.Batch(cleanup, m.SessionPicker.Init(), m.loadSessionsCmd())
}

func (m *Workspace) handleSessionPickerSelectMsg(msg widgets.PickerSelectMsg) (tea.Cmd, bool) {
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

func (m *Workspace) chatInput(msg tea.Msg) tea.Cmd {
	cmd, submitted, patch := m.Chat.updateWorkspaceInput(msg)
	if submitted {
		m.ClearNotices()
	}
	if patch != nil && !m.UISaving {
		m.UISaving = true
		m.SettingsGen++
		cmd = tea.Batch(cmd, m.patchUICmd(*patch, m.SettingsGen))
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
		return m.SessionPicker.FilterOverlay(base)
	}
	folderPane := terminalclient.BindPage(&m.FolderPicker)
	folderPane.Page = nil
	folderPane.Draw = func(render chrome.FooterRenderer) string {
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
		terminalclient.Export:       terminalclient.BindPage(&m.ExportPage),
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
		terminalclient.Folders:      folderPane,
		terminalclient.Quota:        terminalclient.BindPage(&m.Quota),
		terminalclient.Usage:        terminalclient.BindPage(&m.Usage),
		terminalclient.PersonasPage: terminalclient.BindPage(&m.PersonasPage),
		terminalclient.Stats:        terminalclient.BindPage(&m.Stats),
		terminalclient.Wrapped: {
			Keys:   func(w int, r chrome.FooterRenderer) string { return m.Wrapped.Keys(w, r) },
			Draw:   func(r chrome.FooterRenderer) string { return m.Wrapped.ViewWithFooter(r) },
			Resize: m.Wrapped.SetSize,
			Input: func(msg tea.Msg) tea.Cmd {
				next, cmd := m.Wrapped.Update(msg)
				m.Wrapped = next
				return cmd
			},
		},
		terminalclient.PersonaPicker: {
			Keys:   func(w int, r chrome.FooterRenderer) string { return m.PersonaPicker.Keys(w, r) },
			Draw:   func(r chrome.FooterRenderer) string { return m.PersonaPicker.ViewWithFooter(r) },
			Resize: m.PersonaPicker.SetSize,
			Input: func(msg tea.Msg) tea.Cmd {
				next, cmd := m.PersonaPicker.Update(msg)
				m.PersonaPicker = next
				return cmd
			},
		},
	}, pageTheme)
}

// Bootstrap contains completed startup reads, including a known empty list.
// Navigation and invalidations load fresh data after this initial snapshot.
type Bootstrap struct {
	Sessions []daemon.Session
	Settings daemon.Settings
}

// Each reply type has its own generation type, so one kind of work cannot
// invalidate the other's replies.
type (
	listingGen  int
	creationGen int
)

type sessionsLoadedMsg struct {
	Err      error
	Sessions []daemon.Session
	Gen      listingGen
	Notice   string

	// TotalCost is every stored session's cost (albedo-suite); nil unknown.
	TotalCost *daemon.TotalCost
}

type sessionDeletedMsg struct {
	Err    error
	ID     string
	Result *daemon.DeletionResult
}

type sessionCreationRecoveryMsg struct {
	Handle *daemon.OperationHandle
	Gen    creationGen
}

type sessionCreationPreparedMsg struct {
	Conn   *daemon.Connection
	Handle *daemon.OperationHandle
	Gen    creationGen
}

type sessionCreatedMsg struct {
	Handle  *daemon.OperationHandle
	Err     error
	Session daemon.Session
	Gen     creationGen
}

type commandCatalogLoadedMsg struct {
	Err      error
	Commands []daemon.SessionCommand
	Gen      int
}

type modelChangedMsg struct {
	Selection *daemon.ModelSelection
	// StartedOn is what new sessions started on before the change.
	StartedOn string
	Err       error
	SessionID string
	Gen       int
}

type commandExecutedMsg struct {
	Pending             *daemon.PendingSwitch
	Page                *daemon.PageDocument
	ContextWindow       *int64
	ETag, ModelsETag    string
	Err                 error
	Name                string
	Message             string
	Effort              string
	DefaultEffort       string
	DefaultEffortSource string
	SessionID           string
	Available           []string
	Gen                 int
	Tier                string
	TierResult          *daemon.TierResult
	EffortChanged       bool
	WindowChanged       bool
	LiveOutputSet       bool
	TierChanged         bool
}

type profilesLoadedMsg struct {
	Profiles config.Profiles
	Err      error
	Provider string
	Gen      int
}

type settingsLoadedMsg struct {
	Err      error
	Settings daemon.Settings
	Gen      int
}

type uiSavedMsg struct {
	Err   error
	Prefs daemon.UIPreferences
	// SettingsGen is the settings generation the save started in.
	SettingsGen int
	Session     string // the pinned or archived session; empty for shared preferences
	Action      string // what a session's save did: archive, restore, pin or unpin
	Open        bool
}

type TreeRewindReloadMsg struct {
	Session    daemon.Session
	Err        error
	Outcome    daemon.RewindOutcome
	Generation int
}

// markPrefix opens a private APC mark, which describes a row for selection and
// clicks rather than for the terminal. Ultraviolet preserves APC payloads, and
// Terminal.app prints unknown ones, so none may reach the screen.
const markPrefix = "\x1b_albedo:"

// stripPrivateMarks removes the marks from a frame. It scans for the prefix and
// copies only once it finds one. A mark's payload never contains an escape, so
// the first string terminator after it ends the mark, which is what the pattern
// `\x1b_albedo:[^\x1b]*\x1b\\` matched.
func stripPrivateMarks(s string) string {
	at := strings.Index(s, markPrefix)
	if at < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for at >= 0 {
		payload := s[at+len(markPrefix):]
		end := strings.Index(payload, "\x1b\\")
		if end < 0 || strings.IndexByte(payload[:end], '\x1b') >= 0 {
			// not a mark after all: keep the text and look past this prefix
			b.WriteString(s[last : at+len(markPrefix)])
			last = at + len(markPrefix)
		} else {
			b.WriteString(s[last:at])
			last = at + len(markPrefix) + end + 2
		}
		next := strings.Index(s[last:], markPrefix)
		if next < 0 {
			break
		}
		at = last + next
	}
	b.WriteString(s[last:])
	return b.String()
}

// PointerModal prevents clicks on dimmed shortcut hints behind a dialog.
func (m *Workspace) PointerModal() bool {
	return m.cd.Visible() || (m.State == AppStateChat && (m.Chat.termsOpen() || m.Chat.btw.open)) || (m.State == AppStateLogin && m.Login.TermsOpen())
}

// DialogShortcut accepts only the active dialog's own action line.
func (m *Workspace) DialogShortcut(x, y int) (string, int) {
	box, hints := m.pointerDialog()
	return dialogShortcut(box, hints, m.Width, m.Height, x, y)
}

func (m *Workspace) DialogHints() []chrome.Hint {
	_, hints := m.pointerDialog()
	return hints
}

func (m *Workspace) pointerDialog() ([]string, []chrome.Hint) {
	var box []string
	var hints []chrome.Hint
	switch {
	case m.cd.Visible():
		box, hints = m.cd.Dialog(m.Width, m.Height)
	case m.State == AppStateChat && m.Chat.btw.open:
		box = m.Chat.btwPanelView(m.Width, m.Height)
		exchange := m.Chat.btw.exchange
		hints = m.Chat.btwPanelHints(exchange != nil && exchange.Status == "answered" && btwText(exchange.Answer) != "")
	case m.State == AppStateChat:
		box, hints = m.Chat.termsDialog(m.Width, m.Height)
	default:
		box, hints = m.Login.TermsDialog(m.Width, m.Height)
	}
	return box, hints
}

func (m *Workspace) Route() terminalclient.Route { return m.State }

// ownLink is the link the current screen offers, or "".
func (m *Workspace) ownLink() string {
	switch {
	case m.State == AppStateLogin:
		return m.Login.SignInURL
	case m.State == AppStateCapabilityPage && m.CapabilityPage.SignIn != nil:
		return m.CapabilityPage.SignIn.URL
	case m.State == AppStateStats || m.State == AppStateWrapped:
		return statsscreen.MascotURL
	}
	return ""
}

func (m *Workspace) OpenLink(url string) tea.Cmd {
	if url == "" || url != m.ownLink() || m.openBrowser == nil {
		return nil
	}
	return func() tea.Msg {
		m.openBrowser(url)
		return nil
	}
}

func (m *Workspace) Widths() ansi.Method {
	if m.Graphemes {
		return ansi.GraphemeWidth
	}
	return ansi.WcWidth
}

func (m *Workspace) Attached() *terminalclient.Client {
	if m.attachedTo == nil {
		return nil
	}
	return m.attachedTo.app.Client
}
func (m *Workspace) Size(width, height int) { m.Width, m.Height = width, height }
func (m *Workspace) WindowTitle() string    { return windowTitle(m.titleMode, m.ActiveSession) }

// ProgramStatus describes the visible session. Terminals show its message in
// tabs and notifications, so it is sent only when window titles are on.
func (m *Workspace) ProgramStatus() *tea.ProgramStatus {
	status := tea.ProgramStatus{State: tea.ProgramStateIdle}
	switch {
	case m.State == AppStateLogin:
		status = tea.ProgramStatus{State: tea.ProgramStateBlocked, Kind: tea.ProgramStatusKindAuth}
	case m.ActiveSession != nil:
		status = m.Chat.programStatus()
		message := cmp.Or(status.Message, m.ActiveSession.Title)
		status.Message = titleText(strings.Join(strings.Fields(message), " "), windowTitleNameLimit)
	}
	if status.State == "" {
		return nil
	}
	if m.titleMode == titleOff {
		status.Message = ""
	}
	status.App = "albedo"
	return &status
}

func (m *Workspace) Overlay(content string) string {
	if m.State != AppStateChat {
		content = stripPrivateMarks(content)
	}
	if m.State == AppStateLogin {
		content = m.Login.Overlay(content)
	}
	if m.cd.Visible() {
		return widgets.Overlay(content, m.cd.View(m.Width, m.Height), m.Width, m.Height)
	}
	return content
}

func (m *Workspace) sessionsPageWithFooter(render chrome.FooterRenderer) terminalui.Page {
	page := m.SessionPicker.PageWithFooter(render)
	for _, n := range m.Notices {
		style := chrome.DefaultStyles.Faint
		if n.Error {
			style = chrome.DefaultStyles.Error
		}
		page.Notices = append(page.Notices, style.Render(n.Message))
	}
	return page
}

// PaneActivity describes the visible session to a terminal workspace manager.
// A session attached over SSH cannot be resumed against the local daemon.
type PaneActivity struct{ State, SessionID string }

func (m *Workspace) PaneActivity() PaneActivity {
	id := m.LocalSessionID()
	for m.attachedTo != nil {
		m = m.attachedTo.app
	}
	activity := PaneActivity{State: "idle", SessionID: id}
	if m.State == AppStateLogin {
		activity.State = "blocked"
	} else if m.ActiveSession != nil {
		activity.State = m.Chat.paneActivity()
	}
	return activity
}

// LocalSessionID names the durable conversation that a local resume command opens.
func (m *Workspace) LocalSessionID() string {
	if m.attachedTo != nil || m.ActiveSession == nil {
		return ""
	}
	return m.ActiveSession.ID
}

func dialogShortcut(box []string, hints []chrome.Hint, width, height, x, y int) (string, int) {
	if len(box) < 3 || len(hints) == 0 {
		return "", 0
	}
	row := len(box) - 2
	for row > 0 && strings.Trim(ansi.Strip(box[row]), " │") == "" {
		row--
	}
	if row >= height || y != max(0, (height-len(box))/2)+row {
		return "", 0
	}
	line := ansi.Strip(box[row])
	text := ansi.Strip(chrome.KeyHints(hints...))
	before, after, ok := strings.Cut(line, text)
	if !ok || strings.Trim(after, " │") != "" {
		return "", 0
	}
	x -= max(0, (width-ansi.StringWidth(box[0]))/2) + ansi.StringWidth(before)
	for _, hint := range hints {
		w := ansi.StringWidth(chrome.KeyHints(hint))
		if x >= 0 && x < w {
			return hint.Key, x
		}
		x -= w + 3
	}
	return "", 0
}

func (m *Workspace) initScreen() tea.Cmd {
	switch m.State {
	case AppStateChat:
		return tea.Batch(m.Chat.Init(), m.loadCommandCatalogCmd(m.CatalogGen), m.recordOpenCmd(m.ActiveSession.ID))
	case AppStateLogin:
		return m.Login.InitWithProfiles(m.Profiles)
	case AppStateSessionPicker:
		return tea.Batch(m.SessionPicker.Init(), m.SessionPicker.PreviewCmd())
	case AppStateModelPicker, AppStateExtensionPicker, AppStateTreePicker, AppStateContextInspector,
		AppStatePageView, AppStateCapabilityPage, AppStateWebhooksPage, AppStateExportPage, AppStateDiscordPage,
		AppStateConfigPage, AppStateAgents, AppStateFolderPicker, AppStateQuota,
		AppStateUsage, AppStateSettings, AppStatePersonaPicker, AppStatePersonasPage,
		AppStateStats, AppStateWrapped, terminalclient.RouteCount:
		return nil
	}
	return nil
}

func (m *Workspace) returnToChat() tea.Cmd {
	if m.Chat.SessionID != m.ActiveSession.ID {
		return tea.Batch(m.setChatSession(*m.ActiveSession, false), m.recordOpenCmd(m.ActiveSession.ID))
	}
	m.State = AppStateChat
	return nil
}

func (m *Workspace) openLogin(name string) tea.Cmd {
	return m.openLoginFor(name, "", "")
}

func (m *Workspace) openLoginFor(name string, destination settings.Destination, owner string) tea.Cmd {
	previous := m.Login.Close()
	m.Login = accounts.NewFor(m.Conn, name, m.openBrowser, accounts.Destination(destination), owner)
	return tea.Batch(previous, m.openScreen(AppStateLogin, &m.Login))
}

func (m *Workspace) openSessions() tea.Cmd {
	m.State = AppStateSessionPicker
	m.updateSessionPickerItems()
	m.CreationGen++
	return tea.Batch(m.SessionPicker.Init(), m.loadSessionsCmd(), m.refreshSettingsCmd())
}

type screen interface {
	SetSize(int, int)
	Init() tea.Cmd
}

func (m *Workspace) openScreen(state AppState, s screen) tea.Cmd {
	s.SetSize(m.Width, m.Height)
	if n := len(m.settingsPath); n > 0 && m.settingsPath[n-1] == m.State {
		m.settingsPath = append(m.settingsPath, state)
	}
	m.State = state
	return s.Init()
}

func (m *Workspace) openModelPicker() tea.Cmd {
	if m.ActiveSession == nil {
		return nil
	}
	m.ModelPicker.Close()
	m.ModelPicker = modelpicker.New(m.Conn, m.Profiles, *m.ActiveSession, currentModelNameStyle())
	return m.openScreen(AppStateModelPicker, &m.ModelPicker)
}

func (m *Workspace) openExtensionPicker() tea.Cmd {
	if m.ActiveSession == nil {
		return nil
	}
	var index *settings.Index
	if m.State == AppStateSettings {
		index = &m.Settings
	}
	m.ExtensionPicker = extensions.NewPickerForSettings(m.Conn, m.ActiveSession.ID, index)
	return m.openScreen(AppStateExtensionPicker, &m.ExtensionPicker)
}

// openConfigPage opens the extension settings screen, which is not scoped to
// a session.
func (m *Workspace) openConfigPage() tea.Cmd {
	return m.openConfigPageFor("", nil)
}

func (m *Workspace) openConfigPageFor(destination settings.Destination, pane *settings.Pane) tea.Cmd {
	var service tea.Msg
	if pane != nil {
		service = settingsServiceMessage(pane.Service)
	}
	m.ConfigPage = fields.ForDestination(m.Conn, destination, pane, service)
	return m.openScreen(AppStateConfigPage, &m.ConfigPage)
}

// openPersonasPage uses the active workspace, while each row keeps its actual
// catalog scope (including global fallback). It does not change session intent.
func (m *Workspace) openPersonasPage() tea.Cmd {
	if m.State == AppStatePersonasPage {
		return nil
	}
	workspace := m.Workspace
	if m.ActiveSession != nil {
		workspace = m.ActiveSession.Workspace
	}
	m.personasPageReturn = m.State
	m.PersonasPage = personas.NewPage(m.Conn, workspace, m.Graphemes, editorCommand)
	return m.openScreen(AppStatePersonasPage, &m.PersonasPage)
}

func (m *Workspace) openTreePicker(forkOnly bool) tea.Cmd {
	if m.ActiveSession == nil {
		return nil
	}
	if forkOnly {
		m.TreePicker = tree.NewFork(m.Conn, m.ActiveSession.ID)
	} else {
		m.TreePicker = tree.New(m.Conn, m.ActiveSession.ID)
	}
	return m.openScreen(AppStateTreePicker, &m.TreePicker)
}

func (m *Workspace) openQuota() tea.Cmd {
	m.Quota = quota.New(m.Conn)
	return m.openScreen(AppStateQuota, &m.Quota)
}

// openUsage opens the usage screen, which is not scoped to a session.
func (m *Workspace) openUsage() tea.Cmd {
	m.Usage = usage.New(m.Conn)
	return m.openScreen(AppStateUsage, &m.Usage)
}

func (m *Workspace) openContextInspector() tea.Cmd {
	if m.ActiveSession == nil {
		return nil
	}
	m.ContextInspector = contextscreen.New(m.Conn, m.ActiveSession.ID)
	return m.openScreen(AppStateContextInspector, &m.ContextInspector)
}

// openFolderPicker offers the session another folder; a retry is the turn
// its missing folder refused.
func (m *Workspace) openFolderPicker(retry *folder.Retry) tea.Cmd {
	if m.ActiveSession == nil {
		return nil
	}
	m.FolderPicker.Close()
	m.FolderPicker = folder.NewPicker(folder.FromDaemon(m.Conn, m.sessionCondition), *m.ActiveSession, retry, m.Tick)
	m.folderReturn = AppStateChat
	return m.openScreen(AppStateFolderPicker, &m.FolderPicker)
}

// openFolderBrowser lists sessions by folder, from the sessions view.
func (m *Workspace) openFolderBrowser(query string) tea.Cmd {
	m.FolderPicker.Close()
	m.FolderPicker = folder.NewBrowser(folder.FromDaemon(m.Conn, nil), m.Workspace, query, m.Tick)
	m.folderReturn = AppStateSessionPicker
	return m.openScreen(AppStateFolderPicker, &m.FolderPicker)
}

// moved takes the daemon's answer to moving the session on screen.
func (m *Workspace) moved(msg folder.MovedMsg) tea.Cmd {
	if m.ActiveSession == nil || msg.SessionID != m.ActiveSession.ID {
		return nil
	}
	if msg.Err != nil {
		if m.State == AppStateFolderPicker {
			m.FolderPicker.Refused(msg.Err)
		} else {
			m.AddError(chrome.OperationError(msg.Err, "Could not move this session: ", "The session may have moved. Check its folder before trying again."))
		}
		return m.refusedConfigurationCmd(msg.Err)
	}
	if msg.Session != nil && msg.Session.ETag != "" {
		m.ActiveSession.ETag = msg.Session.ETag
	}
	m.ActiveSession.Workspace, m.ActiveSession.Location, m.Workspace = msg.Workspace, msg.Location, msg.Workspace
	m.updateSession(*m.ActiveSession)
	m.State = AppStateChat
	return m.Chat.Moved(*m.ActiveSession, msg.Retry)
}

// Close releases this application's reads and subscriptions. Shared daemon
// work and admitted mutations continue independently of the terminal.
func (m *Workspace) Close() tea.Cmd {
	m.Chat.Close()
	m.Agents.Close()
	m.ModelPicker.Close()
	m.FolderPicker.Close()
	cleanup := m.Login.Close()
	attached := m.attachedTo
	if attached == nil {
		return cleanup
	}
	// the caller runs one command, so the attached view's cleanup and the
	// forward's teardown run inside it
	m.attachedTo = nil
	inner := attached.app.Close()
	return func() tea.Msg {
		for _, c := range []tea.Cmd{inner, cleanup} {
			if c != nil {
				c()
			}
		}
		attached.attachment.Close()
		return nil
	}
}

// titleMode is how the client names its terminal window, read once from
// ALBEDO_WINDOW_TITLE. It is off unless asked for: session names can be
// private, and a title shows in taskbars, tmux status lines and screen shares.
// "name" (or on, 1, true, yes) names the active session; "id" also appends the
// full session ID so a window manager script can find the window that holds it.
type titleMode int

const (
	titleOff titleMode = iota
	titleName
	titleWithID
)

func windowTitleMode() titleMode {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ALBEDO_WINDOW_TITLE"))) {
	case "name", "on", "1", "true", "yes":
		return titleName
	case "id":
		return titleWithID
	default:
		return titleOff
	}
}

// windowTitleNameLimit caps the session name in runes; the ID is never cut,
// since a truncated ID would match the wrong window.
const windowTitleNameLimit = 120

func windowTitle(mode titleMode, session *daemon.Session) string {
	if mode == titleOff {
		return ""
	}
	if session == nil {
		return "albedo"
	}
	name := titleText(session.Title, windowTitleNameLimit)
	if name == "" {
		name = "albedo"
	} else {
		name += " — albedo"
	}
	if mode == titleWithID {
		if id := titleText(session.ID, 0); id != "" {
			name += " [" + id + "]"
		}
	}
	return name
}

// titleText makes untrusted text safe for an OSC title payload: escape
// sequences are stripped, then control and format runes (bidi overrides
// included) are dropped. A zero limit keeps every rune.
func titleText(text string, limit int) string {
	var b strings.Builder
	n := 0
	for _, r := range ansi.Strip(text) {
		if !unicode.IsPrint(r) {
			continue
		}
		b.WriteRune(r)
		n++
		if limit > 0 && n == limit {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func pageTheme() terminalui.Chrome { return chrome.PageChrome() }

const (
	TonePlain   = daemon.TonePlain
	ToneActive  = daemon.ToneActive
	ToneWarning = daemon.ToneWarning
	ToneMuted   = daemon.ToneMuted
)

type (
	PageRow      = daemon.PageRow
	PageAction   = daemon.PageAction
	PageGlance   = daemon.PageGlance
	PageDocument = daemon.PageDocument
)
