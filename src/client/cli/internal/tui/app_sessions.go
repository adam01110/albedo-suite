package tui

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"albedo/cli/internal/daemon"

	"albedo/cli/internal/tui/chrome"

	tea "charm.land/bubbletea/v2"
)

func (m *Workspace) handleSessionResults(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case sessionFactsMsg:
		return m.handleSessionFactsMsg(msg), true
	case SessionPreviewMsg:
		var cmd tea.Cmd
		m.SessionPicker, cmd = m.SessionPicker.Update(msg)
		return cmd, true
	case sessionDeletedMsg:
		return m.handleSessionDeletedMsg(msg), true
	case chrome.SessionRenameMsg:
		m.SessionGen++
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
		m.SessionPicker.ForgetPreview(id)
	}
	m.Sessions = slices.DeleteFunc(m.Sessions, func(s daemon.Session) bool { return slices.Contains(deleted, s.ID) })
	m.updateSessionPickerItems()
	if !msg.Result.OK || msg.Result.Truncated {
		m.AddNotice(msg.Result.Message)
		m.SessionPicker.notice = msg.Result.Message
		m.SessionGen++
		return m.loadSessionsCmd(m.SessionGen, msg.Result.Message)
	}
	return nil
}

func (m *Workspace) handleSessionRenamedMsg(msg chrome.SessionRenamedMsg) tea.Cmd {
	var cmd tea.Cmd
	if m.State == AppStateAgents {
		m.Agents, cmd = m.Agents.Update(msg)
	}
	if msg.Err != nil {
		m.SessionPicker.notice = chrome.OperationError(msg.Err, "Could not rename the session: ", "The session name may have changed. Refresh the session list before trying again.")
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
	m.SessionPicker.notice = ""
	return cmd
}

func (m *Workspace) handleSessionsLoadedMsg(msg sessionsLoadedMsg) tea.Cmd {
	if msg.Gen != m.SessionGen {
		return nil
	}
	m.listingSessions = false
	if msg.Err != nil {
		m.SessionPicker.Loading = false
		m.AddError("Could not load sessions: " + msg.Err.Error())
		return nil
	}
	m.SessionPicker.TotalCost = msg.TotalCost
	m.applySessionList(msg.Sessions)

	m.ClearNotices()
	if msg.Notice != "" {
		m.AddNotice(msg.Notice)
		m.SessionPicker.notice = msg.Notice
	}
	return m.SessionPicker.PreviewCmd()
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
	if msg.Gen != m.SessionGen && (msg.Handle == nil || m.pendingCreations[msg.Handle.ID()].Handle == nil) {
		return nil
	}
	if cmd, handled := m.handlePendingSessionCreated(msg); handled {
		return cmd
	}
	if msg.Gen != m.SessionGen || m.State == AppStatePersonasPage {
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
	return m.setChatSession(msg.Session, true)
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
		m.AddError("Session operation " + msg.Handle.ID() + " expired; its outcome is unresolved.")
		return nil, true
	}
	if msg.Err != nil {
		if _, uncertain := errors.AsType[*daemon.UncertainOutcomeError](msg.Err); uncertain {
			m.AddError("Not sure whether that session was created. Checking…")
			return creationRecoveryCmd(m.Tick, msg.Handle, msg.Gen), true
		}
		if api, ok := errors.AsType[*daemon.APIError](msg.Err); ok && (api.Code == "operation_unknown" || api.StatusCode >= 500) {
			return creationRecoveryCmd(m.Tick, msg.Handle, msg.Gen), true
		}
	}
	delete(m.pendingCreations, msg.Handle.ID())
	return nil, false
}

// sessionFilter is the filter the start screen lists under: the saved one,
// each field replaced by the tokens typed in the search, and those typed tokens.
func (m *Workspace) sessionFilter() (filter, typed daemon.SessionFilter) {
	text, inline := daemon.ParseSessionQuery(m.SessionPicker.SearchInput.Value())
	typed = m.SessionPicker.TypedFilter().Over(inline)
	return daemon.AppliedFilter(prefs.sessionFilter(), typed, text), typed
}

// relistForFilter lists again when typing has changed what the list is under.
func (m *Workspace) relistForFilter() tea.Cmd {
	if m.SessionPicker.ArchiveView {
		return nil
	}
	if filter, _ := m.sessionFilter(); filter.Equal(m.listedFilter) {
		return nil
	}
	m.SessionGen++
	return m.loadSessionsCmd(m.SessionGen)
}

// SessionsUnderSavedFilter is the start screen's first listing: the sessions
// under the saved filter. It is whole when the filter asks nothing or the
// daemon cannot say.
func SessionsUnderSavedFilter(ctx context.Context, conn *daemon.Connection, whole []daemon.Session) []daemon.Session {
	filter := prefs.sessionFilter()
	if filter.Equal(daemon.SessionFilter{}) {
		return whole
	}
	listed, err := daemon.ListSessionsUnder(ctx, conn, filter, true)
	if err != nil {
		return whole
	}
	return listed
}

func (m *Workspace) loadSessionsCmd(gen int, notices ...string) tea.Cmd {
	m.listingSessions = true
	filter, typed := m.sessionFilter()
	keepPins := typed.Worktree == nil
	m.SessionPicker.Filter = filter.Chips(typed)
	m.listedFilter = filter
	conn := m.Conn
	notice := ""
	if len(notices) > 0 {
		notice = notices[0]
	}
	return func() tea.Msg {
		if conn == nil {
			return sessionsLoadedMsg{Err: errors.New("daemon connection unavailable"), Gen: gen}
		}
		sessions, total, err := daemon.ListSessionsUnderWithTotal(context.Background(), conn, filter, keepPins)
		return sessionsLoadedMsg{Sessions: sessions, TotalCost: total, Err: err, Gen: gen, Notice: notice}
	}
}

func (m *Workspace) renameSessionCmd(rename chrome.SessionRenameMsg) tea.Cmd {
	conn := m.Conn
	return func() tea.Msg {
		if conn == nil {
			return chrome.SessionRenamedMsg{SessionRenameMsg: rename, Err: errors.New("daemon connection unavailable")}
		}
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
	m.SessionGen++
	conn := m.Conn
	return func() tea.Msg {
		if conn == nil {
			return sessionDeletedMsg{ID: id, Err: errors.New("daemon connection unavailable")}
		}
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

func (m *Workspace) createSessionCmd(gen int, workspace, persona string) tea.Cmd {
	conn := m.Conn
	return func() tea.Msg {
		if conn == nil {
			return sessionCreatedMsg{Err: errors.New("daemon connection unavailable"), Gen: gen}
		}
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

func creationRecoveryCmd(tick TickFunc, handle *daemon.OperationHandle, gen int) tea.Cmd {
	return useTick(tick, 15*time.Second, func(time.Time) tea.Msg { return sessionCreationRecoveryMsg{Handle: handle, Gen: gen} })
}

// updateSessionPickerItems hands the sessions screen the listing it draws. The
// screen keeps the listing rather than a copy and builds its rows when it is
// drawn, so a refresh in the chat costs one slice header.
func (m *Workspace) updateSessionPickerItems() {
	m.SessionPicker.SetSessions(m.Sessions, m.ActiveSession)
}

func (m *Workspace) setChatSession(s daemon.Session, prepend bool) tea.Cmd {
	m.SessionGen++
	m.afterReset = ""
	if m.pendingBySession == nil {
		m.pendingBySession = make(map[string]pendingSessionIntents)
	}
	if m.Chat.SessionID != "" {
		if len(m.Chat.pendingUsers) == 0 && len(m.Chat.pendingContinuations) == 0 {
			delete(m.pendingBySession, m.Chat.SessionID)
		} else {
			m.pendingBySession[m.Chat.SessionID] = pendingSessionIntents{users: slices.Clone(m.Chat.pendingUsers), continuations: maps.Clone(m.Chat.pendingContinuations)}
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
	if c := m.SessionPicker.previews[s.ID]; c != nil && !c.loading && !c.err && c.stamp == stampOf(s) {
		m.Chat.openingPreview = c.recent
	}
	return tea.Batch(cmd, m.recordOpenCmd(s.ID))
}

func (m *Workspace) newSessionCmd() tea.Cmd { return m.newSessionCmdFor(m.Workspace) }

func (m *Workspace) openSessionPersonaPicker() tea.Cmd {
	if m.State == AppStatePersonaPicker && m.personaChanging {
		return nil
	}
	m.personaGen++
	gen, conn, session := m.personaGen, m.Conn, *m.ActiveSession
	m.personaForSession, m.personaDefaults = true, false
	m.personaChanging = false
	m.personaReturnState = AppStateChat
	m.personaError = ""
	// Keep the configuration this screen opened on; do not read a newer ETag
	// behind the user's back before making the change.
	m.personaSession = session
	m.personaLoading = true
	m.PersonaPicker = PickerModel{}
	m.State = AppStatePersonaPicker
	return listPersonasCmd(conn, session.Workspace, gen, true)
}

func (m *Workspace) newSessionCmdFor(workspace string) tea.Cmd {
	m.SessionGen++
	gen, conn := m.SessionGen, m.Conn
	if m.State != AppStatePersonaPicker {
		m.personaReturnState = m.State
	}
	m.personaForSession, m.personaChanging = false, false
	m.personaWorkspace = workspace
	m.personaLoading = true
	m.PersonaPicker = PickerModel{}
	m.State = AppStatePersonaPicker
	return listPersonasCmd(conn, workspace, gen, false)
}

func listPersonasCmd(conn *daemon.Connection, workspace string, gen int, forSession bool) tea.Cmd {
	return func() tea.Msg {
		if conn == nil {
			return personasLoadedMsg{Err: errors.New("daemon connection unavailable"), Gen: gen, ForSession: forSession}
		}
		personas, err := daemon.ListPersonas(context.Background(), conn, workspace)
		if unavailable, ok := errors.AsType[*daemon.APIError](err); ok && unavailable.StatusCode == http.StatusNotFound {
			err = nil
		}
		return personasLoadedMsg{Personas: personas, Err: err, Gen: gen, ForSession: forSession}
	}
}
