package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"pgregory.net/rapid"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/testutil/property"
	"albedo/cli/internal/testutil/testwire"
	"albedo/cli/internal/testutil/tuishots"
	"albedo/cli/internal/tui/chat/commandmenu"
	"albedo/cli/internal/tui/chat/localprompt"
	"albedo/cli/internal/tui/chat/transcript"
	"albedo/cli/internal/tui/screens/settings/fields"
)

func TestDirenvQuestionFollowsSessionSelection(t *testing.T) {
	property.Check(t, func(rt *rapid.T) {
		workspace := rapid.SampledFrom([]string{"/project", "host:/project"}).Draw(rt, "workspace")
		local := workspace == "/project"
		session := &daemon.Session{ID: "s", Workspace: workspace}
		chat := newTestChatModel(t, session)
		chat.SetSize(80, 24)
		var probe localprompt.Result
		enabled := false
		for _, selected := range rapid.SliceOfN(rapid.Bool(), 1, 12).Draw(rt, "session snapshots") {
			cmd := chat.syncLocalPrompt(func(name string) bool { return selected && name == "direnv" })
			if (cmd != nil) != (local && selected && !enabled) {
				rt.Fatalf("unexpected status check changing from %v to %v", enabled, selected)
			}
			if cmd != nil {
				// A reply from before a disable and re-enable can still be in flight.
				chat.promptAnswered(probe)
				if chat.localPrompt.Pending() {
					rt.Fatal("accepted an obsolete status reply")
				}
				probe = chat.localPrompt.Request()
				probe.Envrc = "/project/.envrc"
			}
			chat.promptAnswered(probe)
			if chat.localPrompt.Pending() != (local && selected) {
				rt.Fatalf("question pending = %v with direnv selected = %v", chat.localPrompt.Pending(), selected)
			}
			enabled = selected
		}
	})
}

func TestBackgroundJobCountAndRowsNestChildrenUnderCells(t *testing.T) {
	started := time.Unix(1_700_000_000, 0).UnixMilli()
	cellID := "sess-1/call-1"
	count := int64(1)
	m := ChatModel{Status: daemon.AgentStatus{
		KernelJobs: &count,
		RunningJobs: []protocol.KernelJob{
			{ID: cellID, Command: "watch CI pipelines", Kind: "cell", StartedAt: started},
			{ID: "job-1", Command: "cargo test --release", Kind: "command", ParentID: &cellID, StartedAt: started + 5000},
		},
	}}

	if got := m.backgroundJobCount(); got != 1 {
		t.Fatalf("backgroundJobCount() = %d, want 1", got)
	}
	if got := m.agedJobCommands(); !slices.Equal(got, []string{"watch CI pipelines"}) {
		t.Fatalf("agedJobCommands() = %q, want [watch CI pipelines]", got)
	}
	rows := m.jobRows()
	if len(rows) != 2 {
		t.Fatalf("len(jobRows()) = %d, want 2: %+v", len(rows), rows)
	}
	if rows[0].Text != "watch CI pipelines" || rows[1].Text != "  └ cargo test --release" {
		t.Fatalf("unexpected jobRows: %+v", rows)
	}

	m.Status.RunningJobs = m.Status.RunningJobs[1:]
	if got := m.backgroundJobCount(); got != 1 {
		t.Fatalf("promoted backgroundJobCount() = %d, want 1", got)
	}
	promoted := m.jobRows()
	if len(promoted) != 1 || promoted[0].Text != "cargo test --release" {
		t.Fatalf("unexpected promoted jobRows: %+v", promoted)
	}
}

// The daemon lists jobs by random id, so a job starting or ending reorders
// the list; the action row must name the same jobs in the same order anyway.
func TestRunningJobCommandsListEveryCommandOldestFirst(t *testing.T) {
	property.Check(t, func(t *rapid.T) {
		count := rapid.IntRange(0, 6).Draw(t, "count")
		var jobs []protocol.KernelJob
		var want []string
		for i := range count {
			job := protocol.KernelJob{
				ID:        rapid.StringMatching(`[0-9a-f]{8}`).Draw(t, "id"),
				Command:   fmt.Sprintf("cmd %d", i),
				Kind:      rapid.SampledFrom([]string{"cell", "command"}).Draw(t, "kind"),
				StartedAt: int64(1000 + i),
			}
			jobs = append(jobs, job)
			if job.Kind == "command" {
				want = append(want, job.Command)
			}
		}
		shuffled := rapid.Permutation(jobs).Draw(t, "listed order")
		m := ChatModel{Status: daemon.AgentStatus{RunningJobs: shuffled}}
		if got := m.runningJobCommands(); !slices.Equal(got, want) {
			t.Fatalf("runningJobCommands() = %q, want %q", got, want)
		}
	})
}

// What the chat and the workspace do with a submission's or a creation's
// outcome: an expired receipt stops recovery but keeps the intent visible, a
// rejection gives the draft back, and navigation keeps unresolved intents.
// The daemon's admission itself is the daemon package's to test; these feed
// the outcome messages the commands would return.

func intentOutcomeWorkspace(t *testing.T, sessions ...daemon.Session) *Workspace {
	t.Helper()
	app := NewWorkspace(daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil), Bootstrap{Sessions: sessions}, &sessions[0], "/work", false, nil)
	t.Cleanup(func() { app.Chat.Close() })
	app.setChatSession(sessions[0], false)
	return app
}

// submitIntent queues text as the chat would on enter and returns the handle
// its send would carry; the send itself is left to the caller's message.
func submitIntent(t *testing.T, m *ChatModel, text string) *daemon.OperationHandle {
	t.Helper()
	m.TextArea.SetValue(text)
	var cmds []tea.Cmd
	m.submitPrompt(text, &cmds)
	if text == "." {
		for _, pending := range m.pendingContinuations {
			return pending.Handle
		}
	}
	if len(m.pendingUsers) == 0 {
		t.Fatalf("%q was not queued", text)
	}
	return m.pendingUsers[len(m.pendingUsers)-1].Handle
}

func expiredOutcome(handle *daemon.OperationHandle) error {
	return &daemon.UncertainOutcomeError{Operation: "admit input", Handle: handle, Cause: &daemon.APIError{StatusCode: http.StatusGone, Code: "identity_expired"}}
}

func TestExpiredSubmissionsStayUnresolvedWithoutRecoveryOrCapacity(t *testing.T) {
	session, other := daemon.Session{ID: "s", Workspace: "/work"}, daemon.Session{ID: "o", Workspace: "/work"}
	app := intentOutcomeWorkspace(t, session, other)
	var handles []*daemon.OperationHandle
	for range MaxPendingUsers + 1 {
		handle := submitIntent(t, &app.Chat, "unresolved")
		var cmd tea.Cmd
		app.Chat, cmd = app.Chat.Update(ChatTurnSentMsg{SessionID: "s", Generation: app.Chat.Generation, Prompt: "unresolved", Handle: handle, OperationID: handle.ID(), Err: expiredOutcome(handle)})
		if cmd != nil {
			t.Fatal("an expired submission scheduled recovery")
		}
		handles = append(handles, handle)
	}
	if len(app.Chat.pendingUsers) != MaxPendingUsers+1 {
		t.Fatalf("expired submissions consumed the pending capacity: %d kept", len(app.Chat.pendingUsers))
	}
	for _, handle := range handles {
		if _, cmd := app.Chat.Update(ChatOperationPollMsg{SessionID: "s", Generation: app.Chat.Generation, Handle: handle}); cmd != nil {
			t.Fatal("an expired operation resumed polling")
		}
	}

	app.setChatSession(other, false)
	app.setChatSession(session, false)
	if len(app.Chat.pendingUsers) != len(handles) || slices.ContainsFunc(app.Chat.pendingUsers, func(p PendingUserTurn) bool { return !p.Expired }) {
		t.Fatalf("navigation lost an unresolved intent or its expiry: %+v", app.Chat.pendingUsers)
	}
	if _, cmd := app.Chat.Update(ChatOperationPollMsg{SessionID: "s", Generation: app.Chat.Generation, Handle: handles[0]}); cmd != nil {
		t.Fatal("navigation resumed recovery of an expired operation")
	}

	// A durable echo still reconciles an outcome whose receipt expired.
	app.Chat, _ = app.Chat.Update(ChatStreamEventMsg{SessionID: "s", Generation: app.Chat.Generation, Event: daemon.StreamEvent{Type: daemon.EventUser, OperationID: handles[0].ID(), Text: "unresolved"}})
	if slices.ContainsFunc(app.Chat.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == handles[0].ID() }) {
		t.Fatal("the durable user echo did not reconcile the expired intent")
	}
}

func TestNavigationKeepsPendingTurnsAndContinuations(t *testing.T) {
	session, other := daemon.Session{ID: "s", Workspace: "/work"}, daemon.Session{ID: "o", Workspace: "/work"}
	app := intentOutcomeWorkspace(t, session, other)
	pending := submitIntent(t, &app.Chat, "waiting after navigation")
	continuation := submitIntent(t, &app.Chat, ".")
	app.setChatSession(other, false)
	if len(app.Chat.pendingUsers) != 0 || len(app.Chat.pendingContinuations) != 0 {
		t.Fatal("another session's chat inherited pending intents")
	}
	app.setChatSession(session, false)
	if !slices.ContainsFunc(app.Chat.pendingUsers, func(p PendingUserTurn) bool { return p.OperationID == pending.ID() }) {
		t.Fatal("returning to the session lost its pending turn")
	}
	if _, ok := app.Chat.pendingContinuations[continuation.ID()]; !ok {
		t.Fatal("returning to the session lost its pending continuation")
	}
	for _, handle := range []*daemon.OperationHandle{pending, continuation} {
		if _, cmd := app.Chat.Update(ChatOperationPollMsg{SessionID: "s", Generation: app.Chat.Generation, Handle: handle}); cmd == nil {
			t.Fatalf("returning to the session stopped recovering %s", handle.ID())
		}
	}
}

func TestRejectedSubmissionRestoresPromptAndImage(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s", Workspace: "/work"})
	image := daemon.ImageAttachment{Data: "AA==", MimeType: daemon.ImagePNG, Width: 1, Height: 1, Bytes: 1}
	text := "restore this " + m.Images.add(pastedImage{ImageAttachment: image})
	handle := submitIntent(t, &m, text)
	sent := m.pendingUsers[0]
	if m.TextArea.Value() != "" {
		m.TextArea.Reset()
	}
	m, _ = m.Update(ChatTurnSentMsg{SessionID: "s", Generation: m.Generation, Prompt: sent.Text, Images: sent.Images, Handle: handle, OperationID: handle.ID(), Err: &daemon.APIError{StatusCode: http.StatusBadRequest, Code: "invalid_request"}})
	if m.TextArea.Value() != sent.Text || len(m.pendingUsers) != 0 {
		t.Fatalf("rejection lost the prompt or kept its intent: %q, %d pending", m.TextArea.Value(), len(m.pendingUsers))
	}
	if _, images := m.Images.resolve(m.TextArea.Value()); len(images) != 1 || images[0].ImageAttachment != image {
		t.Fatalf("rejection lost the attachment: %+v", images)
	}
}

func TestCreationExpiryStopsRecoveryWithoutSwitchingSession(t *testing.T) {
	initial, other := daemon.Session{ID: "s", Workspace: "/work"}, daemon.Session{ID: "o", Workspace: "/work"}
	app := intentOutcomeWorkspace(t, initial, other)
	handle, err := daemon.NewCreation(daemon.CreateSessionRequest{Workspace: "/work"})
	if err != nil {
		t.Fatal(err)
	}
	gen := app.CreationGen
	app.handleSessionCreationPreparedMsg(sessionCreationPreparedMsg{Handle: handle, Gen: gen})
	app.setChatSession(other, false)
	uncertain := &daemon.UncertainOutcomeError{Operation: "create session", Handle: handle, Cause: errors.New("acknowledgement lost")}
	if cmd := app.handleSessionCreatedMsg(sessionCreatedMsg{Handle: handle, Err: uncertain, Gen: gen}); cmd == nil {
		t.Fatal("an uncertain creation lost its recovery")
	}
	if cmd := app.handleSessionCreatedMsg(sessionCreatedMsg{Handle: handle, Err: &daemon.APIError{StatusCode: http.StatusGone, Code: "identity_expired"}, Gen: gen}); cmd != nil {
		t.Fatal("an expired creation scheduled more recovery")
	}
	if app.ActiveSession == nil || app.ActiveSession.ID != other.ID {
		t.Fatalf("creation expiry switched the session to %+v", app.ActiveSession)
	}
	if !app.Chat.Notices.HasError() && !app.Notices.HasError() {
		t.Fatal("creation expiry left no visible notice")
	}
	if cmd := app.handleSessionCreationRecoveryMsg(sessionCreationRecoveryMsg{Handle: handle, Gen: gen}); cmd != nil {
		t.Fatal("a scheduled recovery tick restarted an expired lookup")
	}
}

// Catalog requests can finish after a session or provider switch. Display names
// must never retarget the request identity or label another model's chat.
func TestChatModelNameIsBoundToSessionGenerationAndProvider(t *testing.T) {
	before := fields.CurrentPreferences()
	t.Cleanup(func() { fields.SetPreferences(before) })
	p := fields.CurrentPreferences()
	p.Names = fields.NamesPretty
	fields.SetPreferences(p)
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	m := NewChatModel(&daemon.Session{ID: "session", Provider: "work", Model: "model-id", Effort: "inherit"}, daemon.NewChatClient(conn, "session"))
	defer m.Close()
	reply := chatModelNameMsg{SessionID: m.SessionID, Generation: m.Generation, Profile: m.Provider, Model: m.Model, Label: "Friendly model", DefaultEffort: "medium", ProfileEffort: "high"}
	for _, stale := range []chatModelNameMsg{
		{SessionID: "other", Generation: m.Generation, Profile: m.Provider, Model: m.Model, Label: "Wrong session"},
		{SessionID: m.SessionID, Generation: m.Generation - 1, Profile: m.Provider, Model: m.Model, Label: "Old generation"},
		{SessionID: m.SessionID, Generation: m.Generation, Profile: "personal", Model: m.Model, Label: "Other provider"},
		{SessionID: m.SessionID, Generation: m.Generation, Profile: m.Provider, Model: "other-model", Label: "Other model"},
	} {
		m, _ = m.Update(stale)
		if m.displayModelName() != "model-id" {
			t.Fatalf("stale metadata changed the header: %s", m.displayModelName())
		}
	}
	m, _ = m.Update(reply)
	header := m.header(120)
	if !strings.Contains(header, "Friendly model") || !strings.Contains(header, "High") || m.Model != "model-id" {
		t.Fatal("header must use the name while requests retain the model ID")
	}
	m.Provider = "personal"
	if m.displayModelName() != "model-id" || strings.Contains(m.header(120), ":High") {
		t.Fatal("the old provider's name survived a provider switch")
	}
}

func TestChatHeaderShortensModelIDWithoutDisplayName(t *testing.T) {
	before := fields.CurrentPreferences()
	t.Cleanup(func() { fields.SetPreferences(before) })
	p := fields.CurrentPreferences()
	p.Names = fields.NamesIDs
	fields.SetPreferences(p)
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	router := "accounts/fireworks/routers/deepseek-v4p1-flash-1214-ultrafast"
	short := "deepseek-v4p1-flash-1214-ultrafast"
	m := NewChatModel(&daemon.Session{ID: "session", Provider: "work", Model: router, Effort: "high"}, daemon.NewChatClient(conn, "session"))
	defer m.Close()
	if got := m.displayModelName(); got != short {
		t.Fatalf("header before metadata: got %q, want %q", got, short)
	}
	m, _ = m.Update(chatModelNameMsg{SessionID: m.SessionID, Generation: m.Generation, Profile: m.Provider, Model: m.Model, Label: router, DefaultEffort: "medium", ProfileEffort: "high"})
	if got := m.displayModelName(); got != short {
		t.Fatalf("header with an ID label: got %q, want %q", got, short)
	}
	if header := m.header(120); strings.Contains(header, "accounts/") {
		t.Fatalf("header kept the namespace: %s", header)
	}
}

func TestMovedRowsSanitizesHostWorkspaceAndDiagnostics(t *testing.T) {
	t.Run("moved with failed attach note", func(t *testing.T) {
		m := newTestChatModel(t, &daemon.Session{ID: "s1", Workspace: "/work"})
		m.moved = &daemon.SessionMoved{
			Host:      "\x1b]0;evil\x07remote\nhost",
			Workspace: "/repo\x1b[2J\x07/dir",
		}
		m.movedNote = "\x1b[45mssh failed\x07\ncheck host key"
		m.movedFailed = true

		rows := m.movedRows(80)
		raw := strings.Join(rows, "\n")
		for _, bad := range []string{"\x1b]0;", "\x1b[2J", "\x1b[45m", "\x07"} {
			if strings.Contains(raw, bad) {
				t.Fatalf("movedRows leaked control sequence %q in %q", bad, raw)
			}
		}
		plain := ansi.Strip(raw)
		for _, want := range []string{"moved to remote host", "/repo /dir", "ssh failed", "check host key"} {
			if !strings.Contains(plain, want) {
				t.Fatalf("movedRows missing %q:\n%s", want, plain)
			}
		}
	})

	t.Run("moved with in-flight attach note", func(t *testing.T) {
		m := newTestChatModel(t, &daemon.Session{ID: "s1", Workspace: "/work"})
		m.moved = &daemon.SessionMoved{Host: "vassago"}
		m.movedNote = "\x1b[2Jopening\non vassago\x07"
		m.movedFailed = false

		rows := m.movedRows(80)
		raw := strings.Join(rows, "\n")
		for _, bad := range []string{"\x1b[2J", "\x07"} {
			if strings.Contains(raw, bad) {
				t.Fatalf("movedRows leaked control sequence %q in %q", bad, raw)
			}
		}
		plain := ansi.Strip(raw)
		if !strings.Contains(plain, "opening on vassago") {
			t.Fatalf("movedRows did not flatten single-line attach note:\n%s", plain)
		}
	})

	t.Run("move pending host", func(t *testing.T) {
		m := newTestChatModel(t, &daemon.Session{ID: "s1", Workspace: "/work"})
		m.movePending = &daemon.SessionMovePending{
			TransferID: "t1",
			Host:       "\x1b[45mvassago\x07\npeer",
		}

		rows := m.movedRows(80)
		raw := strings.Join(rows, "\n")
		for _, bad := range []string{"\x1b[45m", "\x07"} {
			if strings.Contains(raw, bad) {
				t.Fatalf("movedRows leaked control sequence %q in %q", bad, raw)
			}
		}
		plain := ansi.Strip(raw)
		if !strings.Contains(plain, "moving to vassago  peer · checklist pending") {
			t.Fatalf("movedRows unexpected pending host:\n%s", plain)
		}
	})
}

func sampleQuestionSet(blocking bool) daemon.QuestionSet {
	return daemon.QuestionSet{
		ID:       "q_01",
		Title:    "CLI auth design",
		Blocking: blocking,
		Status:   "open",
		Revision: 1,
		Questions: []daemon.QuestionItem{
			{
				ID:          "auth",
				Label:       "Auth",
				Question:    "Which auth flow should we use for the CLI?",
				Recommended: []int64{0},
				Options: []daemon.QuestionOption{
					{Label: "Device code", Description: "Works headless over SSH; polls token endpoint"},
					{Label: "Local callback", Description: "One-click browser redirect on localhost"},
					{Label: "Manual paste", Description: "Zero local HTTP server"},
				},
			},
			{
				ID:          "scopes",
				Label:       "Scopes",
				Question:    "Which optional capabilities should this grant include?",
				Multi:       true,
				Recommended: []int64{0, 1},
				Options: []daemon.QuestionOption{
					{Label: "Read sessions", Description: "List and attach to existing sessions"},
					{Label: "Manage webhooks", Description: "Create and rotate session webhooks"},
				},
			},
			{
				ID:          "notes",
				Label:       "Notes",
				Question:    "Any constraints to keep in mind?",
				Placeholder: "optional notes…",
			},
		},
	}
}

func TestQuestionDockRefusalAndStaleReload(t *testing.T) {
	set := sampleQuestionSet(true)
	m := shotQuestionModel(set, false, false, false, false)
	m, _ = m.update(ChatQuestionsSettledMsg{Err: errors.New("inbox is full"), SessionID: m.SessionID, Generation: m.Generation})
	m, _ = m.update(ChatQuestionsLoadedMsg{Sets: []daemon.QuestionSet{set}, SessionID: m.SessionID, Generation: m.Generation})
	if !strings.Contains(ansi.Strip(strings.Join(m.questions.DockRows(90, 40), "\n")), "inbox is full") {
		t.Fatal("error lost on reload")
	}
	before := m.questions.BeginLoad()
	m, _ = m.update(ChatStreamEventMsg{SessionID: m.SessionID, Generation: m.Generation, Event: daemon.StreamEvent{Type: daemon.EventUser, Text: "answered CLI auth design in Discord"}})
	m, _ = m.update(ChatQuestionsLoadedMsg{SessionID: m.SessionID, Generation: m.Generation, RequestGen: before})
	if !m.questions.HasOpen() {
		t.Fatal("a superseded read cleared the open sets")
	}
}

func shotQuestionModel(set daemon.QuestionSet, running, stowed, review, pickFirst bool) ChatModel {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "s", Workspace: "/Users/ana/proj/albedo", Model: "claude-opus-4-6", Provider: "claude"}
	m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	m.Status.Running = running
	m.Status.Idle = !running
	m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryUser, Speaker: "you", Text: "let's design the new CLI login flow", Timestamp: 1})
	m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryAssistant, Speaker: "albedo", Text: "i mapped out the OAuth grant routes and token store. weigh in on a few choices below.", Timestamp: 2})
	m.questions.Loaded([]daemon.QuestionSet{set}, 0, nil, stowed, false)
	if pickFirst {
		m.questions.HandleKey(tea.KeyPressMsg{Code: '1', Text: "1"})
		m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
		m.questions.HandleKey(tea.KeyPressMsg{Code: '1', Text: "1"})
		m.questions.HandleKey(tea.KeyPressMsg{Code: '2', Text: "2"})
		m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	}
	if review {
		for range len(set.Questions) {
			m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
		}
	}
	return m
}

func shot(set daemon.QuestionSet, running, stowed, review, pickFirst bool, prepare func(*ChatModel)) func(w, h int) string {
	return func(w, h int) string {
		m := shotQuestionModel(set, running, stowed, review, pickFirst)
		if prepare != nil {
			prepare(&m)
		}
		m.SetSize(w, h)
		return m.View()
	}
}

func init() {
	single := daemon.QuestionSet{
		ID: "q_02", Blocking: true, Status: "open", Revision: 1,
		Questions: []daemon.QuestionItem{{
			ID: "m", Label: "Mode", Question: "Backfill the column now, or fill it lazily on read?",
			Options: []daemon.QuestionOption{{Label: "Backfill"}, {Label: "Lazy"}},
		}},
	}
	suggested := daemon.QuestionSet{
		ID: "q_03", Title: "Suggested sessions", Status: "open", Revision: 1,
		Questions: []daemon.QuestionItem{{
			ID: "start", Label: "Start", Question: "Which should start?", Multi: true,
			Options: []daemon.QuestionOption{
				{Label: "Fix the login retry", Description: "Two tests on auth-retry still fail.", Start: &daemon.SuggestedStart{Task: "brief", Model: "claude/claude-opus-5-5", State: "started", SessionID: new("peer")}},
				{Label: "Review the token store", Description: "Pushed yesterday, nobody has read it.", Start: &daemon.SuggestedStart{Task: "brief", Model: "claude/claude-sonnet-5-5", State: "ready", Worktree: true}},
				{Label: "Finish the CLI docs", Description: "The draft stops at the login page.", Start: &daemon.SuggestedStart{Task: "brief", Model: "claude/claude-haiku-5-5", State: "failed", Error: "no folder at /Users/ana/proj/docs"}},
				{Label: "Rebuild the trace export", Description: "Stale since October.", Start: &daemon.SuggestedStart{Task: "brief", Model: "claude/claude-haiku-5-5", State: "declined", Note: "not before the release"}},
			},
		}},
	}
	emptyChatShot := func(w, h int) string {
		m := NewChatModel(&daemon.Session{ID: "s", Workspace: "/Users/ana/proj/albedo", Model: "claude-opus-4-6", Provider: "claude"}, daemon.NewChatClient(daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil), "s"))
		defer m.Close()
		m.Status.Idle = true
		m.CommandMenu.SetCatalog([]daemon.SessionCommand{{Name: "/recent-work", Delivery: "input"}})
		m.SetSize(w, h)
		m.refreshViewportContent()
		return m.View()
	}
	tuishots.Register("questions",
		tuishots.State{Name: "questions-suggested", View: shot(suggested, false, false, false, false, nil)},
		tuishots.State{Name: "questions-suggested-note", View: shot(suggested, false, false, false, false, func(m *ChatModel) {
			m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeyDown})
			m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
			m.questions.Paste("only the storage half, leave the refresh flow alone")
		})},
		tuishots.State{Name: "questions-suggested-stowed", View: shot(suggested, false, true, false, false, nil)},
		tuishots.State{Name: "questions-recent-work-hint", View: emptyChatShot},
		tuishots.State{Name: "questions-blocking", View: shot(sampleQuestionSet(true), false, false, false, false, nil)},
		tuishots.State{Name: "questions-multi", View: shot(sampleQuestionSet(false), true, false, false, true, func(m *ChatModel) {
			m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
		})},
		tuishots.State{Name: "questions-own-answer", View: shot(sampleQuestionSet(true), false, false, false, false, func(m *ChatModel) {
			m.questions.Paste("device code, but fall back to a pasted token when the poll times out behind a proxy")
		})},
		tuishots.State{Name: "questions-note", View: shot(single, false, false, false, false, func(m *ChatModel) {
			m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
			m.questions.HandleKey(tea.KeyPressMsg{Code: '4', Text: "4"})
			m.questions.Paste("but not on the replica")
		})},
		tuishots.State{Name: "questions-free-text", View: shot(sampleQuestionSet(true), false, false, false, true, func(m *ChatModel) {
			m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
			m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
		})},
		tuishots.State{Name: "questions-review", View: shot(sampleQuestionSet(true), false, false, true, true, nil)},
		tuishots.State{Name: "questions-refused", View: shot(single, false, false, false, false, func(m *ChatModel) {
			m.questions.Settled(errors.New("question set was already updated"))
		})},
		tuishots.State{Name: "questions-sending", View: shot(single, false, false, false, false, func(m *ChatModel) {
			m.questions.BeginSubmission()
		})},
		tuishots.State{Name: "questions-stowed", View: shot(sampleQuestionSet(true), false, true, false, false, func(m *ChatModel) {
			m.questions.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
		})},
		tuishots.State{Name: "questions-async-stowed", View: shot(sampleQuestionSet(false), true, true, false, false, nil)},
	)
}

// The chat replaces its history on every stream reset, and a reset used to
// clear the notices with it. A session's first reset can land well after the
// chat opened (a loaded daemon took over 100 ms), so an editor that failed in
// the meantime lost its error before it was drawn. E2E meets that only when
// the daemon is slow; the rule is which resets keep a notice.

func TestOnlyALaterResetClearsNotices(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.AddError("Could not finish editing the prompt: exit status 7")
	m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventReset, Reset: daemon.ResetInitial})
	if len(m.Notices) != 1 {
		t.Fatalf("the first reset dropped the notice: %v", m.Notices)
	}
	m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventReset, Reset: daemon.ResetRecovery})
	if len(m.Notices) != 0 {
		t.Fatalf("a recovery reset kept the notice: %v", m.Notices)
	}
}

func TestQueueBlockFollowsSessionStatus(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.SetSize(44, 20)
	initialHeight := m.Viewport.Height()
	const reason = "no enabled model provider extension handles this profile"
	blocked := daemon.AgentStatus{Idle: true, BlockingReason: reason}
	check := func(shown bool) {
		t.Helper()
		screen := strings.Join(strings.Fields(ansi.Strip(m.View())), " ")
		if got := strings.Contains(screen, reason); got != shown {
			t.Fatalf("block reason visible = %v, want %v: %q", got, shown, screen)
		}
		if height := m.Viewport.Height(); shown && height >= initialHeight || !shown && height != initialHeight {
			t.Fatalf("viewport height %d with block visible = %v (idle height %d)", height, shown, initialHeight)
		}
	}
	m.handleStreamEvent(daemon.StreamEvent{
		Type: daemon.EventReset, Reset: daemon.ResetInitial,
		Snapshot: &daemon.Session{Status: blocked},
	})
	check(true)
	m.handleStreamEvent(daemon.StreamEvent{Type: "status", Status: &daemon.AgentStatus{Idle: true}})
	check(false)
	m.handleStreamEvent(daemon.StreamEvent{Type: "status", Status: &blocked})
	check(true)
}

// Catches a stop that drops the queued messages the daemon cancelled: they
// must come back after what is typed, with their attachments renumbered
// behind the ones already in the composer, a clip's marker naming its kind.
func TestCancelledQueuedMessagesReturnToTheComposer(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	image := daemon.ImageAttachment{MimeType: "image/png"}
	clip := daemon.ImageAttachment{MimeType: "audio/mpeg"}
	m.TextArea.SetValue("draft " + m.Images.add(pastedImage{ImageAttachment: image}))
	m.pendingUsers = []PendingUserTurn{
		{OperationID: "a", Text: "first [Image #1] [Audio #2]", Images: []daemon.ImageAttachment{image, clip}},
		{OperationID: "kept", Text: "not cancelled"},
		{OperationID: "b", Text: "second"},
	}

	m.restoreCancelled([]string{"a", "b"})

	if got, want := m.TextArea.Value(), "draft [Image #1]\n\nfirst [Image #2] [Audio #3]\n\nsecond"; got != want {
		t.Fatalf("composer = %q, want %q", got, want)
	}
	if _, items := m.Images.resolve(m.TextArea.Value()); len(items) != 3 {
		t.Fatalf("composer holds %d images, want 3", len(items))
	}
	if len(m.pendingUsers) != 1 || m.pendingUsers[0].OperationID != "kept" {
		t.Fatalf("pending = %+v, want only the message that was not cancelled", m.pendingUsers)
	}
}

func TestCompactionStatusShowsStageCountAndElapsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestChatModel(t, &daemon.Session{ID: "session", Workspace: "/work"})
		phase := daemon.PhaseCompacting
		m.Status.Running, m.Status.Phase = true, &phase
		total := int64(5)
		m.Status.Compaction = &protocol.CompactionProgress{Strategy: "coding-lcm", Stage: "summarizing", Completed: 2, Total: &total, StartedAt: time.Now().Add(-4 * time.Second).Format(time.RFC3339)}
		got := m.statusLine()
		if !strings.HasPrefix(got, "compacting · coding-lcm · summarizing chunks 2/5 · ") || !strings.HasSuffix(got, "s") {
			t.Fatalf("status = %q", got)
		}
		m.Status.Compaction.Stage, m.Status.Compaction.Completed = "preparing", 0
		m.Status.Compaction.Total = nil
		if got := m.statusLine(); strings.Contains(got, "0 completed") || !strings.Contains(got, "preparing history") {
			t.Fatalf("preparing status = %q", got)
		}
		m.Status.Compaction.Stage, m.Status.Compaction.Completed, m.Status.Compaction.Total = "merging", 1, &total
		if got := m.statusLine(); !strings.Contains(got, "combining summaries 1/5") {
			t.Fatalf("merging status = %q", got)
		}
		active := int64(3)
		m.Status.Compaction.Total, m.Status.Compaction.Completed, m.Status.Compaction.Active = nil, 2, &active
		if got := m.statusLine(); !strings.Contains(got, "combining summaries 2 completed · 3 active") {
			t.Fatalf("merging active status = %q", got)
		}
		m.Status.Compaction.Total, m.Status.Compaction.Active = &total, nil
		m.Status.Compaction.Stage, m.Status.Compaction.Completed = "notes", 2
		if got := m.statusLine(); !strings.Contains(got, "rewriting notes 2/5") {
			t.Fatalf("notes status = %q", got)
		}
		m.Status.Compaction.Completed, m.Status.Compaction.Total = 0, nil
		for _, stage := range []string{"pre", "post"} {
			m.Status.Compaction.Stage = stage + "_compact_hook"
			m.Status.Compaction.Hook = nil
			if got := m.statusLine(); !strings.Contains(got, "running "+stage+"-compaction hooks") {
				t.Errorf("%s-compaction hook status = %q", stage, got)
			}
			m.Status.Compaction.Hook = new("keep-tasks")
			if got := m.statusLine(); !strings.Contains(got, "running "+stage+"-compaction hook keep-tasks") {
				t.Errorf("named %s-compaction hook status = %q", stage, got)
			}
		}
		m.Status.Compaction.Stage, m.Status.Compaction.Asking, m.Status.Compaction.Active = "pre_compact_hook", new(true), new(int64(1))
		if got := m.statusLine(); !strings.Contains(got, "pre-compaction hook keep-tasks: asking model") || strings.Contains(got, "1 active") {
			t.Errorf("asking status = %q", got)
		}
		m.Status.Compaction = nil
		if got := m.statusLine(); got != "compacting context" {
			t.Fatalf("legacy status = %q", got)
		}
	})
}

func TestParseShellInputIsLiteralHumanPrefix(t *testing.T) {
	for _, tc := range []struct {
		input, command string
		ok             bool
	}{
		{"!echo \"foobar\"", "echo \"foobar\"", true},
		{"!  pwd  ", "pwd", true},
		{"echo !pwd", "", false},
		{"/run", "", false},
		{"/run is broken", "", false},
	} {
		got, ok := parseShellInput(tc.input)
		if got != tc.command || ok != tc.ok {
			t.Errorf("parseShellInput(%q) = %q,%v; want %q,%v", tc.input, got, ok, tc.command, tc.ok)
		}
	}
}

func TestFailedShellSubmissionRestoresDraftAndStableID(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "session", Workspace: "/work"}
	m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	m.shellIDsByCommand = map[string]string{"echo hi": "01a0fcea-2b00-7000-8000-000000000001"}
	m.shellSubmitting = true
	m.TextArea.Reset()
	m, _ = m.Update(ChatShellSubmitMsg{Err: errTestShell, SessionID: session.ID, Generation: m.Generation, OriginalInput: "!echo hi"})
	if m.TextArea.Value() != "!echo hi" {
		t.Fatalf("draft = %q", m.TextArea.Value())
	}
	if m.shellIDsByCommand["echo hi"] == "" {
		t.Fatal("uncertain retry ID was discarded")
	}
}

func TestShellEventDeduplicatesByCommandIDAndSanitizesOutput(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "session", Workspace: "/work"}
	m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	first := daemon.ShellCommand{ID: "shell-id", Command: "echo hi", Status: "running"}
	m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventShellCommand, ShellCommand: &first})
	second := first
	second.Status, second.Output = "completed", "safe\x1b]52;c;clipboard\a\n"
	second.OutputBytes = int64(len(second.Output))
	code := int64(0)
	second.ExitCode = &code
	m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventShellCommand, ShellCommand: &second})
	if m.History.Len() != 1 {
		t.Fatalf("history has %d shell rows", m.History.Len())
	}
	entry := m.History.Entries()[0]
	rows := strings.Join(m.Renderer.ShellCard(entry, 80), "\n")
	if strings.Contains(rows, "\x1b]52") || strings.Contains(ansi.Strip(rows), "clipboard") {
		t.Fatalf("terminal control text survived rendering: %q", rows)
	}
}

// TestShellDeliveryReducerPreservesAckAndExecutionState catches out-of-order
// event/history/PUT snapshots that an E2E backend test cannot deterministically
// force through the terminal client's event reducer.
func TestShellDeliveryReducerPreservesAckAndExecutionState(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "session", Workspace: "/work"})
	pending := daemon.ShellCommand{ID: "shell-id", Command: "echo hi", Status: "completed", Delivery: "pending"}
	m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventShellCommand, ShellCommand: &pending})
	m.upsertShellCommand(daemon.ShellCommand{ID: pending.ID, Command: pending.Command, Status: "completed", Delivery: "delivered"})
	m.Follow = false
	m.SetSize(100, 24)
	if !strings.Contains(ansi.Strip(m.View()), "sent to agent") {
		t.Fatalf("ACK not visible in canonical chat view: %q", ansi.Strip(m.View()))
	}
	index := m.History.Find(pending.ID)
	entry := m.History.Entries()[index]
	rows := strings.Join(m.Renderer.ShellCard(entry, 80), "\n")
	if !strings.Contains(ansi.Strip(rows), "sent to agent") {
		t.Fatalf("ACK not visible in shell card: %q", ansi.Strip(rows))
	}
	// An older history/PUT snapshot cannot undo an ACK or resurrect execution.
	m.upsertShellCommand(daemon.ShellCommand{ID: pending.ID, Command: pending.Command, Status: "running", Delivery: "pending", Output: "stale"})
	entry = m.History.Entries()[m.History.Find(pending.ID)]
	if entry.ShellCommand.Status != "completed" || entry.ShellCommand.Delivery != "delivered" {
		t.Fatalf("stale snapshot regressed shell state: %#v", entry.ShellCommand)
	}
	if strings.Contains(ansi.Strip(strings.Join(m.Renderer.ShellCard(entry, 80), "\n")), "running · click to cancel") {
		t.Fatal("stale snapshot restored running/cancel state")
	}

	m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventReset, Reset: daemon.ResetRecovery, ShellCommands: []daemon.ShellCommand{{ID: pending.ID, Command: pending.Command, Status: "completed", Delivery: "delivered"}}})
	entry = m.History.Entries()[m.History.Find(pending.ID)]
	if entry.ShellCommand.Delivery != "delivered" {
		t.Fatalf("reset lost delivery receipt: %#v", entry.ShellCommand)
	}
}

var errTestShell = errors.New("shell rejected")

func TestGrowingExpandedShellOutputIsRefreshed(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "session", Workspace: "/work"}
	m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	first := daemon.ShellCommand{ID: "shell-growing", Command: "yes", Status: "running", Output: "a", OutputBytes: 1}
	m.upsertShellCommand(first)
	entry := m.History.Entries()[0]
	entry.CacheShellOutput("a")
	m.History.Replace(entry)
	first.Output, first.OutputBytes = "ab", 2
	m.upsertShellCommand(first)
	entry = m.History.Entries()[0]
	if output, loaded := entry.LoadedShellOutput(); loaded || output != "" {
		t.Fatalf("stale expansion retained: %#v", entry)
	}
}

func TestHumanComposerRoutesBangWithoutCreatingModelTurn(t *testing.T) {
	conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
	session := &daemon.Session{ID: "session", Workspace: "/work"}
	m := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	var commands []tea.Cmd
	m.submitInput(`!echo "foobar"`, &commands)
	if !m.shellSubmitting || len(commands) != 1 || len(m.pendingUsers) != 0 {
		t.Fatalf("shell route state submitting=%v commands=%d model-turns=%d", m.shellSubmitting, len(commands), len(m.pendingUsers))
	}
}

// TestShellExpansionRejectsStaleReplies exercises request ordering that a daemon
// test cannot force through the TUI update loop.
func TestShellExpansionRejectsStaleReplies(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "session", Workspace: "/work"})
	m.SetSize(100, 24)
	a := daemon.ShellCommand{ID: "a", Command: "cat a", Status: "running", Output: "a", OutputBytes: 5}
	b := daemon.ShellCommand{ID: "b", Command: "cat b", Status: "completed", Output: "b", OutputBytes: 10}
	m.upsertShellCommand(a)
	open := func(id string) uint64 {
		entry := m.History.Entries()[m.History.Find(id)]
		if key := transcript.EntryKey(entry); !m.Renderer.Expanded(key) {
			m.Renderer = m.Renderer.Toggle(key)
		}
		if m.expandShellEntry(entry) == nil {
			t.Fatalf("no fetch for %s", id)
		}
		return m.shellOutputRequest
	}
	reply := func(id string, request uint64, text string, err error) tea.Cmd {
		return m.handleShellOutputMsg(ChatShellOutputMsg{ID: id, Request: request, Text: text, Err: err, SessionID: m.SessionID, Generation: m.Generation})
	}
	first := open("a")
	entry := m.History.Entries()[m.History.Find("a")]
	m.Renderer = m.Renderer.CloseFold(transcript.EntryKey(entry))
	m.collapseShellEntry(entry)
	if cmd := reply("a", first, "first", nil); cmd != nil {
		t.Fatal("closed expansion retried")
	}
	entry = m.History.Entries()[m.History.Find("a")]
	if output, loaded := entry.LoadedShellOutput(); loaded || output != "" {
		t.Fatal("closed expansion retained output")
	}
	second := open("a")
	if cmd := reply("a", first, "", errTestShell); cmd != nil || m.Notices.HasError() {
		t.Fatal("old error affected reopened expansion")
	}
	if !m.shellOutputLoading {
		t.Fatal("old reply cleared the current fetch")
	}
	m.upsertShellCommand(b)
	third := open("b")
	if cmd := reply("a", second, "x", nil); cmd != nil || m.Renderer.Expanded(transcript.EntryKey(entry)) {
		t.Fatal("replaced expansion retried")
	}
	if cmd := reply("b", third, "0123456789", nil); cmd != nil {
		t.Fatal("complete expansion retried")
	}
	entry = m.History.Entries()[m.History.Find("b")]
	if output, loaded := entry.LoadedShellOutput(); !loaded || output != "0123456789" {
		t.Fatal("current expansion was not displayed")
	}
}

func TestShellExpansionRetriesWhenOutputGrows(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "session", Workspace: "/work"})
	command := daemon.ShellCommand{ID: "a", Status: "running", Output: "a", OutputBytes: 3}
	m.upsertShellCommand(command)
	entry := m.History.Entries()[0]
	m.Renderer = m.Renderer.Toggle(transcript.EntryKey(entry))
	if m.expandShellEntry(entry) == nil {
		t.Fatal("no initial fetch")
	}
	request := m.shellOutputRequest
	command.OutputBytes = 4
	m.upsertShellCommand(command)
	if m.handleShellOutputMsg(ChatShellOutputMsg{ID: "a", Request: request, Text: "abc", SessionID: m.SessionID, Generation: m.Generation}) == nil {
		t.Fatal("growing output did not retry")
	}
	retry := m.shellOutputRequest
	if m.handleShellOutputMsg(ChatShellOutputMsg{ID: "a", Request: retry, Text: "abcd", SessionID: m.SessionID, Generation: m.Generation}) != nil {
		t.Fatal("complete output retried")
	}
	entry = m.History.Entries()[m.History.Find("a")]
	if output, loaded := entry.LoadedShellOutput(); !loaded || output != "abcd" {
		t.Fatal("retry did not display output")
	}
}

// How the chat's stream subscription reacts to each kind of stream failure:
// a protocol failure recovers durable history once and stops the second time,
// an ordinary end reconnects from the consumed cursor, and a deleted session
// stops the stream and its status polling.

// streamPolicyChat subscribes a chat on session "test" through conn and
// returns the command waiting on its first delivery.
func streamPolicyChat(t *testing.T, conn *daemon.Connection) (ChatModel, func() any) {
	t.Helper()
	m := NewChatModel(&daemon.Session{ID: "test", Workspace: "/work"}, daemon.NewChatClient(conn, "test"))
	t.Cleanup(m.Close)
	cmd := m.startStreamSubscription()
	next := func() any {
		t.Helper()
		done := make(chan any, 1)
		go func() { done <- cmd() }()
		select {
		case msg := <-done:
			return msg
		case <-time.After(10 * time.Second):
			t.Fatal("the stream delivered nothing")
			return nil
		}
	}
	return m, next
}

func streamPolicyAttach(t *testing.T, server *httptest.Server) *daemon.Connection {
	t.Helper()
	conn, err := daemon.Attach(t.Context(), daemon.ConnectionSnapshot{Port: server.Listener.Addr().(*net.TCPAddr).Port, Token: "token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.HTTPClient().CloseIdleConnections)
	return conn
}

func TestChatStreamRecoversOnceFromAProtocolFailureThenStops(t *testing.T) {
	// The poisoned batch is one no daemon sends (an initial batch without a
	// reset snapshot), so this fake is not checked against the contract.
	const poison = `{"generation":"` + testwire.GenerationB + `","cursor":10,"events":[{"type":"text","sequence":10,"data":{"run_id":"run-a","message_id":"message-a","text":"poison"}}]}`
	var mu sync.Mutex
	var cursors []string
	server := httptest.NewServer(testwire.Events(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/server" {
			_, _ = io.WriteString(w, testwire.Server)
			return
		}
		http.NotFound(w, r)
	}), func(_ context.Context, cmd testwire.FollowCommand, stream *testwire.FollowStream) {
		after := ""
		if cmd.AfterSeq != nil {
			after = strconv.FormatInt(*cmd.AfterSeq, 10)
		}
		mu.Lock()
		cursors = append(cursors, after)
		count := len(cursors)
		mu.Unlock()
		if count == 1 || count == 3 {
			// A whole history after a reset; the stream then ends as a
			// stopping daemon's would.
			text := map[int]string{1: "first", 3: "durable"}[count]
			stream.Batch(map[string]any{"generation": testwire.GenerationA, "cursor": 1, "events": []any{map[string]any{"type": "reset", "data": map[string]any{"reason": "initial"}}, testwire.Text(1, text)}, "snapshot": testwire.Session("test", testwire.GenerationA, 0)})
			return
		}
		stream.RawBatch([]byte(poison))
	}))
	t.Cleanup(server.Close)
	m, next := streamPolicyChat(t, streamPolicyAttach(t, server))

	var results []ChatStreamResultMsg
	var texts []string
	for {
		msg := next()
		if _, closed := msg.(ChatStreamClosedMsg); closed {
			break
		}
		switch msg := msg.(type) {
		case ChatStreamResultMsg:
			if results = append(results, msg); len(results) > 2 {
				t.Fatalf("the stream kept recovering: %+v", results)
			}
		case ChatStreamEventMsg:
			if msg.Event.Type == daemon.EventText {
				texts = append(texts, msg.Event.Text)
			}
		}
		// the subscription closes its channel once it gives up
		m, _ = m.Update(msg)
	}
	if len(results) != 2 || !results[0].Recovering || results[1].Recovering {
		t.Fatalf("results %+v, want one recovery then a stop", results)
	}
	if failure, ok := errors.AsType[*daemon.StreamError](results[1].Err); !ok || failure.Kind != daemon.StreamProtocol {
		t.Fatalf("stop cause %v, want a protocol failure", results[1].Err)
	}
	if !slices.Equal(texts, []string{"first", "durable"}) {
		t.Fatalf("delivered texts %q, want each whole history once and no poison", texts)
	}
	mu.Lock()
	requested := slices.Clone(cursors)
	mu.Unlock()
	// An ordinary end resumes from the consumed cursor; a recovery drops it
	// and reads the whole history again.
	if !slices.Equal(requested, []string{"", "1", "", "1"}) {
		t.Fatalf("subscriptions after %q", requested)
	}
	if !m.streamStopped || !m.Notices.HasError() {
		t.Fatal("the stopped stream left no visible failure")
	}
	if _, cmd := m.Update(ChatStatusPollMsg{SessionID: "test", Generation: m.Generation, Poll: m.statusPoll}); cmd != nil {
		t.Fatal("a stopped stream kept polling status")
	}
}

func TestChatStreamStopsForADeletedSession(t *testing.T) {
	server := testwire.NewDaemonWithEvents(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/server" {
			_, _ = io.WriteString(w, testwire.Server)
			return
		}
		http.NotFound(w, r)
	}), func(_ context.Context, _ testwire.FollowCommand, stream *testwire.FollowStream) {
		stream.Fail("session_deleted", "the session was deleted")
	})
	m, next := streamPolicyChat(t, streamPolicyAttach(t, server))
	result, ok := next().(ChatStreamResultMsg)
	if !ok || result.Recovering {
		t.Fatalf("a deleted session delivered %+v, want a final result", result)
	}
	failure, isStream := errors.AsType[*daemon.StreamError](result.Err)
	api, isAPI := errors.AsType[*daemon.APIError](result.Err)
	if !isStream || failure.Kind != daemon.StreamTerminal || !isAPI || api.Code != "session_deleted" {
		t.Fatalf("deleted session ended with %v", result.Err)
	}
	m, _ = m.Update(result)
	if _, cmd := m.Update(ChatStatusPollMsg{SessionID: "test", Generation: m.Generation, Poll: m.statusPoll}); cmd != nil {
		t.Fatal("a deleted session kept polling status")
	}
	if !m.Notices.HasError() {
		t.Fatal("a deleted session left no visible failure")
	}
}

// A turn admitted at a remote host that needs a person to sign in stays
// pending with the daemon's reason. The chat probes that host and, when the
// daemon shares this machine, offers to open the daemon's ssh master here;
// the offer goes away once the turn settles.

func TestBlockedTurnAtARemoteHostOffersItsSignIn(t *testing.T) {
	const host, controlPath = "lockedhost", "/tmp/albedo-ssh/lockedhost"
	answer := map[string]any{
		"target": host, "state": "needs_auth", "detail": map[string]any{"code": "ssh_auth", "detail": "Permission denied (publickey)."},
		"os": nil, "architecture": nil, "home": nil, "observed_at": nil,
		"authentication": map[string]any{"control_path": controlPath, "instructions": "sign in", "ssh_target": host},
	}
	conn := commandTestConnection(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/hosts/"+host+"/probe":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(answer)
		case r.Method == http.MethodGet && r.URL.Path == "/hosts":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{answer}, "next": nil})
		default:
			// The receipt's own poll is not what this test is about.
			http.Error(w, "not served", http.StatusServiceUnavailable)
		}
	})
	session := &daemon.Session{ID: "s", Workspace: host + ":/srv/app"}
	model := NewChatModel(session, daemon.NewChatClient(conn, session.ID))
	t.Cleanup(model.Close)
	handle, err := daemon.NewSubmission(session.ID, daemon.SubmissionRequest{Content: new("hello behind a lock")})
	if err != nil {
		t.Fatal(err)
	}
	model.pendingUsers = []PendingUserTurn{{Handle: handle, OperationID: handle.ID(), Text: "hello behind a lock"}}
	receipt := daemon.InputReceipt{Admission: "accepted", Delivery: new("pending"), BlockingReason: &protocol.SafeReason{Code: "host_auth", Detail: "lockedhost: Permission denied (publickey)."}}

	cmd := model.handleOperationResolvedMsg(ChatOperationResolvedMsg{SessionID: session.ID, Generation: model.Generation, Handle: handle, Receipt: receipt})
	probe := hostSignInProbe(t, cmd)
	model, _ = model.Update(probe)
	auth := model.hostAuth
	if auth == nil || auth.host != host || auth.controlPath != controlPath || !auth.here {
		t.Fatalf("a turn waiting on its host's sign-in offered %+v", auth)
	}
	if !slices.ContainsFunc(model.Notices, func(n Notice) bool { return n.Message == auth.notice }) {
		t.Fatal("the sign-in offer is not shown")
	}
	if model.pendingUsers[0].BlockingReason != receipt.BlockingDetail() {
		t.Fatalf("the waiting turn lost its reason: %+v", model.pendingUsers[0])
	}

	settled := receipt
	settled.Delivery, settled.BlockingReason = new("committed"), nil
	model.handleOperationResolvedMsg(ChatOperationResolvedMsg{SessionID: session.ID, Generation: model.Generation, Handle: handle, Receipt: settled})
	if model.hostAuth != nil || slices.ContainsFunc(model.Notices, func(n Notice) bool { return n.Message == auth.notice }) {
		t.Fatal("the sign-in offer outlived the turn it was for")
	}
}

// hostSignInProbe runs every command of cmd and returns the host probe it
// answers; the receipt poll in the same batch keeps running unobserved.
func hostSignInProbe(t *testing.T, cmd tea.Cmd) chatHostAuthMsg {
	t.Helper()
	found := make(chan chatHostAuthMsg, 1)
	var run func(tea.Cmd)
	run = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		go func() {
			switch msg := cmd().(type) {
			case tea.BatchMsg:
				for _, child := range msg {
					run(child)
				}
			case chatHostAuthMsg:
				found <- msg
			}
		}()
	}
	run(cmd)
	select {
	case msg := <-found:
		return msg
	case <-time.After(10 * time.Second):
		t.Fatal("a turn blocked at a remote host never probed it")
		return chatHostAuthMsg{}
	}
}

// An idle session whose kernel still runs a job is not a wait: the status
// line keeps its marker and no face animates, so a job that outlives its turn
// costs the terminal nothing per second.
func TestIdleBackgroundJobStartsNoAnimation(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s", Workspace: "/work"})
	count := int64(1)
	m.Status = daemon.AgentStatus{Idle: true, KernelJobs: &count, RunningJobs: []protocol.KernelJob{
		{ID: "job-1", Command: "sleep 300", Kind: "command", StartedAt: time.Unix(1_700_000_000, 0).UnixMilli()},
	}}
	if m.backgroundJobCount() != 1 {
		t.Fatal("the fixture's job is not background work")
	}
	if m.animating() || m.startAnimation() != nil {
		t.Fatal("an idle background job animated a face")
	}
}

// The frame cache is invisible from outside the process: a cached frame and a
// from-scratch one must be the same bytes, and no daemon run can show the
// difference. These tests drive a scripted session through both paths.

// line2 is rows[i], or a marker past the end.
func line2(rows []string, i int) string {
	if i < len(rows) {
		return rows[i]
	}
	return "<missing>"
}

// firstDifference names the first row two frames disagree on.
func firstDifference(got, want string) string {
	gotRows, wantRows := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range max(len(gotRows), len(wantRows)) {
		line := func(rows []string) string {
			if i < len(rows) {
				return rows[i]
			}
			return "<missing>"
		}
		if line(gotRows) != line(wantRows) {
			var context strings.Builder
			for j := max(0, i-2); j < min(i+3, max(len(gotRows), len(wantRows))); j++ {
				marker := " "
				if j == i {
					marker = ">"
				}
				fmt.Fprintf(&context, "\n%s cached  %q\n%s scratch %q", marker, line2(gotRows, j), marker, line2(wantRows, j))
			}
			return fmt.Sprintf("\nrow %d:%s", i, context.String())
		}
	}
	return "\n(the rows agree; the fast path returned a stale string)"
}

// fromScratch renders m with an empty frame cache.
func fromScratch(m ChatModel) string {
	m.frame = nil
	return m.View()
}

// TestCachedFrameMatchesFromScratch replays the messages a session sends and
// checks every frame against the same model drawn without its cache.
func TestCachedFrameMatchesFromScratch(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s", Workspace: "/Users/dawn/proj/albedo", Model: "claude-opus-5-5", Provider: "claude"})
	m.Glances = []PageGlance{
		{Title: "active work", Rows: []PageRow{{ID: "7", Text: "fix the parser", Tone: ToneActive}}},
		{Title: "scheduled", Rows: []PageRow{{Text: "heartbeat: check the gate", Tone: ToneMuted}}},
	}
	m.SetSize(200, 50)
	m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryUser, Speaker: "You", Text: "hello there", Timestamp: 1})
	m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryAssistant, Speaker: "albedo", Text: "a reply with **strong** words\n\n```go\nfunc x() {}\n```", Timestamp: 2})
	m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryTurnEnd, Mood: transcript.MoodDone, ElapsedMs: 1200, Timestamp: 3})

	check := func(step string) {
		t.Helper()
		got, want := m.View(), fromScratch(m)
		if got != want {
			t.Fatalf("%s: the cached frame differs from a from-scratch one%s", step, firstDifference(got, want))
		}
	}

	check("settled transcript")
	check("unchanged")

	// typing in the composer, a keystroke at a time
	for _, r := range "a draft" {
		m, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		check(fmt.Sprintf("typing %q", r))
	}
	m.TextArea.SetValue("")
	check("cleared draft")

	// a command menu opens on the draft
	m.TextArea.SetValue("/")
	m, _ = m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	check("command menu")

	// streaming: text deltas, then the turn's status, then the commit
	for i := range 4 {
		m, _ = m.Update(ChatStreamEventMsg{SessionID: m.SessionID, Generation: m.Generation, Event: daemon.StreamEvent{
			Type: daemon.EventText, MessageID: "live", Text: fmt.Sprintf("token %d ", i),
		}})
		check("streaming")
	}
	m, _ = m.Update(ChatStatusMsg{SessionID: m.SessionID, Generation: m.Generation, Revision: m.statusRevision, Status: &daemon.AgentStatus{Running: true, Phase: &phaseReasoning}, Glances: m.Glances})
	check("running status")
	m, _ = m.Update(ChatStatusMsg{SessionID: m.SessionID, Generation: m.Generation, Revision: m.statusRevision, Status: &daemon.AgentStatus{Idle: true}, Glances: m.Glances})
	check("idle status")

	// the sidebar changes under a frame that did not
	m.Glances[0].Rows[0].Text = "fix the parser, again"
	m.Glances = append(m.Glances, PageGlance{Title: "kernel", Rows: []PageRow{{Text: "gate: running", Tone: ToneWarning}}})
	check("glances changed")
	m.Glances[0].Rows[0].Tone = ToneMuted
	check("glance tone changed")

	// a notice takes a row from the transcript
	m.AddNotice("something happened")
	check("notice")
	m.ClearNotices()
	check("notice cleared")

	// scrolling, then following again
	m.scrollBy(-5)
	check("scrolled up")
	m.scrollBy(1000)
	check("following again")

	// a resize re-wraps everything
	m.SetSize(120, 40)
	check("narrower")
	m.SetSize(200, 50)
	check("wider")

	// the selection is drawn over the rows and is never cached
	anchor, head := transcript.Point{Row: 2, Col: 0}, transcript.Point{Row: 6, Col: 4}
	m.dragAnchor, m.dragHead = &anchor, head
	check("dragging")
	m.dragAnchor = nil
	check("drag released")

	// a copy status outranks the status line, and the footer's stat moves
	m.CopyStatus = "copied 12 rows"
	check("copy status")
	m.CopyStatus = ""
	prompt, cached := int64(120000), int64(100000)
	m.Usage = &daemon.Usage{PromptTokens: &prompt, CachedPromptTokens: &cached, Model: new("claude-opus-5-5")}
	check("usage")

	// verbose flags re-render transcript rows
	m.Flags = transcript.DisplayFlags{Thinking: true, Tools: true}
	check("verbose")
	m.Flags = transcript.DisplayFlags{}
	check("terse again")

	// the effort selector replaces the composer with its own rows
	m.effortOptions = []string{"low", "high"}
	check("effort selector")
	m.effortOptions = nil
	check("composer again")
}

// TestFrameCacheReusesPieces checks that a frame which changed nothing reuses
// the body and the input block, and that a change reaches them.
func TestFrameCacheReusesPieces(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.Glances = []PageGlance{{Title: "active work", Rows: []PageRow{{ID: "7", Text: "fix the parser", Tone: ToneActive}}}}
	m.SetSize(200, 24)
	for i := range 3 {
		m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryAssistant, Speaker: "albedo", Text: strings.Repeat(fmt.Sprintf("settled prose %d. ", i), 40), Timestamp: int64(i + 1)})
	}
	m.refreshViewportContent()
	if m.scrollLimit == 0 {
		t.Fatalf("the transcript does not scroll: %d rows in a %d-row viewport", len(m.frameLines), m.Viewport.Height())
	}
	_ = m.View()
	if !m.frame.bodyReady || !m.frame.composerReady || m.frame.content == "" {
		t.Fatal("the first frame cached nothing")
	}
	body, composer, content := &m.frame.body[0], &m.frame.composer[0], m.frame.content
	// an unchanged frame returns the string it returned last time
	if second := m.View(); second != content {
		t.Fatal("an unchanged frame rebuilt its content")
	}
	if &m.frame.body[0] != body || &m.frame.composer[0] != composer {
		t.Fatal("an unchanged frame re-rendered the body or the input block")
	}
	// Entering a running phase changes the activity sidebar; animation alone does not.
	m.Status.Running = true
	_ = m.View()
	body = &m.frame.body[0]
	// the face is not cached: a tick that moves it must reach the frame
	m.ProgressFrame = 3
	_ = m.View()
	if &m.frame.body[0] != body {
		t.Fatal("a status tick re-rendered the transcript body")
	}
	// a scrolled transcript must not reuse the old body
	before := m.scrollOffset
	m.scrollBy(-3)
	_ = m.View()
	if &m.frame.body[0] == body {
		t.Fatalf("a scrolled transcript reused the old body: offset %d -> %d, limit %d, %d rows", before, m.scrollOffset, m.scrollLimit, len(m.frame.body))
	}
}

// TestSidebarCacheFollowsItsInputs checks the glance column is re-rendered when
// and only when what it draws changed.
func TestSidebarCacheFollowsItsInputs(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.Glances = []PageGlance{{Title: "active work", Rows: []PageRow{{ID: "7", Text: "fix the parser", Tone: ToneActive}}}}
	m.SetSize(200, 50)
	_ = m.View()
	if !m.frame.sidebarReady {
		t.Fatal("the first frame cached no sidebar")
	}
	column := &m.frame.sidebar.column[0]
	m.Glances = []PageGlance{{Title: "active work", Rows: []PageRow{{ID: "7", Text: "fix the parser", Tone: ToneActive}}}}
	_ = m.View()
	if &m.frame.sidebar.column[0] != column {
		t.Fatal("equal glances re-rendered the column")
	}
	m.Glances[0].Rows[0].Text = "a different thing"
	if view := m.View(); !strings.Contains(ansi.Strip(view), "a different thing") {
		t.Fatalf("a changed glance did not reach the sidebar:\n%s", ansi.Strip(view))
	}
}

// TestComposerCacheFollowsTheTextarea checks a message that moves the caret
// inside the same value still redraws the input block.
func TestComposerCacheFollowsTheTextarea(t *testing.T) {
	m := newTestChatModel(t, &daemon.Session{ID: "s"})
	m.SetSize(200, 50)
	m.TextArea.SetValue("hello")
	_ = m.View()
	before := m.View()
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	if after := m.View(); after == before {
		t.Fatal("moving the caret did not redraw the input block")
	}
	if !strings.Contains(ansi.Strip(m.View()), "hello") {
		t.Fatal("the draft vanished from the composer")
	}
}

// An idle snapshot replays the persisted reply without its live completion event.
func TestResumedReplyHasTimedCopyableSignoff(t *testing.T) {
	for _, running := range []bool{false, true} {
		conn := daemon.NewConnection(daemon.ConnectionSnapshot{Port: 1}, nil)
		m := NewChatModel(&daemon.Session{ID: "s"}, daemon.NewChatClient(conn, "s"))
		m.SetSize(80, 24)
		start, end := int64(1000), int64(4200)
		const reply = "**original** markdown"
		for _, event := range []daemon.StreamEvent{
			{Type: daemon.EventReset, Snapshot: &daemon.Session{Status: daemon.AgentStatus{Running: running, Idle: !running}}},
			{Type: daemon.EventUser, Replayed: true, Timestamp: &start, Text: "hello"},
			{Type: daemon.EventMessage, Replayed: true, Timestamp: &end, Text: reply},
			{Type: daemon.EventUsage, Replayed: true, SnapshotOrigin: true, EndsIdleHistory: !running},
		} {
			m.handleStreamEvent(event)
		}
		m.refreshViewportContent()
		rows := strings.Split(ansi.Strip(m.View()), "\n")
		found := false
		for _, row := range rows {
			if strings.Contains(row, "⧉") {
				found = true
				if !strings.Contains(row, "3s") || !strings.Contains(row, transcript.Outcome(false, false, end-start).Face(end)) {
					t.Fatalf("restored signoff lost face or elapsed time: %q", row)
				}
			}
		}
		if found == running {
			t.Fatalf("running=%v: signoff visible=%v", running, found)
		}
		if found {
			last := m.History.Entries()[m.History.Len()-1]
			if got, ok := m.replyMarkdown(transcript.EntryKey(last)); !ok || got != reply {
				t.Fatalf("restored copy returned %q, %v", got, ok)
			}
		}
	}
}

// Rendered rows must not depend on what the markdown piece cache happens to
// hold: the cache is a memo, and any future change to what it keeps (a window,
// a budget, an eviction) must not move a byte on screen. A rebuild with the
// cache empty is the path a scroll back up or a resize takes.

// settledCacheEntries is a transcript of prose, code, tool rows and signoffs,
// long enough to trim rows past the caps.
func settledCacheEntries(count int) []transcript.Entry {
	var entries []transcript.Entry
	for i := range count {
		entries = append(entries,
			transcript.Entry{
				ID: fmt.Sprintf("u%d", i), Kind: transcript.EntryUser, Source: "chat", Speaker: "You", Timestamp: int64(i) * 1000,
				Text: fmt.Sprintf("question %d: does the cache change what this row says?\n\nA paragraph that wraps at the body width, with `inline code` in it, so the render is not one line.", i),
			},
			transcript.Entry{
				ID: fmt.Sprintf("a%d", i), Kind: transcript.EntryAssistant, Speaker: "albedo", Timestamp: int64(i)*1000 + 1,
				Text: fmt.Sprintf("### answer %d\n\nThe block below is the one that costs, and it is the same block every time:\n\n```go\nfunc answer%d(rows []string) int {\n\treturn len(rows)\n}\n```\n\n- a list item that wraps at the body width, long enough to be worth measuring\n- another one\n", i, i),
			},
			transcript.Entry{
				ID: fmt.Sprintf("t%d", i), Kind: transcript.EntryTool, ToolName: "run", Timestamp: int64(i)*1000 + 2,
				ToolArgs:   map[string]any{"code": "print(1)"},
				ToolResult: strings.Repeat("line of output\n", 4),
				ToolTrace: &daemon.ToolTrace{Activities: []daemon.ToolActivity{
					{Kind: "run", Target: "go -C cli test ./internal/tui"},
					{Kind: "read", Target: "/w/chat_history.go"},
				}},
			},
			transcript.Entry{ID: fmt.Sprintf("e%d", i), Kind: transcript.EntryTurnEnd, Mood: transcript.MoodDone, ElapsedMs: 1200, Timestamp: int64(i)*1000 + 3},
		)
	}
	return entries
}

// settledAt settles entries the way a stream does, one appended at a time, so
// rows are trimmed against the caps as they arrive.
func settledAt(t *testing.T, entries []transcript.Entry, width int) *ChatModel {
	t.Helper()
	m := newTestChatModel(t, &daemon.Session{ID: "s", Workspace: "/w"})
	m.SetSize(width, 40)
	for _, entry := range entries {
		m.appendSettledEntry(entry)
	}
	return &m
}

// TestSettledRowsSurviveAColdCache rebuilds the transcript with the markdown
// cache intact and with it emptied, at two body widths, and requires the same
// rows, the same spans, and the same count of rows dropped above them.
func TestSettledRowsSurviveAColdCache(t *testing.T) {
	entries := settledCacheEntries(150)
	t.Cleanup(clearPieces)
	for _, width := range []int{80, 120} {
		t.Run(fmt.Sprintf("%d-cols", width), func(t *testing.T) {
			m := settledAt(t, entries, width)
			m.rebuildSettledLines()
			if m.droppedSettledLines == 0 {
				t.Fatalf("test transcript settled %d rows without trimming any", len(m.settledLines))
			}
			rows, spans, dropped := slices.Clone(m.settledLines), slices.Clone(m.settledSpans), m.droppedSettledLines

			clearPieces()
			m.rebuildSettledLines()
			if !slices.Equal(rows, m.settledLines) {
				t.Fatalf("a cold cache drew %d rows where the warm one drew %d: %s",
					len(m.settledLines), len(rows),
					firstDifference(strings.Join(rows, "\n"), strings.Join(m.settledLines, "\n")))
			}
			if !slices.Equal(spans, m.settledSpans) || dropped != m.droppedSettledLines {
				t.Fatalf("a cold cache changed the spans (%d vs %d) or the rows dropped (%d vs %d)",
					len(m.settledSpans), len(spans), m.droppedSettledLines, dropped)
			}
		})
	}
}

// A turn can straddle any number of HTTP history pages. Its footer must
// agree with the recorded input and outcome after those pages are joined.
func TestReplySignoffsSurviveHistoryPagination(t *testing.T) {
	property.Check(t, func(p *rapid.T) {
		var events []daemon.StreamEvent
		var replies []string
		var durations []int64
		var moods []transcript.Mood
		stamp := int64(1000)
		add := func(kind daemon.EventType, text, origin string) {
			stamp += rapid.Int64Range(1, 8000).Draw(p, "interval")
			events = append(events, daemon.StreamEvent{Type: kind, Text: text, Origin: origin, Timestamp: new(stamp), EntryID: strconv.Itoa(len(events) + 1), Replayed: true})
		}
		for i := range 3 {
			add(daemon.EventUser, "prompt", "")
			start := stamp
			stopped := rapid.Bool().Draw(p, "interrupted")
			pieces := 1
			if stopped {
				pieces = rapid.IntRange(0, 2).Draw(p, "partial replies")
			}
			var text []string
			for j := range pieces {
				s := fmt.Sprintf("**reply %d.%d**", i, j)
				text = append(text, s)
				add(daemon.EventMessage, s, "")
			}
			if stopped {
				add(daemon.EventNote, "The user stopped this response here.", "note")
			}
			replies = append(replies, strings.Join(text, "\n\n"))
			durations = append(durations, stamp-start)
			moods = append(moods, transcript.Outcome(false, stopped, stamp-start))
		}
		m := newTestChatModel(t, &daemon.Session{ID: "s"})
		m.SetSize(80, 24)
		m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventReset, Snapshot: &daemon.Session{Status: daemon.AgentStatus{Idle: true}}})
		first := rapid.IntRange(0, len(events)-1).Draw(p, "snapshot start")
		for _, event := range events[first:] {
			m.handleStreamEvent(event)
		}
		m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventUsage, Replayed: true, EndsIdleHistory: true})
		for first > 0 {
			start := rapid.IntRange(0, first-1).Draw(p, "page start")
			m.loadingOlder = true
			m = m.showOlder(ChatOlderLoadedMsg{SessionID: m.SessionID, Generation: m.Generation, Page: &daemon.HistoryPage{Events: events[start:first]}})
			first = start
		}
		seen := 0
		for _, e := range m.History.Entries() {
			if e.Kind != transcript.EntryTurnEnd {
				continue
			}
			if seen >= len(replies) {
				p.Fatal("duplicate signoff")
			}
			text, ok := m.replyMarkdown(transcript.EntryKey(e))
			if e.ElapsedMs != durations[seen] || e.Mood != moods[seen] || text != replies[seen] || ok != (text != "") {
				p.Fatalf("turn %d: duration %d/%d, transcript.Mood %s/%s, copy %q/%q", seen, e.ElapsedMs, durations[seen], e.Mood, moods[seen], text, replies[seen])
			}
			seen++
		}
		if seen != len(replies) {
			p.Fatalf("got %d footers for %d turns", seen, len(replies))
		}
	})
}

// A salvaged stop note closes the reply at the note's durable position. Keep
// that boundary when the reply is restored from the reset or an older page.
func TestReplayStampsSalvagedSignoff(t *testing.T) {
	property.Check(t, func(p *rapid.T) {
		first := rapid.Int64Range(1, 100_000).Draw(p, "first position")
		stamp := int64(1000)
		events := []daemon.StreamEvent{
			{Type: daemon.EventUser, Replayed: true, EntryID: "input", Position: first, Timestamp: &stamp, Text: "prompt"},
			{Type: daemon.EventMessage, Replayed: true, EntryID: "answer", Position: first + 1, Timestamp: &stamp, Text: "reply"},
			{Type: daemon.EventNote, Replayed: true, EntryID: "stop", Position: first + 2, Timestamp: &stamp, Origin: "note", Text: "The user stopped this response here."},
			{Type: daemon.EventMessage, Replayed: true, EntryID: "empty", Position: first + 3, Timestamp: &stamp},
		}
		m := newTestChatModel(t, &daemon.Session{ID: "s"})
		m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventReset})
		for _, event := range events {
			m.handleStreamEvent(event)
		}
		paged, _ := transcript.ReplayTranscript(events, m.AgentName)
		for _, entries := range [][]transcript.Entry{m.History.Entries(), paged} {
			if len(entries) != 4 || entries[3].Kind != transcript.EntryTurnEnd || entries[3].Seq != first+2 {
				p.Fatalf("restore lost the signoff position: %+v", entries)
			}
		}
		// A wire commit still stamps a live signoff.
		m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventUser, Text: "another prompt"})
		m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventMessage, Text: "another reply"})
		m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventTurnCompleted})
		m.handleStreamEvent(daemon.StreamEvent{Type: daemon.EventCommitted, Seq: first + 4})
		last := m.History.Entries()[m.History.Len()-1]
		if last.Kind != transcript.EntryTurnEnd || last.Seq != first+4 {
			p.Fatalf("live commit lost the signoff position: %+v", last)
		}
	})
}

// wrappedDaemon answers GET /wrapped with each of answers in turn, the last
// one again after that, and records every request.
type wrappedDaemon struct {
	mu       sync.Mutex
	answers  [][]byte
	requests []string
}

func (f *wrappedDaemon) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	switch {
	case r.URL.Path == "/server":
		_, _ = w.Write(testwire.ServerWith("stats"))
	case r.URL.Path == "/wrapped":
		answer := f.answers[0]
		if len(f.answers) > 1 {
			f.answers = f.answers[1:]
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer)
	case strings.HasSuffix(r.URL.Path, "/seen") && r.Method == http.MethodPut:
		w.WriteHeader(http.StatusNoContent)
	default:
		testwire.WriteProblem(w, http.StatusNotFound, "not_found", r.URL.Path)
	}
}

func (f *wrappedDaemon) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// computingWrapped is the fixture's year while the daemon counts it for the
// first time: nothing to show yet, phase done of total along.
func computingWrapped(phase string, done int) []byte {
	return fmt.Appendf(nil, `{"year":2026,"status":"computing","available":true,"seen":false,"seen_at":null,"computed_at":null,"report":null,"kaomoji":null,"failure":null,"progress":{"phase":%q,"done":%d,"total":200}}`, phase, done)
}

// wrappedWorkspace is a chat on a daemon that answers /wrapped from f, with
// timers that fire at once.
func wrappedWorkspace(t *testing.T, f *wrappedDaemon) *Workspace {
	t.Helper()
	server := testwire.NewDaemon(t, http.HandlerFunc(f.serve))
	conn, err := daemon.Attach(t.Context(), daemon.ConnectionSnapshot{Port: server.Listener.Addr().(*net.TCPAddr).Port, Token: "token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.HTTPClient().CloseIdleConnections)
	session := daemon.Session{ID: "s", Workspace: "/work"}
	app := NewWorkspace(conn, Bootstrap{Sessions: []daemon.Session{session}}, &session, "/work", false, nil)
	t.Cleanup(func() { app.Chat.Close() })
	app.Tick = func(_ time.Duration, fire func(time.Time) tea.Msg) tea.Cmd {
		return func() tea.Msg { return fire(time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)) }
	}
	app.Client.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	return app
}

// noticed reports whether the chat, or the workspace before a chat shows
// notices, has one saying text.
func noticed(app *Workspace, text string) bool {
	says := func(n Notice) bool { return strings.Contains(n.Message, text) }
	return slices.ContainsFunc(app.Chat.Notices, says) || slices.ContainsFunc(app.Notices, says)
}

// A ready year nobody has seen opens over the screen the client started on,
// is marked seen once its first card is up, and esc goes back to the chat.
func TestStartupOpensAnUnseenWrappedAndMarksItSeen(t *testing.T) {
	f := &wrappedDaemon{answers: [][]byte{testwire.WrappedState}}
	app := wrappedWorkspace(t, f)
	pickerActionsSettle(t, app, app.greetWrapped())
	if app.State != AppStateWrapped {
		t.Fatalf("the greeting left state %v", app.State)
	}
	if view := ansi.Strip(app.Client.View().Content); !strings.Contains(view, "albedo wrapped") {
		t.Fatalf("the first card is not on screen:\n%s", view)
	}
	if !slices.Contains(f.asked(), "PUT /wrapped/2026/seen") {
		t.Fatalf("the shown year was not marked seen: %v", f.asked())
	}
	_, cmd := app.Client.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	pickerActionsSettle(t, app, cmd)
	if app.State != AppStateChat {
		t.Fatalf("esc left state %v", app.State)
	}
}

// A year the daemon is still counting at startup opens a card on an untouched
// screen at once, which says how far the daemon has got and rolls into the
// story once the year is ready.
func TestStartupWaitsForAWrappedOnACardThatRollsIntoTheStory(t *testing.T) {
	f := &wrappedDaemon{answers: [][]byte{computingWrapped("gathering", 126), computingWrapped("counting", 50), testwire.WrappedState}}
	app := wrappedWorkspace(t, f)
	_, poll := app.Client.Update(app.greetWrapped()())
	if app.State != AppStateWrapped {
		t.Fatalf("a year still being counted left state %v", app.State)
	}
	view := ansi.Strip(app.Client.View().Content)
	for _, want := range []string{"gathering your 2026", "reading older history for the hourly counts", "63%", "esc to skip"} {
		if !strings.Contains(view, want) {
			t.Fatalf("the waiting card does not say %q:\n%s", want, view)
		}
	}
	if slices.Contains(f.asked(), "PUT /wrapped/2026/seen") {
		t.Fatal("a year still being counted was marked seen")
	}
	pickerActionsSettle(t, app, poll)
	if app.State != AppStateWrapped || !app.Wrapped.Played() {
		t.Fatalf("the ready year did not roll into the story: state %v", app.State)
	}
	if got := strings.Count(strings.Join(f.asked(), "\n"), "GET /wrapped?"); got != 3 {
		t.Fatalf("asked for the wrapped %d times, want twice while computing and once ready", got)
	}
	if !slices.Contains(f.asked(), "PUT /wrapped/2026/seen") {
		t.Fatalf("the shown year was not marked seen: %v", f.asked())
	}
}

// Esc on the waiting card goes to the chat, which says the year is ready once
// it is, without playing it or marking it seen.
func TestSkippingTheWaitingCardLeavesANoticeOnceReady(t *testing.T) {
	f := &wrappedDaemon{answers: [][]byte{computingWrapped("gathering", 10), computingWrapped("counting", 50), testwire.WrappedState}}
	app := wrappedWorkspace(t, f)
	app.Client.Update(app.greetWrapped()())
	_, skip := app.Client.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	pickerActionsSettle(t, app, skip)
	if app.State != AppStateChat {
		t.Fatalf("esc on the waiting card left state %v", app.State)
	}
	if slices.Contains(f.asked(), "PUT /wrapped/2026/seen") {
		t.Fatal("a skipped year was marked seen")
	}
	if !noticed(app, "your 2026 wrapped is ready ✧ /wrapped") {
		t.Fatalf("no notice that the wrapped is ready: %+v %+v", app.Chat.Notices, app.Notices)
	}
}

// A year whose count keeps moving is asked for however long it takes, so it
// still ends in the notice; one whose count stops is given up on.
func TestTheGreetingWaitsForACountThatMoves(t *testing.T) {
	for _, moving := range []bool{true, false} {
		next := computingWrapped("gathering", 10)
		if moving {
			next = computingWrapped("gathering", 11)
		}
		f := &wrappedDaemon{answers: [][]byte{computingWrapped("gathering", 10), next, testwire.WrappedState}}
		app := wrappedWorkspace(t, f)
		first := app.greetWrapped()()
		app.Client.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
		_, poll := app.Client.Update(first)
		app.greeting.polls = greetingPollLimit
		pickerActionsSettle(t, app, poll)
		if got := noticed(app, "your 2026 wrapped is ready ✧ /wrapped"); got != moving {
			t.Errorf("a count that moved %v: noticed %v", moving, got)
		}
	}
}

// Once the person has started typing, a year counted later is only a notice.
func TestStartupOnlyMentionsAWrappedCountedAfterThePersonStartedTyping(t *testing.T) {
	f := &wrappedDaemon{answers: [][]byte{computingWrapped("counting", 50), testwire.WrappedState}}
	app := wrappedWorkspace(t, f)
	first := app.greetWrapped()()
	app.Client.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
	_, poll := app.Client.Update(first)
	pickerActionsSettle(t, app, poll)
	if app.State != AppStateChat {
		t.Fatalf("a wrapped took over a screen the person was typing on: %v", app.State)
	}
	if slices.Contains(f.asked(), "PUT /wrapped/2026/seen") {
		t.Fatal("a wrapped only mentioned was marked seen")
	}
	if !noticed(app, "your 2026 wrapped is ready ✧ /wrapped") {
		t.Fatalf("no notice that the wrapped is ready: %+v %+v", app.Chat.Notices, app.Notices)
	}
}

// A seen year, or a daemon without stats, greets with nothing.
func TestStartupSaysNothingOfASeenWrappedOrADaemonWithoutStats(t *testing.T) {
	var state map[string]any
	if err := json.Unmarshal(testwire.WrappedState, &state); err != nil {
		t.Fatal(err)
	}
	state["seen"], state["seen_at"] = true, "2026-12-01T09:00:00Z"
	seen, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	f := &wrappedDaemon{answers: [][]byte{seen}}
	app := wrappedWorkspace(t, f)
	pickerActionsSettle(t, app, app.greetWrapped())
	if app.State != AppStateChat || noticed(app, "wrapped") {
		t.Fatalf("a seen wrapped greeted: state %v", app.State)
	}

	plain := commandTestConnection(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a daemon without stats was asked %s", r.URL.Path)
	})
	session := daemon.Session{ID: "s", Workspace: "/work"}
	without := NewWorkspace(plain, Bootstrap{Sessions: []daemon.Session{session}}, &session, "/work", false, nil)
	t.Cleanup(func() { without.Chat.Close() })
	if cmd := without.greetWrapped(); cmd != nil {
		t.Fatal("a daemon without stats was asked for a wrapped")
	}
	for _, name := range []string{"/stats", "/wrapped"} {
		if slices.ContainsFunc(without.Chat.CommandMenu.Matches(name, len(name)), func(c commandmenu.ChatCommand) bool { return c.Name == name }) {
			t.Errorf("%s is offered by a daemon without stats", name)
		}
	}
}

// /wrapped takes a year to replay, and says how when what follows is not one.
func TestWrappedCommandPlaysTheYearAsked(t *testing.T) {
	f := &wrappedDaemon{answers: [][]byte{testwire.WrappedState}}
	app := wrappedWorkspace(t, f)
	_, cmd := app.Client.Update(ChatExecuteCommandMsg{Name: "/wrapped", Args: "soon"})
	pickerActionsSettle(t, app, cmd)
	if app.State != AppStateChat || !slices.ContainsFunc(append(app.Chat.Notices, app.Notices...), func(n Notice) bool { return n.Error && strings.Contains(n.Message, "/wrapped takes a year") }) {
		t.Fatalf("a word for a year opened state %v without saying how", app.State)
	}
	_, cmd = app.Client.Update(ChatExecuteCommandMsg{Name: "/wrapped", Args: "2025"})
	pickerActionsSettle(t, app, cmd)
	if app.State != AppStateWrapped || !slices.ContainsFunc(f.asked(), func(r string) bool { return strings.HasPrefix(r, "GET /wrapped?year=2025&") }) {
		t.Fatalf("/wrapped 2025 opened state %v after %v", app.State, f.asked())
	}
}

func startedSession(id string, at int64, running bool) daemon.StartedSession {
	return daemon.StartedSession{
		Doing: "reading the tests",
		ID:    id, Title: id, Model: "openai/gpt-6-luna", CreatedAt: &at,
		Status: daemon.AgentStatus{Running: running, Idle: !running},
	}
}

// startedChat is a chat of two turns: messages at 10, 20 and 30, 40.
func startedChat(t *testing.T) *ChatModel {
	t.Helper()
	m := newTestChatModel(t, &daemon.Session{ID: "lead", Workspace: "/work"})
	m.SetSize(90, 30)
	for _, entry := range []transcript.Entry{
		{Kind: transcript.EntryUser, ID: "u1", Text: "split this up", Timestamp: 10},
		{Kind: transcript.EntryAssistant, ID: "a1", Text: "on it", Timestamp: 20},
		{Kind: transcript.EntryUser, ID: "u2", Text: "and now", Timestamp: 30},
		{Kind: transcript.EntryAssistant, ID: "a2", Text: "finished", Timestamp: 40},
	} {
		m.appendSettledEntry(entry)
	}
	m.refreshViewportContent()
	return &m
}

func (m *ChatModel) readStarted(sessions ...daemon.StartedSession) {
	m.handleStartedMsg(ChatStartedMsg{SessionID: m.SessionID, Generation: m.Generation, Poll: m.startedPoll, Sessions: sessions})
}

// order is where each of words first shows in the transcript, as it is drawn.
func order(m *ChatModel, words ...string) string {
	var found []string
	for _, row := range m.frameLines {
		plain := ansi.Strip(row)
		for _, word := range words {
			if strings.Contains(plain, word) {
				found = append(found, word)
			}
		}
	}
	return strings.Join(found, " ")
}

func alphaRow(t *testing.T, m *ChatModel) (int, string) {
	t.Helper()
	for i, row := range m.frameLines {
		if act, ok := transcript.ActionOf(row); ok && act == (transcript.RowAction{Verb: transcript.VerbSession, Key: "alpha"}) {
			return i, ansi.Strip(row)
		}
	}
	t.Fatalf("no row for alpha in:\n%s", strings.Join(m.frameLines, "\n"))
	return 0, ""
}

func TestStartedSessionsShowWhereTheyWereStarted(t *testing.T) {
	m := startedChat(t)
	m.readStarted(startedSession("late", 50, true), startedSession("beta", 25, false), startedSession("alpha", 22, true))
	want := "split on alpha beta now finished late"
	if got := order(m, "split", "on it", "alpha", "beta", "now", "finished", "late"); got != strings.Replace(want, "on ", "on it ", 1) {
		t.Fatalf("drawn as %q, want %q", got, want)
	}
	_, row := alphaRow(t, m)
	for _, part := range []string{"alpha", "gpt-6-luna", "working", "reading the tests"} {
		if !strings.Contains(row, part) {
			t.Errorf("row %q lacks %q", row, part)
		}
	}
	// what follows settles below the rows already there
	m.appendSettledEntry(transcript.Entry{Kind: transcript.EntryUser, ID: "u3", Text: "thanks", Timestamp: 60})
	m.refreshViewportContent()
	if got := order(m, "finished", "late", "thanks"); got != "finished late thanks" {
		t.Fatalf("after the next message: %q", got)
	}
}

func TestStartedSessionsBeforeTheLoadedHistoryWaitForIt(t *testing.T) {
	m := startedChat(t)
	m.olderBefore, m.olderMore = 5, true
	m.readStarted(startedSession("old", 5, false), startedSession("alpha", 22, false))
	if got := order(m, "old", "alpha"); got != "alpha" {
		t.Fatalf("with older history unread: %q", got)
	}
	m.showOlder(ChatOlderLoadedMsg{})
	m.olderBefore, m.olderMore = 0, false
	m.burstEpoch++
	m.rebuildSettledLines()
	m.refreshViewportContent()
	if got := order(m, "old", "split", "alpha"); got != "old split alpha" {
		t.Fatalf("with all history read: %q", got)
	}
}

func TestALinkToAStartedSessionIsCrossedOffWhenItIsClosedOut(t *testing.T) {
	m := startedChat(t)
	m.appendSettledEntry(transcript.Entry{
		Kind: transcript.EntryAssistant, ID: "a3", Timestamp: 60,
		Text: "- [fix alpha](session:alpha): the build\n- [read beta](session:beta): the notes",
	})
	item := func(word string) string {
		for _, row := range m.frameLines {
			if strings.Contains(ansi.Strip(row), word) {
				return row
			}
		}
		return ""
	}
	alpha, beta := startedSession("alpha", 22, false), startedSession("beta", 25, false)
	m.readStarted(alpha, beta)
	if row := ansi.Strip(item("the build")); !strings.Contains(row, "fix alpha: the build") || strings.Contains(row, "✓") {
		t.Fatalf("an idle session's item reads %q", row)
	}
	alpha.Archived = true
	m.readStarted(alpha, beta)
	if row := ansi.Strip(item("the build")); !strings.Contains(row, "✓ fix alpha: the build") {
		t.Fatalf("an archived session's item reads %q", row)
	}
	if row := item("the build"); !strings.Contains(row, "9") || strings.Contains(ansi.Strip(item("the notes")), "✓") {
		t.Fatalf("only the archived session's item is crossed off: %q", row)
	}
}

func TestStartedRowsChangeInPlace(t *testing.T) {
	m := startedChat(t)
	m.readStarted(startedSession("alpha", 22, true), startedSession("late", 50, true))
	at, _ := alphaRow(t, m)
	rows := len(m.frameLines)

	before := m.frameLines[at]
	if m.handleStartedTickMsg(ChatStartedTickMsg{SessionID: m.SessionID, Generation: m.Generation}) == nil {
		t.Fatal("the animation stopped while sessions work")
	}
	if m.frameLines[at] == before {
		t.Error("a tick left the working row as it was")
	}

	m.readStarted(startedSession("alpha", 22, false), startedSession("late", 50, false))
	if now, row := alphaRow(t, m); now != at || len(m.frameLines) != rows || !strings.Contains(row, "idle") {
		t.Errorf("row %d of %d reads %q, want row %d of %d idle", now, len(m.frameLines), row, at, rows)
	}
	if m.handleStartedTickMsg(ChatStartedTickMsg{SessionID: m.SessionID, Generation: m.Generation}) != nil {
		t.Error("the animation goes on with every session idle")
	}

	// a failed read keeps the rows
	m.handleStartedMsg(ChatStartedMsg{Err: errors.New("gone"), SessionID: m.SessionID, Generation: m.Generation, Poll: m.startedPoll})
	alphaRow(t, m)
}

func TestStartedRowOpensItsSession(t *testing.T) {
	m := startedChat(t)
	m.readStarted(startedSession("alpha", 22, true), startedSession("late", 50, false))
	opens := func(how string, cmd tea.Cmd, want string) {
		t.Helper()
		if cmd == nil {
			t.Fatalf("%s opened nothing", how)
		}
		if msg, ok := cmd().(ChatOpenStartedMsg); !ok || msg.Session.ID != want {
			t.Fatalf("%s sent %#v, want %s opened", how, cmd(), want)
		}
	}
	at, _ := alphaRow(t, m)
	opens("a click", m.actAtCol(at, 6), "alpha")

	press := func(key tea.KeyPressMsg) tea.Cmd { return m.handleKeyPress(key) }
	up := tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt}
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	press(up)
	opens("the newest row", press(enter), "late")
	press(up)
	opens("the row above", press(enter), "alpha")

	press(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.Renderer.Started().Selected() != "" {
		t.Error("escape kept the row selected")
	}
	press(up)
	press(tea.KeyPressMsg{Code: 'h', Text: "h"})
	if m.Renderer.Started().Selected() != "" || m.TextArea.Value() != "h" {
		t.Errorf("typing left %q selected and wrote %q", m.Renderer.Started().Selected(), m.TextArea.Value())
	}
}

func TestStartedSessionsAreReadFromTheDaemon(t *testing.T) {
	var asked string
	conn := commandTestConnection(t, func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("started_by")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"id":"child","configuration_etag":"\"1\"","automatic_name":"Fix the build","workspace":"/work","location":{"host":null,"user":null,"path":"/work","label":null},"parent_id":null,"address":null,"depth":0,"closed":false,"activity_at":"2026-12-26T00:00:00Z","role":"","provider_profile":"p","effort":"high","fast":false,"preview":{"text":"","transcript_count":0,"truncated":false},"preferences":{"pinned":false,"pin_order":null,"archived":false,"opens":0},"current_progress":[],"cursor":null,"root_id":"child","name":"Fix the build","model":"gpt-6-luna","created_at":"2026-12-26T00:00:00Z","status":{"phase":"running","run_id":"r","interrupt_requested":false,"blocking_reason":null},"activity":{"lines":[{"kind":"assistant","text":"running go vet"}],"output_scalars":14,"output_utf8_bytes":14,"observed_at":"2026-12-26T00:00:00Z","latest_input":null,"latest_answer":null}}],"next":null}`))
	})
	m := startedChat(t)
	m.artifactConn = conn
	msg, ok := m.startedCmd()().(ChatStartedMsg)
	if !ok || msg.Err != nil || asked != "lead" || len(msg.Sessions) != 1 {
		t.Fatalf("asked for %q and got %#v", asked, msg)
	}
	if got := msg.Sessions[0]; !got.Working() || got.Doing != "running go vet" || got.CreatedAtMs() == 0 {
		t.Errorf("read %#v", got)
	}
}
