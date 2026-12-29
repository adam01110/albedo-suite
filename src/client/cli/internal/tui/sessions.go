package tui

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"albedo/cli/internal/attach"
	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/tui/chat/localprompt"
	"albedo/cli/internal/tui/screens/pickers/folder"
	"albedo/cli/internal/tui/screens/pickers/folder/transfer"
	"albedo/cli/internal/tui/screens/pickers/personas"
	sessionlist "albedo/cli/internal/tui/screens/pickers/sessions"
	"albedo/cli/internal/tui/screens/screenstate"
	"albedo/cli/internal/tui/screens/settings/fields"
)

func (m *Workspace) handleSessionResults(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case sessionFactsMsg:
		return m.handleSessionFactsMsg(msg), true
	case sessionlist.PreviewMsg, sessionlist.SearchDueMsg, sessionlist.SearchMsg:
		var cmd tea.Cmd
		m.SessionPicker, cmd = m.SessionPicker.Update(msg)
		return cmd, true
	case sessionDeletedMsg:
		return m.handleSessionDeletedMsg(msg), true
	case chrome.SessionRenameMsg:
		m.ListingGen++
		return m.renameSessionCmd(msg), true
	case chrome.SessionRenamedMsg:
		return m.handleSessionRenamedMsg(msg), true
	case sessionsLoadedMsg:
		return m.handleSessionsLoadedMsg(msg), true
	case sessionCreationPreparedMsg:
		return m.handleSessionCreationPreparedMsg(msg), true
	case sessionCreationRecoveryMsg:
		return m.handleSessionCreationRecoveryMsg(msg), true
	case sessionCreatedMsg:
		return m.handleSessionCreatedMsg(msg), true
	}
	return nil, false
}

func (m *Workspace) handleSessionFactsMsg(msg sessionFactsMsg) tea.Cmd {
	if msg.Gen != m.SessionFactsGen {
		return nil
	}
	m.refreshingSession = false
	previousModel, previousProfile := m.Chat.Model, m.Chat.Provider
	cmd := m.applySessionFacts(msg)
	if m.Chat.Model != previousModel || m.Chat.Provider != previousProfile {
		cmd = tea.Batch(cmd, m.Chat.modelNameCmd())
	}
	if m.sessionRefreshPending {
		m.sessionRefreshPending = false
		return tea.Batch(cmd, m.refreshSessionFactsCmd())
	}
	return cmd
}

func (m *Workspace) handleSessionDeletedMsg(msg sessionDeletedMsg) tea.Cmd {
	if msg.Err != nil {
		m.AddError(chrome.OperationError(msg.Err, "Could not delete the session: ", "The session may already be deleted. Refresh the session list before trying again."))
		return nil
	}
	m.ClearNotices()
	if msg.Result == nil {
		return nil
	}
	deleted := slices.Clone(msg.Result.DeletedIDs)
	if msg.Result.OK && !slices.Contains(deleted, msg.ID) {
		deleted = append(deleted, msg.ID)
	}
	for _, id := range deleted {
		delete(m.pendingBySession, id)
	}
	m.Sessions = slices.DeleteFunc(m.Sessions, func(s daemon.Session) bool { return slices.Contains(deleted, s.ID) })
	m.SessionPicker.ApplyDeletion(deleted, m.Sessions, m.ActiveSession, msg.Result)
	if !msg.Result.OK || msg.Result.Truncated {
		relist := m.loadSessionsCmd(msg.Result.Message)
		m.AddNotice(msg.Result.Message)
		return relist
	}
	return nil
}

func (m *Workspace) handleSessionRenamedMsg(msg chrome.SessionRenamedMsg) tea.Cmd {
	var cmd tea.Cmd
	if m.State == AppStateAgents {
		m.Agents, cmd = m.Agents.Update(msg)
	}
	m.SessionPicker.ApplyRenameResult(msg.Err)
	if msg.Err != nil {
		return tea.Batch(cmd, m.refusedConfigurationCmd(msg.Err))
	}
	if current, ok := m.session(msg.Configuration.Value.ID); ok {
		current.ETag = msg.Configuration.ETag
		if msg.Configuration.Value.Name != nil {
			current.Title = *msg.Configuration.Value.Name
		} else {
			current.Title = current.AutomaticTitle
		}
		m.updateSession(current)
	}
	return cmd
}

func (m *Workspace) handleSessionsLoadedMsg(msg sessionsLoadedMsg) tea.Cmd {
	if msg.Gen != m.ListingGen {
		return nil
	}
	m.listingSessions = false
	if msg.Err != nil {
		m.AddError(m.SessionPicker.ListingFailed(msg.Err))
		return nil
	}
	m.SessionPicker.TotalCost = msg.TotalCost
	m.applySessionList(msg.Sessions)
	if msg.Notice != "" {
		m.AddNotice(msg.Notice)
	}
	return m.SessionPicker.ListingLoaded(msg.Notice)
}

func (m *Workspace) handleSessionCreationPreparedMsg(msg sessionCreationPreparedMsg) tea.Cmd {
	if m.pendingCreations == nil {
		m.pendingCreations = make(map[string]pendingOperation)
	}
	// Record the handle before admission so navigation cannot discard an uncertain result.
	m.pendingCreations[msg.Handle.ID()] = pendingOperation{Handle: msg.Handle}
	return func() tea.Msg {
		session, err := daemon.CreateSessionOperation(context.Background(), msg.Conn, msg.Handle)
		return sessionCreatedMsg{Session: session, Err: err, Gen: msg.Gen, Handle: msg.Handle}
	}
}

func (m *Workspace) handleSessionCreationRecoveryMsg(msg sessionCreationRecoveryMsg) tea.Cmd {
	if pending, exists := m.pendingCreations[msg.Handle.ID()]; !exists || pending.Expired {
		return nil
	}
	conn, handle, gen := m.Conn, msg.Handle, msg.Gen
	return func() tea.Msg {
		session, err := daemon.ResolveCreation(context.Background(), conn, handle)
		return sessionCreatedMsg{Session: session, Err: err, Handle: handle, Gen: gen}
	}
}

func (m *Workspace) handleSessionCreatedMsg(msg sessionCreatedMsg) tea.Cmd {
	if msg.Gen != m.CreationGen && (msg.Handle == nil || m.pendingCreations[msg.Handle.ID()].Handle == nil) {
		return nil
	}
	if cmd, handled := m.handlePendingSessionCreated(msg); handled {
		return cmd
	}
	if msg.Gen == m.CreationGen {
		m.leaveCreating()
	}
	if msg.Gen != m.CreationGen || m.State == AppStatePersonasPage {
		if msg.Err != nil {
			m.AddError(msg.Err.Error())
			return nil
		}
		if !slices.ContainsFunc(m.Sessions, func(session daemon.Session) bool { return session.ID == msg.Session.ID }) {
			m.Sessions = append(m.Sessions, msg.Session)
		}
		m.updateSessionPickerItems()
		m.ClearNotices()
		m.AddNotice("Recovered the created session " + msg.Session.ID)
		return nil
	}
	if msg.Err != nil && m.State == AppStateFolderPicker {
		m.FolderPicker.Refused(errors.New(chrome.OperationError(msg.Err, "", "The session may already exist. Check the session list before creating another.")))
		return nil
	}
	if msg.Err != nil {
		m.AddError(chrome.OperationError(msg.Err, "Could not create a session: ", "The session may already exist. Check the session list before creating another."))
		return nil
	}
	m.ClearNotices()
	return m.setChatSession(msg.Session, true)
}

// leaveCreating puts back the screen "new session" was chosen on, where a
// failure is shown.
func (m *Workspace) leaveCreating() {
	if m.State == AppStatePersonaPicker && m.PersonaPicker.Creating() {
		m.State = m.personaReturnState
		m.ClearNotices()
	}
}

func (m *Workspace) handlePendingSessionCreated(msg sessionCreatedMsg) (tea.Cmd, bool) {
	if msg.Handle == nil {
		return nil, false
	}
	if m.pendingCreations == nil {
		m.pendingCreations = make(map[string]pendingOperation)
	}
	m.pendingCreations[msg.Handle.ID()] = pendingOperation{Handle: msg.Handle}
	if daemon.IsOperationExpired(msg.Err) {
		pending := m.pendingCreations[msg.Handle.ID()]
		pending.Expired = true
		m.pendingCreations[msg.Handle.ID()] = pending
		if msg.Gen == m.CreationGen {
			m.leaveCreating()
		}
		m.AddError("Session operation " + msg.Handle.ID() + " expired; its outcome is unresolved.")
		return nil, true
	}
	if msg.Err != nil {
		_, uncertain := errors.AsType[*daemon.UncertainOutcomeError](msg.Err)
		api, refused := errors.AsType[*daemon.APIError](msg.Err)
		if uncertain || refused && (api.Code == "operation_unknown" || api.StatusCode >= 500) {
			m.reportUncertainCreation(msg.Gen)
			return creationRecoveryCmd(m.Tick, msg.Handle, msg.Gen), true
		}
	}
	delete(m.pendingCreations, msg.Handle.ID())
	return nil, false
}

// reportUncertainCreation says that a creation is still being checked. The
// picker keeps waiting for it, and escape leaves the message behind.
func (m *Workspace) reportUncertainCreation(gen creationGen) {
	if gen == m.CreationGen && m.State == AppStatePersonaPicker {
		m.PersonaPicker, _ = m.PersonaPicker.Update(personas.CreationUncertainMsg{})
	}
	m.AddError("Not sure whether that session was created. Checking…")
}

// sessionFilter is the filter the start screen lists under: the saved one,
// each field replaced by the tokens typed in the search, and those typed tokens.
func (m *Workspace) sessionFilter() (filter, typed daemon.SessionFilter) {
	return m.SessionPicker.AppliedFilter()
}

// relistForFilter lists again when typing has changed what the list is under.
func (m *Workspace) relistForFilter() tea.Cmd {
	if m.SessionPicker.ArchiveView {
		return nil
	}
	if filter, _ := m.sessionFilter(); filter.Equal(m.listedFilter) {
		return nil
	}
	return m.loadSessionsCmd()
}

// SessionsUnderSavedFilter is the start screen's first listing: the sessions
// under the saved filter. A failed read returns the original rows and the error.
func SessionsUnderSavedFilter(ctx context.Context, conn *daemon.Connection, whole []daemon.Session) ([]daemon.Session, error) {
	filter := fields.CurrentPreferences().SessionFilterValue()
	if filter.Equal(daemon.SessionFilter{}) {
		return whole, nil
	}
	listed, err := daemon.ListSessionsUnder(ctx, conn, filter, true)
	if err != nil {
		return whole, err
	}
	return listed, nil
}

// loadSessionsCmd lists the sessions again. Messages clear when the listing is
// asked for, not when it lands, so it never wipes one reported meanwhile.
func (m *Workspace) loadSessionsCmd(notices ...string) tea.Cmd {
	m.ListingGen++
	gen := m.ListingGen
	m.ClearNotices()
	m.listingSessions = true
	filter, typed := m.SessionPicker.SyncChips()
	keepPins := typed.Worktree == nil
	m.listedFilter = filter
	conn := m.Conn
	notice := ""
	if len(notices) > 0 {
		notice = notices[0]
	}
	return func() tea.Msg {
		sessions, total, err := daemon.ListSessionsUnderWithTotal(context.Background(), conn, filter, keepPins)
		return sessionsLoadedMsg{Sessions: sessions, TotalCost: total, Err: err, Gen: gen, Notice: notice}
	}
}

func (m *Workspace) renameSessionCmd(rename chrome.SessionRenameMsg) tea.Cmd {
	conn := m.Conn
	return func() tea.Msg {
		etag := rename.ETag
		if etag == "" {
			current, err := currentCondition(conn, rename.ID)
			if err != nil {
				return chrome.SessionRenamedMsg{SessionRenameMsg: rename, Err: err}
			}
			etag = current.ETag
		}
		s, err := daemon.RenameSession(context.Background(), conn, rename.ID, rename.Name, etag)
		return chrome.SessionRenamedMsg{SessionRenameMsg: rename, Configuration: s, Err: err}
	}
}

func (m *Workspace) deleteSessionCmd(id string, condition daemon.SessionCondition) tea.Cmd {
	m.ListingGen++
	conn := m.Conn
	return func() tea.Msg {
		if condition.ETag == "" || condition.FamilyRevision == "" {
			current, err := currentCondition(conn, id)
			if err != nil {
				return sessionDeletedMsg{ID: id, Err: err}
			}
			condition = current
		}
		result, err := daemon.DeleteSession(context.Background(), conn, id, true, condition)
		return sessionDeletedMsg{ID: id, Err: err, Result: &result}
	}
}

// currentCondition reads validators missing from a selected session row.
func currentCondition(conn *daemon.Connection, id string) (daemon.SessionCondition, error) {
	current, err := daemon.GetSession(context.Background(), conn, id)
	return daemon.SessionCondition{ETag: current.ETag, FamilyRevision: current.FamilyRevision}, err
}

func (m *Workspace) createSessionCmd(gen creationGen, workspace, persona string) tea.Cmd {
	conn := m.Conn
	return func() tea.Msg {
		request := daemon.CreateSessionRequest{Workspace: workspace}
		if persona != "" {
			definition, _, err := daemon.GetPersona(context.Background(), conn, workspace, persona)
			if err != nil {
				return sessionCreatedMsg{Err: err, Gen: gen}
			}
			prompts := daemon.PersonaPrompts(definition)
			request.Prompts = &prompts
			request.AssistantName = &definition.Name
			if err := daemon.ApplyPersonaDefaults(definition, &request, false); err != nil {
				return sessionCreatedMsg{Err: err, Gen: gen}
			}
		}
		handle, err := daemon.NewCreation(request)
		if err != nil {
			return sessionCreatedMsg{Err: err, Gen: gen}
		}
		return sessionCreationPreparedMsg{Conn: conn, Handle: handle, Gen: gen}
	}
}

func creationRecoveryCmd(tick screenstate.TickFunc, handle *daemon.OperationHandle, gen creationGen) tea.Cmd {
	return screenstate.After(tick, 15*time.Second, func(time.Time) tea.Msg { return sessionCreationRecoveryMsg{Handle: handle, Gen: gen} })
}

// updateSessionPickerItems hands the sessions screen the listing it draws. The
// screen keeps the listing rather than a copy and builds its rows when it is
// drawn, so a refresh in the chat costs one slice header.
func (m *Workspace) updateSessionPickerItems() {
	m.SessionPicker.SetSessions(m.Sessions, m.ActiveSession)
}

func (m *Workspace) setChatSession(s daemon.Session, prepend bool) tea.Cmd {
	m.ListingGen++
	m.CreationGen++
	m.afterReset = ""
	if m.pendingBySession == nil {
		m.pendingBySession = make(map[string]pendingSessionIntents)
	}
	if m.Chat.SessionID != "" {
		if pending, ok := m.Chat.savedIntents(); ok {
			m.pendingBySession[m.Chat.SessionID] = pending
		} else {
			delete(m.pendingBySession, m.Chat.SessionID)
		}
	}
	m.Chat.Close()
	// A read in flight answers for the session that is going away.
	m.refreshingSession, m.sessionRefreshPending = false, false
	session := s
	m.ActiveSession = &session
	if prepend && !slices.ContainsFunc(m.Sessions, func(listed daemon.Session) bool { return listed.ID == s.ID }) {
		m.Sessions = append([]daemon.Session{s}, m.Sessions...)
	}
	m.updateSession(s)
	m.Chat = m.newChatModel(&session)
	m.Chat.SetSize(m.Width, m.Height)
	m.State = AppStateChat
	m.CatalogGen++
	// A listing carries no configuration validator, and a change is only
	// conditional on the one the client observed.
	return tea.Batch(m.Chat.Init(), m.loadCommandCatalogCmd(m.CatalogGen), m.refreshSessionFactsCmd())
}

// openSession makes session the chat on screen.
func (m *Workspace) openSession(s daemon.Session) tea.Cmd {
	m.ClearNotices()
	cmd := m.setChatSession(s, false)
	m.Chat.seedOpeningPreview(&m.SessionPicker, s)
	return tea.Batch(cmd, m.recordOpenCmd(s.ID))
}

func (m *Workspace) newSessionCmd() tea.Cmd { return m.newSessionCmdFor(m.Workspace) }

func (m *Workspace) openSessionPersonaPicker() tea.Cmd {
	if m.State == AppStatePersonaPicker && m.PersonaPicker.Changing() {
		return nil
	}
	m.personaReturnState = AppStateChat
	m.PersonaPicker = personas.NewForSession(m.Conn, *m.ActiveSession)
	m.PersonaPicker.SetSize(m.Width, m.Height)
	m.State = AppStatePersonaPicker
	return m.PersonaPicker.Init()
}

func (m *Workspace) newSessionCmdFor(workspace string) tea.Cmd {
	m.CreationGen++
	if m.State != AppStatePersonaPicker {
		m.personaReturnState = m.State
	}
	m.PersonaPicker = personas.NewForNewSession(m.Conn, workspace)
	m.PersonaPicker.SetSize(m.Width, m.Height)
	m.State = AppStatePersonaPicker
	return m.PersonaPicker.Init()
}

func (m *Workspace) session(id string) (daemon.Session, bool) {
	if m.ActiveSession != nil && m.ActiveSession.ID == id {
		return *m.ActiveSession, true
	}
	if i := slices.IndexFunc(m.Sessions, func(s daemon.Session) bool { return s.ID == id }); i >= 0 {
		return m.Sessions[i], true
	}
	return daemon.Session{}, false
}

func (m *Workspace) updateSession(session daemon.Session) {
	if i := slices.IndexFunc(m.Sessions, func(s daemon.Session) bool { return s.ID == session.ID }); i >= 0 {
		m.Sessions[i] = session
	}
	if m.ActiveSession != nil && m.ActiveSession.ID == session.ID {
		captured := session
		m.ActiveSession = &captured
	}
	m.updateSessionPickerItems()
}

func (m *Workspace) applySessionList(sessions []daemon.Session) {
	// The reply is the client's listing: the sessions screen shares it rather
	// than keeping a copy of it.
	m.Sessions = sessions
	if m.ActiveSession != nil {
		if i := slices.IndexFunc(sessions, func(s daemon.Session) bool { return s.ID == m.ActiveSession.ID }); i >= 0 {
			// Listings omit details available from a session snapshot.
			captured := *m.ActiveSession
			listed := sessions[i]
			captured.Title, captured.Pinned, captured.Archived, captured.Opens = listed.Title, listed.Pinned, listed.Archived, listed.Opens
			if listed.ETag != "" {
				captured.ETag = listed.ETag
			}
			m.ActiveSession = &captured
		}
	}
	m.updateSessionPickerItems()
}

// sessionFactsMsg is the session representation a refresh read.
type sessionFactsMsg struct {
	Session   daemon.Session
	Err       error
	SessionID string
	Gen       int
}

// refreshSessionFactsCmd reads the active session again. The daemon changes it
// under the session: a command, another client, or the session's own compaction
// can save its configuration, and a child spawns or closes beside it, so a copy
// observed before any of them is refused when it is used. One read in flight at
// a time answers all of them, and one that arrives meanwhile is read once more.
func (m *Workspace) refreshSessionFactsCmd() tea.Cmd {
	if m.ActiveSession == nil {
		return nil
	}
	if m.refreshingSession {
		m.sessionRefreshPending = true
		return nil
	}
	m.refreshingSession = true
	m.SessionFactsGen++
	conn, id, gen := m.Conn, m.ActiveSession.ID, m.SessionFactsGen
	return func() tea.Msg {
		session, err := daemon.GetSession(context.Background(), conn, id)
		return sessionFactsMsg{SessionID: id, Session: session, Err: err, Gen: gen}
	}
}

// applySessionFacts takes what the daemon reported for the active session: the
// validators its next change has to match, and the values it shows.
func (m *Workspace) applySessionFacts(msg sessionFactsMsg) tea.Cmd {
	if msg.Err != nil || m.ActiveSession == nil || m.ActiveSession.ID != msg.SessionID {
		return nil
	}
	read := msg.Session
	session := *m.ActiveSession
	windowChanged := windowTokens(read.ContextWindow) != windowTokens(session.ContextWindow)
	session.ETag, session.FamilyRevision = read.ETag, read.FamilyRevision
	session.Model, session.Effort, session.Tier, session.Provider, session.Fast = read.Model, read.Effort, read.Tier, read.Provider, read.Fast
	session.ContextWindow = read.ContextWindow
	session.CyberAccess, session.Pending = read.CyberAccess, read.Pending
	if profile, known := m.Profiles.Providers[session.Provider]; known {
		session.Protocol = profile.Protocol
	}
	m.updateSession(session)
	// The footer otherwise keeps the window its own read found.
	m.Chat.applySessionModel(session, windowChanged)
	return m.Chat.syncLocalPrompt(read.ExtensionEnabled)
}

// refusedConfigurationCmd refreshes what a refused conditional change was
// based on. The copy on screen is no longer the daemon's, so the same change
// would keep being refused until the session was closed and opened again, or
// the client restarted.
func (m *Workspace) refusedConfigurationCmd(err error) tea.Cmd {
	// A model change saves the provider default it switches to as well.
	if apiErr, known := errors.AsType[*daemon.APIError](err); known && apiErr.Code == "settings_changed" {
		return m.refreshSettingsCmd()
	}
	if chrome.RefusedConfiguration(err) {
		return m.refreshSessionFactsCmd()
	}
	return nil
}

// windowTokens reads a context window override; zero means none.
func windowTokens(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

// sessionCondition is the observed state a workspace move is conditional on.
func (m *Workspace) sessionCondition() daemon.SessionCondition {
	if m.ActiveSession == nil {
		return daemon.SessionCondition{}
	}
	return daemon.SessionCondition{ETag: m.ActiveSession.ETag, FamilyRevision: m.ActiveSession.FamilyRevision}
}

func (m *Workspace) handleChatLifecycle(msg tea.Msg) (tea.Cmd, bool) {
	// First: forward chat lifecycle messages even while a modal is open.
	sid, forward := m.chatLifecycleSessionID(msg)
	if !forward {
		return nil, false
	}

	m.prepareChatLifecycleUpdate(msg, sid)

	var cmd tea.Cmd
	if m.ActiveSession != nil && sid == m.ActiveSession.ID {
		m.Chat, cmd = m.Chat.Update(msg)
	}
	if event, ok := msg.(ChatStreamEventMsg); ok {
		cmd = tea.Batch(cmd, m.afterChatStreamEvent(event))
	}
	return cmd, true
}

func (m *Workspace) chatLifecycleSessionID(msg tea.Msg) (string, bool) {
	if sid, ok := chatUIEventSessionID(msg); ok {
		return sid, true
	}
	if sid, ok := chatStreamAndOpSessionID(msg); ok {
		return sid, true
	}
	switch sm := msg.(type) {
	case tea.ModeReportMsg:
		return m.Chat.SessionID, sm.Mode == kittyClipboardMode
	case uv.UnknownOscEvent:
		return m.Chat.SessionID, true
	}
	return "", false
}

func chatUIEventSessionID(msg tea.Msg) (string, bool) {
	switch sm := msg.(type) {
	case ChatOlderLoadedMsg:
		return sm.SessionID, true
	case ChatWindowMsg:
		return sm.SessionID, true
	case chatModelNameMsg:
		return sm.SessionID, true
	case ChatEditorFinishedMsg:
		return sm.SessionID, true
	case FileOpenResultMsg:
		return sm.SessionID, true
	case ChatClearCopyStatusMsg:
		return sm.SessionID, true
	case ChatStatusPollMsg:
		return sm.SessionID, true
	case ChatCacheFadeMsg:
		return sm.SessionID, true
	case ChatProgressTickMsg:
		// a tick dropped under a modal would leave the face frozen for good
		return sm.SessionID, true
	case ChatLiveDrawMsg:
		return sm.SessionID, true
	case ChatStatusMsg:
		return sm.SessionID, true
	case ClipboardImagePastedMsg:
		return sm.SessionID, true
	case terminalClipboardTimeoutMsg:
		return sm.SessionID, true
	case terminalClipboardProbeTimeoutMsg:
		return sm.SessionID, true
	}
	return "", false
}

func chatStreamAndOpSessionID(msg tea.Msg) (string, bool) {
	switch sm := msg.(type) {
	case ChatStreamResultMsg:
		return sm.SessionID, true
	case ChatStreamClosedMsg:
		return sm.SessionID, true
	case ChatInterruptMsg:
		return sm.SessionID, true
	case ChatStreamEventMsg:
		return sm.SessionID, true
	case toolImageLoadedMsg:
		return sm.SessionID, true
	case ChatOperationPollMsg:
		return sm.SessionID, true
	case ChatSideQuestionAskedMsg:
		return sm.SessionID, true
	case ChatSideQuestionCancelMsg:
		return sm.SessionID, true
	case ChatSideQuestionContinuedMsg:
		return sm.SessionID, true
	case ChatOperationResolvedMsg:
		return sm.SessionID, true
	case localprompt.Result:
		return sm.Context.SessionID, true
	case ChatTurnSentMsg:
		return sm.SessionID, true
	}
	return "", false
}

func (m *Workspace) prepareChatLifecycleUpdate(msg tea.Msg, sid string) {
	if m.ActiveSession == nil || sid != m.ActiveSession.ID {
		return
	}
	switch sm := msg.(type) {
	case ChatStreamEventMsg:
		if sm.Generation != m.Chat.Generation {
			return
		}
		if sm.Event.Snapshot != nil {
			captured := *sm.Event.Snapshot
			m.updateSession(captured)
		}
		if sm.Event.Type == daemon.EventUser && !sm.Event.Replayed {
			m.ClearNotices()
		}
	case ChatTurnSentMsg:
		if sm.Err == nil {
			m.ClearNotices()
		}
	}
}

func (m *Workspace) afterChatStreamEvent(event ChatStreamEventMsg) tea.Cmd {
	if event.SessionID != m.Chat.SessionID || event.Generation != m.Chat.Generation {
		return nil
	}
	var cmd tea.Cmd
	if event.Event.Type == daemon.EventReset {
		cmd = tea.Batch(cmd, m.refreshSettingsCmd())
		if m.afterReset != "" {
			m.Chat.AddNotice(m.afterReset)
			m.afterReset = ""
		}
	}
	if changed := event.Event.Invalidation; !event.Event.Replayed && changed != nil {
		if changed.Kind == "catalog" {
			m.CatalogGen++
			cmd = tea.Batch(cmd, m.loadCommandCatalogCmd(m.CatalogGen))
		}
		if changed.Kind == "settings" {
			cmd = tea.Batch(cmd, m.refreshSettingsCmd())
		}
		// The configuration resource is what a change is conditional on.
		if changed.Kind == "settings" || changed.Kind == "session" {
			cmd = tea.Batch(cmd, m.refreshSessionFactsCmd())
		}
	}
	return cmd
}

// detachMsg leaves the attached view for this daemon's session list.
type detachMsg struct{}

// attachedApp is a session's new daemon, shown in place of this one's
// screens until it quits.
type attachedApp struct {
	app        *Workspace
	attachment *attach.Attachment
}

// cdTarget is the /cd question's target for typed input, and whether there
// is one: a folder on another host. A local folder moves as it always did.
func cdTarget(workspace, input string) (string, bool) {
	target := folder.ResolveInput(workspace, input)
	_, _, remote := folder.SplitHost(target)
	return target, remote
}

func (m *Workspace) askCD(target string, retry *folder.Retry) tea.Cmd {
	if m.ActiveSession == nil {
		return nil
	}
	question, cmd := transfer.Open(m.Conn, m.ActiveSession.ID, target, retry)
	m.cd = question
	return cmd
}

// handleCD routes the active transfer question and owns its screen changes.
func (m *Workspace) handleCD(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case folder.AskMoveMsg:
		return m.askCD(msg.Target, msg.Retry), true
	case ChatAttachMsg:
		return m.attachMoved(msg), true
	case ChatChecklistMsg:
		return m.reopenChecklist(msg.SessionID), true
	case transfer.AttachmentResult:
		return m.attached(msg), true
	}
	if m.cd == nil {
		return nil, false
	}
	cmd, action, handled := m.cd.Handle(m.Conn, msg)
	if !handled {
		return nil, false
	}
	defer func() { m.Chat.updateTransferStatus(m.cd) }()
	switch action := action.(type) {
	case transfer.Close:
		m.cd = nil
	case transfer.Hide:
		if m.State == AppStateFolderPicker {
			m.FolderPicker.Close()
			m.State = m.folderReturn
		}
	case transfer.KernelMove:
		m.cd = nil
		if m.State == AppStateFolderPicker {
			return m.FolderPicker.StartMove(action.Target, action.Retry), true
		}
		return folder.Move(folder.FromDaemon(m.Conn, m.sessionCondition), action.Session, m.ActiveSession.Workspace, action.Target, action.Retry), true
	case transfer.Checklist:
		m.markMove(action.Session, nil, &action.Pending)
	case transfer.Arrival:
		return m.movedAway(action), true
	}
	return cmd, true
}

func (m *Workspace) movedAway(move transfer.Arrival) tea.Cmd {
	host, _ := daemon.SplitLocation(move.Target)
	m.markMove(move.Session, &daemon.SessionMoved{Host: move.Host, Workspace: move.Target, TransferID: move.Transfer, At: time.Now().UTC().Format(time.RFC3339Nano)}, nil)
	draft := m.Chat.currentDraft().text
	if draft == "" && move.Retry != nil {
		draft = move.Retry.Prompt
	}
	return transfer.Attach(m.Conn, m.openAttachment, transfer.AttachmentTarget{Host: host, Home: move.Home, Session: move.Destination, Draft: draft})
}

// attachMoved opens the chat's moved session where it went.
func (m *Workspace) attachMoved(msg ChatAttachMsg) tea.Cmd {
	moved := m.Chat.moved
	if moved == nil || msg.SessionID != m.Chat.SessionID {
		return nil
	}
	host, _ := daemon.SplitLocation(moved.Workspace)
	m.Chat.attaching("opening it on "+moved.Host+"…", false)
	return transfer.Attach(m.Conn, m.openAttachment, transfer.AttachmentTarget{Host: cmp.Or(host, moved.Host), Session: msg.SessionID, Transfer: moved.TransferID, Draft: msg.Draft})
}

// attached shows the session on its new daemon, or why it could not be
// reached in the moved session's banner.
func (m *Workspace) attached(msg transfer.AttachmentResult) tea.Cmd {
	lost := m.cd.LostState()
	m.cd = nil
	m.Chat.updateTransferStatus(m.cd)
	if msg.Err != nil || m.attachedTo != nil {
		if msg.Attachment != nil {
			msg.Attachment.Close()
		}
		if msg.Err != nil {
			where := msg.Host
			if msg.Home != "" {
				where += " (albedo home " + msg.Home + ")"
			}
			m.Chat.attaching("could not open it on "+where+": "+msg.Err.Error(), true)
		}
		if m.State == AppStateFolderPicker {
			m.FolderPicker.Close()
			m.State = m.folderReturn
		}
		return nil
	}
	m.FolderPicker.Close()
	m.Chat.attaching("", false)
	// this daemon's view of the session stops here; the session list is
	// what the attached view returns to
	m.Chat.Close()
	m.State = AppStateSessionPicker
	session := msg.Session
	child := NewWorkspace(msg.Attachment.Conn, Bootstrap{Sessions: msg.Sessions, Settings: msg.Settings}, &session, session.Workspace, false, m.openBrowser)
	child.nested, child.Tick, child.Graphemes = true, m.Tick, m.Graphemes
	child.Chat.restoreComposer(msg.Draft, "")
	if len(lost) > 0 {
		child.AddNotice("moved here; not restored: " + strings.Join(lost, ", "))
	}
	m.attachedTo = &attachedApp{app: child, attachment: msg.Attachment}
	child.Client.Dispatch(tea.WindowSizeMsg{Width: m.Width, Height: m.Height})
	return child.Client.Init()
}

// updateAttached hands msg to the attached view; it returns false while
// nothing is attached.
func (m *Workspace) updateAttached(msg tea.Msg) (tea.Cmd, bool) {
	if m.attachedTo == nil {
		return nil, false
	}
	switch msg := msg.(type) {
	case detachMsg:
		return m.detach(), true
	case tea.WindowSizeMsg:
		m.Width, m.Height = msg.Width, msg.Height
	}
	return m.attachedTo.app.Client.Dispatch(msg), true
}

// detach closes the attached view and its forward, and shows this daemon's
// session list.
func (m *Workspace) detach() tea.Cmd {
	attached := m.attachedTo
	m.attachedTo = nil
	cleanup := attached.app.Close()
	m.Client.Dispatch(tea.WindowSizeMsg{Width: m.Width, Height: m.Height})
	return tea.Batch(cleanup, func() tea.Msg {
		attached.attachment.Close()
		return nil
	}, m.openSessions())
}

// quit ends the program, or, attached under another view, returns to it.
func (m *Workspace) quit() tea.Cmd {
	if m.nested {
		return func() tea.Msg { return detachMsg{} }
	}
	m.UserQuit = true
	return tea.Quit
}

// reopenChecklist opens a recorded move after returning to the session.
func (m *Workspace) reopenChecklist(sessionID string) tea.Cmd {
	s, ok := m.session(sessionID)
	if !ok || s.MovePending == nil {
		return nil
	}
	question, cmd := transfer.Reopen(m.Conn, sessionID, s.MovePending)
	m.cd = question
	return cmd
}

// markMove records where session id stands in its move, here and in its chat.
func (m *Workspace) markMove(id string, moved *daemon.SessionMoved, pending *daemon.SessionMovePending) {
	if s, ok := m.session(id); ok {
		s.Moved, s.MovePending = moved, pending
		m.updateSession(s)
	}
	m.Chat.applyMove(id, moved, pending)
}
