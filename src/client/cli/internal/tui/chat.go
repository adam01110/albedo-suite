package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/platform/config"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/terminalclient/clipboard"
	"albedo/cli/internal/terminalclient/widgets"
	"albedo/cli/internal/tui/chat/commandmenu"
	"albedo/cli/internal/tui/chat/localprompt"
	"albedo/cli/internal/tui/chat/questions"
	"albedo/cli/internal/tui/chat/transcript"
	"albedo/cli/internal/tui/screens/pickers/folder"
	"albedo/cli/internal/tui/screens/pickers/folder/transfer"
	sessionlist "albedo/cli/internal/tui/screens/pickers/sessions"
	"albedo/cli/internal/tui/screens/terms"
)

type pendingOperation struct {
	Handle  *daemon.OperationHandle
	Expired bool
}

type PendingUserTurn struct {
	Handle         *daemon.OperationHandle
	OperationID    string
	BlockingReason string
	Text           string
	Images         []daemon.ImageAttachment
	Pastes         []string
	At             int64
	Expired        bool
	Queued         bool
}

const (
	MaxPendingUsers      = 10
	MaxSettledLines      = 1000
	MaxSettledLinesBytes = 256 * 1024
	// olderPageRows is how many transcript rows a reset replays and each
	// older page adds; the daemon widens both back to a turn's start.
	olderPageRows = 120
)

var (
	phaseResting   = daemon.PhaseResting
	phaseReasoning = daemon.PhaseReasoning
	phaseTool      = daemon.PhaseTool
)

// burstRowsKey is what the cached live burst rows were rendered for: which
// entries end the transcript (count and evictions, since an eviction swaps the
// head without changing the count), how wide they render, where paths are
// named from, and which of them group at all.
type burstRowsKey struct {
	geometry transcript.Geometry
	flags    transcript.DisplayFlags
	entries  int
	evicted  int
	epoch    int
}

// liveFrame is the shortest wait between two renderings of a growing reply:
// 20 a second, where painting the frame costs more than rendering what arrived.
const liveFrame = 50 * time.Millisecond

type ChatModel struct {
	chatSuite

	openingPreview   []transcript.Entry
	transcript       transcript.State
	Renderer         transcript.Renderer
	liveDrawn        time.Time
	streamCtx        context.Context
	Usage            *daemon.Usage
	progressByCallID map[string]*daemon.ToolProgress
	eventChan        chan streamDelivery
	// window is the context window of windowModel, read once per model so
	// the footer can say how full the context is.
	window            *int
	client            *daemon.ChatClient
	shellIDsByCommand map[string]string
	shellOutputOwner  string
	artifactConn      *daemon.Connection
	openBrowser       func(string)
	statusNow         func() time.Time
	// liveNow is the clock a growing reply's draws are paced by; nil reads
	// the real one.
	liveNow func() time.Time
	// termsFor is the terms warning a message on a profile still owes, if
	// any; terms holds termsHeld back until it is answered.
	termsFor func(profile string) *daemon.Terms
	terms    *terms.Warning
	History  *transcript.BoundedHistory
	// Selection coordinates use frameLines, the whole transcript as last
	// drawn, so a selection can extend beyond the viewport.
	dragAnchor   *transcript.Point
	streamCancel context.CancelFunc
	windowModel  *string
	// moved is where the session went when it moved to another daemon; the
	// banner above the composer offers to open it there. movedNote is the
	// attach in flight or, with movedFailed, why the last one failed.
	moved *daemon.SessionMoved
	// movePending is the session's move waiting in its checklist; the
	// banner's enter reopens it.
	movePending *daemon.SessionMovePending
	// liveRows is the reply streaming in: its finished blocks are framed
	// once and only the block still growing is rendered again, so a draw
	// costs what arrived rather than the length of the reply. While only
	// its text grows it redraws at most once per liveInterval, a few times
	// what the last rendering took; liveDue is a later redraw on its way.
	// settled is each named entry's rows from the last rebuild while reading
	// older history; see rebuildSettledLines.
	settled map[transcript.SettledKey]settledBlock
	// editing is the queued message the composer is editing, held meanwhile.
	editing              *queuedEdit
	pendingContinuations map[string]pendingOperation
	// frame caches the pieces of the last frame; see frameCache in chat_view.go.
	frame           *frameCache
	hostAuth        *hostSignIn
	liveRowsContext burstRowsKey
	// stretch is the phase run the status face animates.
	stretch             stretch
	termsHeld           string
	SessionID           string
	AgentName           string
	Workspace           string
	Host                string // the label of a remote workspace's host; "" when local
	Model               string
	modelName           string
	modelNameID         string
	modelNameProfile    string
	CyberAccess         string
	Effort              string
	Tier                string
	Pending             *daemon.PendingSwitch
	Provider            string
	CopyStatus          string
	settledToolLabel    string
	ThoughtProgressText string
	// hostHome is the remote home ~ names in the header, once the host's
	// probe reported it for hostAsked, the workspace it was asked for.
	hostHome, hostAsked string
	effortDefault       string
	effortDefaultSource string
	effortDefaultChoice string
	effortProfile       string
	localPrompt         localprompt.Model
	movedNote           string
	// moveStatus is a move to another daemon whose box was put away.
	moveStatus    string
	progressOrder []string
	// Images and Pastes are what was pasted into the composer as markers.
	Images promptImages
	Pastes promptPastes
	// userRows are the settled rows where user messages start.
	userRows      []int
	effortOptions []string
	effortLevels  []string
	tierOptions   []tierChoice
	// burstRows is the rendered frame of the trailing run of compact entries.
	// Its key names every input the rows depend on, so a refresh that changes
	// nothing redraws nothing, and nothing can ask for a stale frame.
	burstRows         []string
	liveRows          []string
	Notices           Notices
	settledLines      []string
	settledSpans      []settledSpan
	pendingUsers      []PendingUserTurn
	Glances           []PageGlance
	frameLines        []string
	Flags             transcript.DisplayFlags
	CommandMenu       commandmenu.Model
	Status            daemon.AgentStatus
	btw               btwState
	questions         questions.Dock
	terminalClipboard clipboard.Reader
	Viewport          pane
	TextArea          textarea.Model
	backspace         heldBackspace
	burstRowsKey      burstRowsKey
	dragHead          transcript.Point
	liveInterval      time.Duration
	// layoutSidebar is the sidebar width the last layout reserved.
	layoutSidebar      int
	effortSelected     int
	tierSelected       int
	Generation         int64
	copyStatusRevision uint64
	shellOutputRequest uint64
	burstEpoch         int
	ProgressFrame      int
	progressAt         int64 // Unix milliseconds at the most recent animation tick.
	Width              int
	// moodSeed selects the status-face animation for the current stretch.
	moodSeed            int64
	Height              int
	droppedSettledLines int
	settledLinesBytes   int64
	statusRevision      uint64
	statusPoll          uint64
	startedPoll         uint64
	scrollOffset        int
	scrollLimit         int
	dragDir             int
	dragGen             int
	// olderBefore is the first transcript row carried by the reset or last older page.
	olderBefore int64
	// settledOffset counts notice rows above the settled transcript.
	settledOffset      int
	streamStopped      bool
	shellSubmitting    bool
	shellOutputLoading bool
	Fast               bool
	liveDue            bool
	// queueHold is set while a hold on a queued message is in flight, so a
	// second Up does not hold the same message twice.
	queueHold        bool
	dragCtrl         bool
	composerDragging bool
	Follow           bool
	TurnFailed       bool
	Stopping         bool
	Stopped          bool
	// unseen is set when a reply finishes while the terminal is unfocused,
	// until it is focused again.
	unseen           bool
	animationActive  bool
	startedAnimating bool
	// blurred is set while the terminal reports it is unfocused, where a face
	// nobody sees is not worth a frame.
	blurred bool
	// rebuilding defers trimming until a re-render has placed the reading position.
	rebuilding bool
	// olderMore reports whether transcript rows precede olderBefore.
	olderMore bool
	// loadingOlder prevents overlapping history fetches.
	loadingOlder      bool
	isSending         bool
	interruptDeferred bool
	sentHere          bool
	movedFailed       bool
	// graphemes says the terminal measures grapheme clusters (mode 2027),
	// which Bubble Tea turns off when it hands the terminal to the editor.
	graphemes bool
}

// NewChatModel requires a session client. A nil client panics.
func NewChatModel(session *daemon.Session, client *daemon.ChatClient) ChatModel {
	if client == nil {
		panic("tui.NewChatModel: nil client")
	}
	ta := textarea.New()
	ta.Placeholder = ""
	ta.Prompt = chrome.PromptMark
	ta.CharLimit = 0
	ta.ShowLineNumbers = false
	ta.SetPromptFunc(chrome.PromptMarkWidth, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return chrome.PromptMark
		}
		return strings.Repeat(" ", chrome.PromptMarkWidth)
	})
	ta.KeyMap.InsertNewline.SetKeys("enter", "ctrl+m", "alt+enter", "shift+enter")
	ta.KeyMap.WordBackward.SetKeys("alt+left", "alt+b", "ctrl+left")
	ta.KeyMap.WordForward.SetKeys("alt+right", "alt+f", "ctrl+right")
	ta.SetHeight(6)
	st := ta.Styles()
	st.Focused.Prompt, st.Blurred.Prompt = chrome.DefaultStyles.Prompt, chrome.DefaultStyles.Prompt
	st.Focused.CursorLine, st.Blurred.CursorLine = lipgloss.NewStyle(), lipgloss.NewStyle()
	st.Focused.Placeholder, st.Blurred.Placeholder = chrome.DefaultStyles.Faint, chrome.DefaultStyles.Faint
	st.Cursor.Blink, st.Cursor.Color = false, nil
	ta.SetStyles(st)
	ta.Focus()

	vp := pane{width: 80, height: 20}

	bh := transcript.NewBoundedHistory(500, 2*1024*1024)

	ctx, cancel := context.WithCancel(context.Background())
	gen := time.Now().UnixNano()

	m := ChatModel{
		SessionID:    session.ID,
		Generation:   gen,
		AgentName:    cmp.Or(session.AssistantName, "albedo"),
		Workspace:    session.Workspace,
		Host:         folder.SessionHost(*session),
		Model:        session.Model,
		CyberAccess:  session.CyberAccess,
		Effort:       session.Effort,
		Tier:         session.Tier,
		Pending:      session.Pending,
		Fast:         session.Fast,
		Provider:     session.Provider,
		Glances:      session.Glances,
		moved:        session.Moved,
		movePending:  session.MovePending,
		client:       client,
		chatSuite:    newChatSuite(),
		History:      bh,
		Renderer:     transcript.NewRenderer(session.Workspace),
		Viewport:     vp,
		TextArea:     ta,
		CommandMenu:  commandmenu.New(),
		Flags:        transcript.DisplayFlags{Diffs: true},
		Follow:       true,
		btw:          btwState{exchange: session.SideQuestion},
		streamCtx:    ctx,
		streamCancel: cancel,
		eventChan:    make(chan streamDelivery, 16),
	}

	return m
}

func (m *ChatModel) Close() {
	m.terminalClipboard.Reset()
	if m.streamCancel != nil {
		m.streamCancel()
	}
}

func (m *ChatModel) AddNotice(message string) {
	if m.Notices.AddNotice(message) {
		m.syncViewportHeight()
	}
}

func (m *ChatModel) AddError(message string) {
	if m.Notices.AddError(message) {
		m.syncViewportHeight()
	}
}

func (m *ChatModel) ClearNotices() {
	// A successful mutation does not repair a stopped subscription.
	if m.streamStopped {
		return
	}
	if len(m.Notices) > 0 {
		m.Notices.Clear()
		m.syncViewportHeight()
	}
}

// Update handles msg, then fetches older history when it left you at the top.
func (m *ChatModel) Update(msg tea.Msg) (ChatModel, tea.Cmd) {
	if loaded, ok := msg.(ChatOlderLoadedMsg); ok {
		m.countOlderActivity(loaded)
		*m = m.showOlder(loaded)
		cmd := m.loadToolImage()
		return *m, cmd
	}
	if loaded, ok := msg.(toolImageLoadedMsg); ok {
		return m.acceptToolImage(loaded)
	}
	_, cmd := m.update(msg)
	cmd = tea.Batch(cmd, m.loadToolImage())
	if older := m.loadOlder(); older != nil {
		return *m, tea.Batch(cmd, older)
	}
	return *m, cmd
}

func (m *ChatModel) update(msg tea.Msg) (ChatModel, tea.Cmd) {
	if cmd, handled := m.handleBtwResult(msg); handled {
		return *m, cmd
	}
	if cmd, handled := m.handleShellResult(msg); handled {
		return *m, cmd
	}
	if cmd, handled := m.handleOperationResults(msg); handled {
		return *m, cmd
	}
	if cmd, handled := m.handleQueueEdit(msg); handled {
		return *m, cmd
	}
	if cmd, handled := m.handleInput(msg); handled {
		return *m, cmd
	}
	if cmd, handled := m.handleSessionEventMsg(msg); handled {
		return *m, cmd
	}
	if cmd, handled := m.handleStreamStateMsg(msg); handled {
		return *m, cmd
	}
	if cmd, handled := m.handleStartedMsgs(msg); handled {
		return *m, cmd
	}
	return *m, m.updateComposer(msg, nil)
}

func (m *ChatModel) isCurrentSession(sessionID string, generation int64) bool {
	return sessionID == m.SessionID && generation == m.Generation
}

func (m *ChatModel) handleSessionEventMsg(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case artifactOpenResult:
		return m.handleArtifactOpenResult(msg), true
	case ChatStatusPollMsg:
		if !m.isCurrentSession(msg.SessionID, msg.Generation) || msg.Poll != m.statusPoll || m.streamStopped {
			return nil, true
		}
		return m.statusCmd(), true
	case ChatStatusMsg:
		return m.handleStatusMsg(msg), true
	case ChatQuestionsLoadedMsg:
		m.handleQuestionsLoadedMsg(msg)
		return nil, true
	case ChatQuestionsSettledMsg:
		return m.handleQuestionsSettledMsg(msg), true
	case localprompt.Result:
		return m.promptAnswered(msg), true
	case ChatHostMsg:
		if m.isCurrentSession(msg.SessionID, msg.Generation) && msg.Workspace == m.Workspace && msg.Err == nil {
			_, m.hostHome = daemon.SplitLocation(msg.Status.Home)
		}
		return nil, true
	case ChatStreamEventMsg:
		return m.handleStreamEventMsg(msg), true
	}
	return nil, false
}

func (m *ChatModel) handleArtifactOpenResult(msg artifactOpenResult) tea.Cmd {
	switch {
	case msg.Err != nil:
		m.AddError(msg.Err.Error())
	case msg.Copied != "":
		return m.copied(msg.Copied)
	case msg.Notice != "":
		m.AddNotice(msg.Notice)
	}
	return nil
}

func (m *ChatModel) handleQuestionsLoadedMsg(msg ChatQuestionsLoadedMsg) {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
		return
	}
	// A failed read keeps the last sets it did read.
	if m.questions.Loaded(msg.Sets, msg.RequestGen, msg.Err, strings.TrimSpace(m.TextArea.Value()) != "", msg.ForceOpen) {
		m.syncLayout()
	}
}

func (m *ChatModel) handleQuestionsSettledMsg(msg ChatQuestionsSettledMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
		return nil
	}
	m.questions.Settled(msg.Err)
	m.questions.Decided(msg.Decision, msg.Err)
	m.syncLayout()
	// Re-read after a refused answer too: the set may have settled elsewhere.
	reload := m.loadQuestionsCmd(false)
	if msg.Decision.SetID == "" || msg.Err != nil {
		return reload
	}
	// The session it started belongs in this chat now, not at the next poll.
	return tea.Batch(reload, m.startedCmd())
}

func (m *ChatModel) handleStatusMsg(msg ChatStatusMsg) tea.Cmd {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) || m.streamStopped {
		return nil
	}
	if msg.Err == nil && msg.Status != nil && msg.Revision == m.statusRevision {
		m.applyStatusUpdate(msg)
	}
	home := m.hostHomeCmd()
	return tea.Batch(m.startAnimation(), m.statusPollCmd(), home, m.takeTurnNotification())
}

func (m *ChatModel) applyStatusUpdate(msg ChatStatusMsg) {
	previousHeight := m.chatLayout().transcriptHeight
	m.Status = *msg.Status
	m.Glances = msg.Glances
	if m.sidebarWidth() != m.layoutSidebar {
		m.SetSize(m.Width, m.Height)
	} else if m.chatLayout().transcriptHeight != previousHeight {
		m.syncViewportHeight()
	}
	defer m.reseedMood()
	if (!m.Status.Running || m.Status.Idle) && m.hasLiveStatusActivity() {
		m.settleIdleStatus()
	}
	m.reconcileStopped()
}

func (m *ChatModel) hasLiveStatusActivity() bool {
	// most polls find the session idle with nothing live to settle
	return m.latestProgress() != nil || m.settledToolLabel != "" || m.ThoughtProgressText != "" ||
		m.transcript.HasLiveOutput()
}

func (m *ChatModel) settleIdleStatus() {
	m.settleActiveStream()
	m.endActivity(false)
	m.clearAction()
	ends := m.transcript.CloseIdleTurn()
	for _, entry := range ends {
		m.appendSettledEntry(entry)
	}
	m.queueTurnNotification(ends)
	m.refreshViewportContent()
}

func (m *ChatModel) handleStreamEventMsg(msg ChatStreamEventMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation || m.streamStopped {
		return nil
	}
	// only a live event outdates a status reply in flight
	if !msg.Event.Replayed {
		m.statusRevision++
	}
	if msg.Event.Type == daemon.EventInvalidate {
		if msg.Event.Invalidation != nil && strings.HasPrefix(msg.Event.Invalidation.URL, "/extensions/questions/") {
			return tea.Batch(m.waitForNextEvent(), m.loadQuestionsCmd(false))
		}
		return m.waitForNextEvent()
	}
	before, entries, running := m.transcript, m.History.Len(), m.Status.Running
	refreshShellID := m.shellIDToRefresh(msg.Event)
	m.handleStreamEvent(msg.Event)
	var shellRefresh tea.Cmd
	if refreshShellID != "" {
		shellRefresh = m.shellOutputCmd(refreshShellID)
	}
	var draw tea.Cmd
	if m.onlyGrew(before, entries) && m.liveTime().Sub(m.liveDrawn) < m.liveInterval {
		draw = m.drawLiveLater()
	} else {
		m.refreshViewportContent()
	}

	var fade, window tea.Cmd
	if msg.Event.Type == daemon.EventUsage {
		fade, window = m.cacheFadeCmd(), m.windowCmd()
	}
	reconcile := m.streamReconcileCmds(msg.Event)
	if m.Status.Running != running {
		reconcile = append(reconcile, m.startedCmd())
	}
	reconcile = append(reconcile, m.waitForNextEvent(), m.startAnimation(), window, fade, draw, shellRefresh)
	reconcile = append(reconcile, m.takeTurnNotification())
	return tea.Batch(reconcile...)
}

func (m *ChatModel) shellIDToRefresh(evt daemon.StreamEvent) string {
	if evt.Type != daemon.EventShellCommand || evt.ShellCommand == nil {
		return ""
	}
	at := m.History.Find(evt.ShellCommand.ID)
	if at < 0 {
		return ""
	}
	entry := m.History.Entries()[at]
	if m.Renderer.ShellOutputGrew(entry, evt.ShellCommand) {
		return entry.ID
	}
	return ""
}

func (m *ChatModel) streamReconcileCmds(evt daemon.StreamEvent) []tea.Cmd {
	var reconcile []tea.Cmd
	// An answer given somewhere this client hears no notice from, such as a
	// Discord card, still arrives as the person's message.
	if evt.Type == daemon.EventUser && !evt.Replayed && m.questions.HasOpen() {
		reconcile = append(reconcile, m.loadQuestionsCmd(false))
	}
	if evt.Type == daemon.EventReset {
		reconcile = append(reconcile, m.loadQuestionsCmd(false))
		if evt.Snapshot != nil {
			reconcile = append(reconcile, m.syncLocalPrompt(evt.Snapshot.ExtensionEnabled))
		}
		for _, pending := range m.pendingUsers {
			if pending.Handle != nil && !pending.Expired {
				reconcile = append(reconcile, m.queryOperationCmd(pending.Handle))
			}
		}
		for _, pending := range m.pendingContinuations {
			if pending.Handle != nil && !pending.Expired {
				reconcile = append(reconcile, m.queryOperationCmd(pending.Handle))
			}
		}
	}
	return reconcile
}

func (m *ChatModel) handleStreamStateMsg(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, handled := m.handleChatMetadataMsg(msg); handled {
		return cmd, true
	}
	switch msg := msg.(type) {
	case ChatProgressTickMsg:
		return m.handleProgressTickMsg(msg), true
	case ChatStreamResultMsg:
		return m.handleStreamResultMsg(msg), true
	case ChatStreamClosedMsg:
		if msg.SessionID == m.SessionID && msg.Generation == m.Generation {
			m.endActivity(false)
			m.clearAction()
			m.refreshViewportContent()
		}
		return nil, true
	case chatHostAuthMsg:
		m.offerSignIn(msg)
		return nil, true
	case chatSignedInMsg:
		m.signedIn(msg)
		return nil, true
	}
	return nil, false
}

func (m *ChatModel) handleChatMetadataMsg(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatLiveDrawMsg:
		if m.isCurrentSession(msg.SessionID, msg.Generation) {
			m.liveDue = false
			m.refreshViewportContent()
		}
		return nil, true
	case ChatWindowMsg:
		if m.isCurrentSession(msg.SessionID, msg.Generation) && msg.Err == nil {
			m.window, m.windowModel = msg.Tokens, &msg.Model
		}
		return nil, true
	case chatModelNameMsg:
		m.applyModelNameMsg(msg)
		return nil, true
	case ChatCacheFadeMsg:
		return m.handleCacheFadeMsg(msg), true
	case FileOpenResultMsg:
		m.handleFileOpenResultMsg(msg)
		return nil, true
	case ChatClearCopyStatusMsg:
		if m.isCurrentSession(msg.SessionID, msg.Generation) && msg.Revision == m.copyStatusRevision {
			m.CopyStatus = ""
		}
		return nil, true
	}
	return nil, false
}

func (m *ChatModel) handleCacheFadeMsg(msg ChatCacheFadeMsg) tea.Cmd {
	// newer usage has its own countdown
	if !m.isCurrentSession(msg.SessionID, msg.Generation) || msg.Usage != m.Usage {
		return nil
	}
	return m.cacheFadeCmd()
}

func (m *ChatModel) handleFileOpenResultMsg(msg FileOpenResultMsg) {
	if msg.SessionID == m.SessionID && msg.Err != nil {
		m.AddError(fmt.Sprintf("could not open %s: %v", filepath.Base(msg.Target.Path), msg.Err))
	}
}

func (m *ChatModel) applyModelNameMsg(msg chatModelNameMsg) {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) || msg.Model != m.Model || msg.Profile != m.Provider || msg.Err != nil {
		return
	}
	m.modelName, m.modelNameID, m.modelNameProfile = msg.Label, msg.Model, msg.Profile
	m.effortDefault, m.effortDefaultSource, m.effortProfile = msg.DefaultEffort, msg.DefaultEffortSource, msg.ProfileEffort
}

func (m *ChatModel) handleProgressTickMsg(msg ChatProgressTickMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation || m.streamStopped {
		return nil
	}
	// a blurred terminal ends the animation instead of carrying it on
	// unseen; focus starts it again
	if !m.animating() || m.blurred {
		m.animationActive = false
		return nil
	}
	// the face lives in the status line, so the transcript stays as it is
	m.ProgressFrame++
	m.progressAt = msg.At.UnixMilli()
	return m.progressTickCmd()
}

func (m *ChatModel) handleStreamResultMsg(msg ChatStreamResultMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation || m.streamStopped {
		return nil
	}
	m.endActivity(false)
	m.clearAction()
	if msg.Recovering {
		m.AddNotice(fmt.Sprintf("Stream data could not be read; refreshing history: %v", msg.Err))
		return m.waitForNextEvent()
	}
	m.streamStopped = true
	m.animationActive = false
	m.AddError(fmt.Sprintf("Session stream stopped: %v. Reopen the session to reconnect.", msg.Err))
	m.refreshViewportContent()
	return nil
}

type ChatBackToSessionsMsg struct{}

type ChatQuitMsg struct{}

// ChatEditorFinishedMsg is sent after the external editor process exits.
type ChatEditorFinishedMsg struct {
	Err        error
	SessionID  string
	Text       string
	Generation int64
	Edited     bool
}

// FileOpenResultMsg is sent after attempting to open a file in an external editor.
type FileOpenResultMsg struct {
	Err       error
	SessionID string
	Target    FileTarget
}

// ChatOlderLoadedMsg carries a page of history from before what is shown.
type ChatOlderLoadedMsg struct {
	Err        error
	Page       *daemon.HistoryPage
	SessionID  string
	Generation int64
}

type ChatNewSessionMsg struct{}

type ChatOpenModelPickerMsg struct{}

type (
	ChatOpenTreePickerMsg struct{}
	ChatOpenForkPickerMsg struct{}
)

type ChatOpenQuotaMsg struct{}

type ChatOpenUsageMsg struct{}

type (
	ChatOpenStatsMsg   struct{}
	ChatOpenWrappedMsg struct{}
)

type ChatOpenContextInspectorMsg struct{}

type ChatOpenPageMsg struct {
	Command string
}

type ChatOpenLoginMsg struct {
	Name string
}

type ChatExecuteCommandMsg struct {
	Name string
	Args string
}

type ChatShellSubmitMsg struct {
	Err                      error
	SessionID, OriginalInput string
	Command                  daemon.ShellCommand
	Generation               int64
}

type ChatShellOutputMsg struct {
	Err        error
	ID, Text   string
	SessionID  string
	Generation int64
	Request    uint64
}

type ChatShellCancelMsg struct {
	Err        error
	SessionID  string
	Command    daemon.ShellCommand
	Generation int64
}

type ChatStreamEventMsg struct {
	SessionID  string
	Event      daemon.StreamEvent
	Generation int64
}

// ChatLiveDrawMsg redraws a growing reply whose last tokens waited.
type ChatLiveDrawMsg struct {
	SessionID  string
	Generation int64
}

type ChatProgressTickMsg struct {
	At         time.Time
	SessionID  string
	Generation int64
}

type ChatClearCopyStatusMsg struct {
	SessionID  string
	Generation int64
	Revision   uint64
}

type ChatStatusMsg struct {
	Err        error
	Status     *daemon.AgentStatus
	SessionID  string
	Glances    []PageGlance
	Generation int64
	Revision   uint64
}

// ChatHostMsg is the probe of the host a remote workspace is on.
type ChatHostMsg struct {
	Err        error
	SessionID  string
	Workspace  string
	Status     daemon.HostStatus
	Generation int64
}

// ChatWindowMsg carries the context window for the model a usage event named.
type ChatWindowMsg struct {
	Err        error
	Tokens     *int
	SessionID  string
	Model      string
	Generation int64
}

type chatModelNameMsg struct {
	Err                                               error
	SessionID, Profile, Model, Label                  string
	DefaultEffort, DefaultEffortSource, ProfileEffort string
	Generation                                        int64
}

// ChatCacheFadeMsg arrives when Usage's cached count reaches its next step.
type ChatCacheFadeMsg struct {
	Usage      *daemon.Usage
	SessionID  string
	Generation int64
}

type ChatStatusPollMsg struct {
	SessionID  string
	Generation int64
	Poll       uint64
}

// ChatStreamResultMsg follows all accepted events from the same subscription.
type ChatStreamResultMsg struct {
	Err        error
	SessionID  string
	Generation int64
	Recovering bool
}

type streamDelivery struct {
	Event      *daemon.StreamEvent
	Err        error
	Recovering bool
}

type ChatStreamClosedMsg struct {
	SessionID  string
	Generation int64
}

type ChatOperationResolvedMsg struct {
	Receipt    daemon.InputReceipt
	Err        error
	Handle     *daemon.OperationHandle
	SessionID  string
	Generation int64
}

type ChatTurnSentMsg struct {
	Err             error
	Handle          *daemon.OperationHandle
	OperationID     string
	SessionID       string
	Prompt          string
	Images          []daemon.ImageAttachment
	Pastes          []string
	Generation      int64
	AcceptanceOrder int64
	Continue        bool
	OK              bool
	Queued          bool
}

type ChatInterruptMsg struct {
	Err         error
	SessionID   string
	Cancelled   []PendingUserTurn // queued inputs the daemon cancelled with the run
	Generation  int64
	Interrupted bool
}

// ChatOpenFolderPickerMsg asks for the folder picker; Retry is the turn a
// missing workspace refused.
type ChatOpenFolderPickerMsg struct{ Retry *folder.Retry }

type ChatOperationPollMsg struct {
	Handle     *daemon.OperationHandle
	SessionID  string
	Generation int64
}

type ChatOpenAgentsMsg struct{}

// The editor and future screens must follow Bubble Tea's width mode.
func (m *ChatModel) recognizeGraphemes(msg tea.ModeReportMsg) bool {
	if msg.Mode != ansi.ModeUnicodeCore {
		return false
	}
	switch msg.Value {
	case ansi.ModeReset, ansi.ModeSet, ansi.ModePermanentlySet:
		m.graphemes = true
		return true
	case ansi.ModeNotRecognized, ansi.ModePermanentlyReset:
		return false
	}
	return false
}

// restoreComposer prefers the draft the person was writing to a returned input.
func (m *ChatModel) restoreComposer(draft, returned string) {
	if draft == "" {
		draft = returned
	}
	if draft != "" {
		m.TextArea.SetValue(draft)
	}
}

// attachWorkspace gives a new chat the resources and pending intent owned by
// the workspace that opened it.
func (m *ChatModel) attachWorkspace(conn *daemon.Connection, browser func(string), terms func(string) *daemon.Terms, prefs daemon.UIPreferences, notices Notices, graphemes bool, pending pendingSessionIntents) {
	m.artifactConn, m.openBrowser, m.termsFor = conn, browser, terms
	m.Flags.AssistantName, m.Flags.Thinking, m.Flags.Tools = prefs.AssistantName, prefs.Thinking, prefs.Tools
	m.CommandMenu.SetChoiceNotes("/live-output", liveOutputNotes(prefs.LiveOutput))
	m.Notices, m.graphemes = slices.Clone(notices), graphemes
	m.pendingUsers = slices.Clone(pending.users)
	m.pendingContinuations = maps.Clone(pending.continuations)
	if !daemon.StatsSupported(conn) {
		m.CommandMenu.Hide("/stats", "/wrapped")
	}
}

func (m *ChatModel) savedIntents() (pendingSessionIntents, bool) {
	if len(m.pendingUsers) == 0 && len(m.pendingContinuations) == 0 {
		return pendingSessionIntents{}, false
	}
	return pendingSessionIntents{users: slices.Clone(m.pendingUsers), continuations: maps.Clone(m.pendingContinuations)}, true
}

// applySessionModel keeps the visible chat in step with the daemon's session.
func (m *ChatModel) applySessionModel(session daemon.Session, windowChanged bool) {
	m.Model, m.Effort, m.Tier, m.Provider, m.Fast, m.CyberAccess = session.Model, session.Effort, session.Tier, session.Provider, session.Fast, session.CyberAccess
	m.Pending = session.Pending
	if windowChanged {
		if session.ContextWindow == nil {
			m.window, m.windowModel = nil, nil
		} else {
			tokens := int(*session.ContextWindow)
			m.window, m.windowModel = &tokens, &session.Model
		}
	}
}

func (m *ChatModel) applyModelSelection(selection *daemon.ModelSelection) {
	m.Model, m.Provider, m.Effort, m.Tier, m.CyberAccess = selection.Model, selection.Provider, selection.Effort, selection.Tier, selection.CyberAccess
}

func (m *ChatModel) applyContextWindow(window *int64, model string) {
	if window == nil {
		m.window, m.windowModel = nil, nil
		return
	}
	tokens := int(*window)
	m.window = &tokens
	if model != "" {
		m.windowModel = &model
	}
}

type tierChoice struct{ Value, Label, Note string }

func (m *ChatModel) openCommandTier(result *daemon.TierResult) {
	defaultLabel := result.Default
	for _, tier := range result.Available {
		if tier.ID == result.Default {
			defaultLabel = tier.Label
		}
	}
	note := "provider default"
	if defaultLabel != "" {
		note += ": " + defaultLabel
	}
	m.tierOptions = []tierChoice{{Value: "default", Label: "default", Note: note}}
	for _, tier := range result.Available {
		m.tierOptions = append(m.tierOptions, tierChoice{Value: tier.ID, Label: tier.Label, Note: chrome.Text(tier.Detail)})
	}
	chosen := result.Session
	if m.Pending != nil && m.Pending.Tier != nil {
		chosen = daemon.PendingValue(*m.Pending.Tier)
	}
	if chosen == "" {
		chosen = "default"
	}
	m.tierSelected = -1
	for i, option := range m.tierOptions {
		if option.Value == chosen {
			m.tierSelected = i
		}
	}
	if m.tierSelected < 0 {
		m.tierOptions = append(m.tierOptions, tierChoice{Value: result.Session, Label: result.Session, Note: "Unsupported"})
		m.tierSelected = len(m.tierOptions) - 1
	}
	m.TextArea.Reset()
	m.syncLayout()
}

// openCommandEffort seeds the selector with defaults reported by /effort.
func (m *ChatModel) openCommandEffort(msg commandExecutedMsg, profiles config.Profiles) {
	m.effortDefault, m.effortDefaultSource, m.effortProfile = msg.DefaultEffort, msg.DefaultEffortSource, ""
	if profile := profiles.Providers[m.Provider].Effort; profile != nil {
		m.effortProfile = *profile
	}
	m.openEffortSelector(msg.Available)
}

func (m *ChatModel) applyMove(id string, moved *daemon.SessionMoved, pending *daemon.SessionMovePending) {
	if m.SessionID != id {
		return
	}
	m.moved, m.movePending = moved, pending
	m.syncLayout()
}

func (m *ChatModel) updateTransferStatus(question *transfer.Question) {
	m.moveStatus = question.HiddenStatus()
}

// updateWorkspaceInput leaves shared display preferences unchanged until the
// workspace saves them, while returning a patch for the requested changes.
func (m *ChatModel) updateWorkspaceInput(msg tea.Msg) (tea.Cmd, bool, *protocol.UISettingsPatch) {
	beforePending, before := len(m.pendingUsers), m.Flags
	next, cmd := m.Update(msg)
	*m = next
	submitted := len(m.pendingUsers) > beforePending
	if m.Flags.Thinking == before.Thinking && m.Flags.Tools == before.Tools {
		return cmd, submitted, nil
	}
	draft := m.Flags
	m.Flags = before
	patch := protocol.UISettingsPatch{}
	if draft.Thinking != before.Thinking {
		patch.Thinking = protocol.SetPatch(draft.Thinking)
	}
	if draft.Tools != before.Tools {
		patch.Tools = protocol.SetPatch(draft.Tools)
	}
	return cmd, submitted, &patch
}

func (m *ChatModel) applyDisplayPreferences(prefs daemon.UIPreferences, nameChanged bool) {
	if m.SessionID != "" && nameChanged {
		m.Flags.AssistantName = prefs.AssistantName
		m.rebuildSettledLines()
		m.refreshViewportContent()
	}
	m.Flags.Thinking, m.Flags.Tools = prefs.Thinking, prefs.Tools
	m.CommandMenu.SetChoiceNotes("/live-output", liveOutputNotes(prefs.LiveOutput))
}

// liveOutputNotes explain each /live-output choice; default names the mode
// the session would follow.
func liveOutputNotes(shared string) map[string]string {
	notes := map[string]string{"default": "follow the settings: " + cmp.Or(shared, daemon.DefaultLiveOutput)}
	for _, mode := range daemon.LiveOutputModes {
		notes[mode.Mode] = mode.Note
	}
	return notes
}

func (m *ChatModel) turnActive() bool {
	return m.Status.Running || m.isSending || m.pendingSendCount() > 0
}

// waitsFor is what the session needs from the person before it can go on, or
// "". A question asked while the turn goes on does not hold it up, and neither
// do suggested sessions.
func (m *ChatModel) waitsFor() tea.ProgramStatusKind {
	switch {
	case m.hostAuth != nil:
		return tea.ProgramStatusKindAuth
	case m.terms != nil || m.localPrompt.Pending():
		return tea.ProgramStatusKindPermission
	case m.questions.Asking() != "" && !m.turnActive():
		return tea.ProgramStatusKindQuestion
	}
	return ""
}

func (m *ChatModel) paneActivity() string {
	switch {
	case m.waitsFor() != "":
		return "blocked"
	case m.streamStopped || m.connecting():
		return "unknown"
	case m.turnActive() || m.backgroundJobCount() > 0:
		return "working"
	default:
		return "idle"
	}
}

// programStatus is what the session reports over OSC 7501, with the open
// question as its message.
func (m *ChatModel) programStatus() tea.ProgramStatus {
	status := tea.ProgramStatus{State: m.programState(), Kind: m.waitsFor()}
	if status.Kind == tea.ProgramStatusKindQuestion {
		status.Message = m.questions.Asking()
	}
	return status
}

// programState is the session's OSC 7501 state, "" while it is unknown. A
// background job alone is not work in progress: a server left running would
// hide that the reply is done.
func (m *ChatModel) programState() tea.ProgramState {
	switch {
	case m.waitsFor() != "":
		return tea.ProgramStateBlocked
	case m.streamStopped || m.connecting():
		return ""
	case m.turnActive():
		return tea.ProgramStateWorking
	case m.TurnFailed:
		return tea.ProgramStateError
	case m.unseen:
		return tea.ProgramStateDone
	default:
		return tea.ProgramStateIdle
	}
}

func (m *ChatModel) applyCommandCatalog(commands []daemon.SessionCommand, active bool) {
	m.CommandMenu.SetCatalog(commands)
	if active {
		m.syncLayout()
	}
}

func (m *ChatModel) refreshStatusAfterChange() tea.Cmd {
	m.statusRevision++
	return m.statusCmd()
}

func (m *ChatModel) applyCommandSessionChanges(msg commandExecutedMsg, model string) {
	if msg.EffortChanged {
		m.Effort, m.Pending = msg.Effort, msg.Pending
	}
	if msg.TierChanged {
		m.Tier, m.Pending = msg.Tier, msg.Pending
	}
	if msg.WindowChanged {
		m.applyContextWindow(msg.ContextWindow, model)
	}
}

// seedOpeningPreview shows a valid picker preview until the stream resets chat.
func (m *ChatModel) seedOpeningPreview(viewer *sessionlist.Viewer, session daemon.Session) {
	m.openingPreview = viewer.RecentForOpen(session)
}

// ChatAttachMsg asks to open the chat's moved session on the daemon it moved
// to, carrying what was typed so it can be sent there.
type ChatAttachMsg struct {
	SessionID string
	Draft     string
}

// ChatChecklistMsg asks to reopen the checklist of the chat's move waiting
// to be finished.
type ChatChecklistMsg struct{ SessionID string }

// answerMoved takes enter on a moved session: this daemon refuses its input,
// so enter opens it where it went instead, and a draft goes along. A slash
// command still runs here.
func (m *ChatModel) answerMoved(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	switch {
	case msg.String() != "enter" || strings.HasPrefix(m.TextArea.Value(), "/"):
		return nil, false
	case m.movedNote != "" && !m.movedFailed:
		return nil, true // already opening it
	}
	id, draft := m.SessionID, m.TextArea.Value()
	return func() tea.Msg { return ChatAttachMsg{SessionID: id, Draft: draft} }, true
}

// attaching shows an attach under way, or the one that failed, in the banner.
func (m *ChatModel) attaching(note string, failed bool) {
	m.movedNote, m.movedFailed = note, failed
	m.syncLayout()
}

// movedRows is the banner above a moved session's composer: where it went,
// the key that opens it there, and the last attach's failure. A session
// whose move waits in its checklist says so, and enter reopens it.
func (m *ChatModel) movedRows(width int) []string {
	var where, keys string
	switch {
	case m.moved != nil:
		where = "moved to " + chrome.SingleLine(m.moved.Host)
		if m.moved.Workspace != "" {
			where += " · " + chrome.SingleLine(m.moved.Workspace)
		}
		keys = chrome.KeyHints(chrome.Hint{Key: "enter", Does: "open it there"})
		if m.movedNote != "" && !m.movedFailed {
			keys = chrome.DefaultStyles.Faint.Render(chrome.SingleLine(m.movedNote))
		}
	case m.movePending != nil:
		where = "moving to " + chrome.SingleLine(m.movePending.Host) + " · checklist pending"
		keys = chrome.KeyHints(chrome.Hint{Key: "enter", Does: "open the checklist"})
	default:
		return nil
	}
	var rows []string
	if ansi.StringWidth(where)+3+ansi.StringWidth(keys) <= width {
		rows = []string{chrome.DefaultStyles.Muted.Render(where) + "   " + keys}
	} else {
		rows = []string{chrome.DefaultStyles.Muted.Render(ansi.Truncate(where, width, "…")), ansi.Truncate(keys, width, "…")}
	}
	if m.movedFailed {
		for line := range strings.SplitSeq(ansi.Wrap(transcript.PlainText(m.movedNote), width, " "), "\n") {
			rows = append(rows, chrome.DefaultStyles.Error.Render(line))
		}
	}
	return rows
}

// A terminal that reports focus tells the client whether anyone is looking at
// it: while it is unfocused the face stops animating, and coming back reads
// status at once, so the first frame drawn is current. A terminal that never
// reports focus never blurs.

// statusSafetyPoll is the one status read a healthy stream still gets. The
// daemon pushes the kernel's job facts and the sidebar's glances as they
// change, and the stream's own reset carries everything on attach, so this is
// only here for a daemon too old to push them; anything else would be a read
// that says what the last event already said.
const statusSafetyPoll = 60 * time.Second

// statusPollCmd schedules the next status read. Only the newest scheduled poll
// fires, so a status read started elsewhere never adds a second polling loop.
func (m *ChatModel) statusPollCmd() tea.Cmd {
	m.statusPoll++
	id, generation, poll := m.SessionID, m.Generation, m.statusPoll
	return tea.Tick(statusSafetyPoll, func(time.Time) tea.Msg { return ChatStatusPollMsg{SessionID: id, Generation: generation, Poll: poll} })
}

// focus follows the terminal's focus: losing it stops the face, and regaining
// it reads status at once and lets the face move again.
func (m *ChatModel) focus(focused bool) tea.Cmd {
	m.blurred = !focused
	if m.blurred {
		return nil
	}
	m.unseen = false
	return tea.Batch(m.startAnimation(), m.statusCmd(), m.startedCmd(), m.animateStarted())
}

type NoticeKind uint8

const (
	GeneralNotice NoticeKind = iota
	WorkspaceLinkNotice
)

type Notice struct {
	Kind    NoticeKind
	Message string
	Error   bool
}

type Notices []Notice

func (ns *Notices) Add(msg string, isErr bool) bool {
	return ns.add(Notice{Message: msg, Error: isErr})
}

func (ns *Notices) add(notice Notice) bool {
	if notice.Message == "" || slices.Contains(*ns, notice) {
		return false
	}
	*ns = append(*ns, notice)
	return true
}

func (ns *Notices) AddNotice(msg string) bool { return ns.Add(msg, false) }
func (ns *Notices) AddError(msg string) bool  { return ns.Add(msg, true) }
func (ns *Notices) Clear()                    { *ns = nil }

func (ns *Notices) HasError() bool {
	return slices.ContainsFunc(*ns, func(n Notice) bool { return n.Error })
}

// ChatQuestionsLoadedMsg delivers the session's open user-facing question sets.
type ChatQuestionsLoadedMsg struct {
	Sets       []daemon.QuestionSet
	Err        error
	SessionID  string
	Generation int64
	RequestGen int64
	ForceOpen  bool
}

// ChatQuestionsSettledMsg reports the outcome of answering or dismissing a set.
type ChatQuestionsSettledMsg struct {
	Err        error
	SessionID  string
	Generation int64
	// Decision is set when a suggested session was started or answered.
	Decision questions.Decision
}

// ChatModel integration commands

func (m *ChatModel) loadQuestionsCmd(forceOpen bool) tea.Cmd {
	return m.listQuestionsCmd(m.questions.BeginLoad(), forceOpen)
}

// listQuestionsCmd reads the open sets as request reqGen. Init sends request
// zero, which any later load supersedes.
func (m *ChatModel) listQuestionsCmd(reqGen int64, forceOpen bool) tea.Cmd {
	if m.client == nil {
		return nil
	}
	client, ctx, id, gen := m.client, m.streamCtx, m.SessionID, m.Generation
	return func() tea.Msg {
		sets, err := client.ListQuestions(ctx)
		return ChatQuestionsLoadedMsg{
			Sets:       sets,
			Err:        err,
			SessionID:  id,
			Generation: gen,
			RequestGen: reqGen,
			ForceOpen:  forceOpen,
		}
	}
}

// settleQuestionsCmd answers the active set, or dismisses it.
func (m *ChatModel) settleQuestionsCmd(dismiss bool) tea.Cmd {
	if m.client == nil {
		return nil
	}
	set := m.questions.BeginSubmission()
	if set == nil {
		return nil
	}
	payload := m.questions.BuildPayload(*set)
	setID, rev := set.ID, set.Revision
	client, ctx, id, gen := m.client, m.streamCtx, m.SessionID, m.Generation
	return func() tea.Msg {
		var err error
		if dismiss {
			_, err = client.DismissQuestions(ctx, setID, rev, "")
		} else {
			_, err = client.AnswerQuestions(ctx, setID, rev, payload)
		}
		return ChatQuestionsSettledMsg{Err: err, SessionID: id, Generation: gen}
	}
}

// decideSuggestionCmd starts the suggested session under the dock's cursor,
// declines it, or only sends the note about it.
func (m *ChatModel) decideSuggestionCmd(action questions.Action) tea.Cmd {
	if m.client == nil {
		return nil
	}
	decision, ok := m.questions.BeginDecision()
	if !ok {
		return nil
	}
	client, ctx, id, gen := m.client, m.streamCtx, m.SessionID, m.Generation
	return func() tea.Msg {
		var err error
		if action == questions.Start {
			_, err = client.StartSuggestion(ctx, decision.SetID, decision.Index, decision.Note)
		} else {
			_, err = client.ReplyToSuggestion(ctx, decision.SetID, decision.Index, decision.Note, action == questions.Decline)
		}
		return ChatQuestionsSettledMsg{Err: err, SessionID: id, Generation: gen, Decision: decision}
	}
}

func (m *ChatModel) promptContext() localprompt.Context {
	return localprompt.Context{
		SessionID: m.SessionID, Generation: m.Generation, Workspace: m.Workspace,
		Local: m.client != nil && m.client.LocalDaemon(),
	}
}

func (m *ChatModel) syncLocalPrompt(selected func(string) bool) tea.Cmd {
	pending := m.localPrompt.Pending()
	cmd := m.localPrompt.Sync(m.promptContext(), selected)
	if pending != m.localPrompt.Pending() {
		m.syncLayout()
	}
	return cmd
}

func (m *ChatModel) promptAnswered(msg localprompt.Result) tea.Cmd {
	status, err := m.localPrompt.Update(m.promptContext(), msg)
	if err != nil {
		m.Notices.Add(err.Error(), true)
	}
	if status != "" {
		m.CopyStatus = status
		m.copyStatusRevision++
		return m.clearCopyStatusCmd()
	}
	m.syncLayout()
	return nil
}

// btwState is the side question panel over the chat: the latest exchange for
// this session, whether the panel is open, and the work it started.
type btwState struct {
	exchange       *daemon.SideQuestion
	notice         string
	pending        *btwAdmission
	continueHandle *daemon.OperationHandle
	continueErr    string
	open           bool
	continuing     bool
	scroll         int
	maxScroll      int
}

type btwAdmission struct {
	id        string
	question  string
	observed  bool
	dismissed bool
}

type ChatSideQuestionAskedMsg struct {
	Err           error
	Result        daemon.SideQuestion
	QuestionID    string
	SessionID     string
	OriginalInput string
	Generation    int64
}

type ChatSideQuestionCancelMsg struct {
	Err        error
	Result     daemon.SideQuestion
	SessionID  string
	Generation int64
}

// ChatSideQuestionContinuedMsg reports a failed Continue. A successful one
// arrives as ChatSideQuestionOpenMsg, which the app opens.
type ChatSideQuestionContinuedMsg struct {
	Err        error
	SessionID  string
	QuestionID string
	Generation int64
}

type ChatSideQuestionOpenMsg struct {
	Session    daemon.Session
	SessionID  string
	Generation int64
}

// BtwOpen reports whether the side question panel is open.
func (m *ChatModel) BtwOpen() bool { return m.btw.open }

func parseBtwInput(input string) (string, bool) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "/btw" {
		return "", true
	}
	if question, ok := strings.CutPrefix(trimmed, "/btw "); ok {
		return strings.TrimSpace(question), true
	}
	if question, ok := strings.CutPrefix(trimmed, "/btw\t"); ok {
		return strings.TrimSpace(question), true
	}
	return "", false
}

// startSideQuestion runs /btw. It never becomes a prompt: an unsupported
// daemon, an empty question and an admission failure all stay in the panel
// or the composer.
func (m *ChatModel) startSideQuestion(question, original string, cmds *[]tea.Cmd) {
	if question == "" {
		if m.btw.pending != nil {
			m.btw.pending.dismissed = false
		}
		m.btw.open = true
		m.btw.scroll = 0
		if m.btw.exchange == nil && m.btw.pending == nil {
			m.btw.notice = "No side question yet. Type /btw followed by a question to ask one."
		}
		return
	}
	if !m.client.SideQuestionsSupported() {
		m.TextArea.SetValue(original)
		m.syncLayout()
		m.btw.open = true
		m.btw.notice = "This daemon is too old for side questions. Update the daemon, then ask again."
		return
	}
	if m.btw.pending != nil {
		m.TextArea.SetValue(original)
		m.syncLayout()
		m.AddError("A side question is still being sent.")
		return
	}
	id, err := daemon.NewID()
	if err != nil {
		m.TextArea.SetValue(original)
		m.syncLayout()
		m.AddError(err.Error())
		return
	}
	m.ClearNotices()
	m.btw.open = true
	m.btw.notice = ""
	m.btw.pending = &btwAdmission{id: id, question: question}
	m.btw.scroll = 0
	*cmds = append(*cmds, m.btwAskCmd(id, question, original))
}

func (m *ChatModel) btwAskCmd(id, question, original string) tea.Cmd {
	session, generation, client := m.SessionID, m.Generation, m.client
	return func() tea.Msg {
		result, err := client.AskSideQuestion(context.Background(), id, question)
		return ChatSideQuestionAskedMsg{Err: err, Result: result, QuestionID: id, SessionID: session, OriginalInput: original, Generation: generation}
	}
}

func (m *ChatModel) btwCancelCmd(id string) tea.Cmd {
	session, generation, client := m.SessionID, m.Generation, m.client
	return func() tea.Msg {
		result, err := client.CancelSideQuestion(context.Background(), id)
		return ChatSideQuestionCancelMsg{Err: err, Result: result, SessionID: session, Generation: generation}
	}
}

func (m *ChatModel) setSideQuestion(question daemon.SideQuestion) {
	if m.btw.exchange == nil || m.btw.exchange.ID != question.ID {
		m.btw.scroll = 0
		m.btw.continueHandle, m.btw.continueErr, m.btw.continuing = nil, "", false
	}
	if m.btw.pending != nil {
		m.btw.pending.observed = true
	}
	m.btw.exchange = &question
	m.btw.notice = ""
}

func (m *ChatModel) resetSideQuestion(question *daemon.SideQuestion) {
	if question == nil {
		m.btw.pending = nil
		m.btw.exchange = nil
		m.btw.scroll, m.btw.continueHandle, m.btw.continueErr, m.btw.continuing = 0, nil, "", false
		return
	}
	m.setSideQuestion(*question)
}

// dismissBtw closes the panel. A running question is cancelled; the exchange
// itself stays for /btw to reopen.
func (m *ChatModel) dismissBtw() tea.Cmd {
	m.btw.open = false
	if m.btw.pending != nil {
		m.btw.pending.dismissed = true
	}
	if m.btw.exchange != nil && m.btw.exchange.Status == "running" {
		return m.btwCancelCmd(m.btw.exchange.ID)
	}
	return nil
}

func (m *ChatModel) btwContinueCmd() tea.Cmd {
	exchange := m.btw.exchange
	if exchange == nil || exchange.Status != "answered" || m.btw.continuing {
		return nil
	}
	session, generation, client := m.SessionID, m.Generation, m.client
	questionID := exchange.ID
	target := exchange.ContinuationSessionID
	if target == nil && m.btw.continueHandle == nil {
		handle, err := daemon.NewCreation(daemon.CreateSessionRequest{Kind: "side_question", SourceSessionID: session, SideQuestionID: questionID})
		if err != nil {
			m.btw.continueErr = err.Error()
			return nil
		}
		m.btw.continueHandle = handle
	}
	handle := m.btw.continueHandle
	m.btw.continuing = true
	m.btw.continueErr = ""
	return func() tea.Msg {
		var opened daemon.Session
		var err error
		if target != nil {
			opened, err = client.OpenSideQuestionContinuation(context.Background(), *target)
		} else {
			opened, err = client.ContinueSideQuestion(context.Background(), handle)
		}
		if err != nil {
			return ChatSideQuestionContinuedMsg{Err: err, SessionID: session, QuestionID: questionID, Generation: generation}
		}
		return ChatSideQuestionOpenMsg{Session: opened, SessionID: session, Generation: generation}
	}
}

// btwKey owns every key while the panel is open. Esc closes it here, so it
// never reaches the turn interrupt behind the panel.
func (m *ChatModel) btwKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc", "ctrl+c":
		return m.dismissBtw()
	case "enter":
		if cmd := m.btwContinueCmd(); cmd != nil {
			return cmd
		}
		return nil
	case "up", "ctrl+p":
		m.btw.scroll = max(0, m.btw.scroll-1)
	case "down", "ctrl+n":
		m.btw.scroll = min(m.btw.maxScroll, m.btw.scroll+1)
	case "pgup":
		m.btw.scroll = max(0, m.btw.scroll-10)
	case "pgdown":
		m.btw.scroll = min(m.btw.maxScroll, m.btw.scroll+10)
	}
	return nil
}

func (m *ChatModel) handleBtwResult(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case ChatSideQuestionAskedMsg:
		return m.handleSideQuestionAsked(msg), true
	case ChatSideQuestionCancelMsg:
		if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
			return nil, true
		}
		if msg.Err != nil {
			m.AddError(msg.Err.Error())
		} else if m.btw.exchange != nil && m.btw.exchange.ID == msg.Result.ID {
			m.setSideQuestion(msg.Result)
		}
		return nil, true
	case ChatSideQuestionContinuedMsg:
		return m.handleSideQuestionContinued(msg), true
	}
	return nil, false
}

func (m *ChatModel) handleSideQuestionAsked(msg ChatSideQuestionAskedMsg) tea.Cmd {
	if !m.isCurrentSession(msg.SessionID, msg.Generation) {
		return nil
	}
	if m.btw.pending == nil || msg.QuestionID != m.btw.pending.id {
		return nil
	}
	observed, dismissed := m.btw.pending.observed, m.btw.pending.dismissed
	m.btw.pending = nil
	if observed {
		return m.handleObservedSideQuestion(msg, dismissed)
	}
	if msg.Err != nil {
		m.btw.open = false
		m.TextArea.SetValue(msg.OriginalInput)
		m.syncLayout()
		m.AddError(msg.Err.Error())
		return nil
	}
	m.setSideQuestion(msg.Result)
	m.btw.open = !dismissed
	if dismissed && msg.Result.Status == "running" {
		return m.btwCancelCmd(msg.QuestionID)
	}
	return nil
}

func (m *ChatModel) handleObservedSideQuestion(msg ChatSideQuestionAskedMsg, dismissed bool) tea.Cmd {
	if msg.Err != nil && m.btw.exchange != nil && m.btw.exchange.ID != msg.QuestionID {
		m.AddError(msg.Err.Error())
	}
	if dismissed && m.btw.exchange != nil && m.btw.exchange.ID == msg.QuestionID && m.btw.exchange.Status == "running" {
		return m.btwCancelCmd(msg.QuestionID)
	}
	return nil
}

func (m *ChatModel) handleSideQuestionContinued(msg ChatSideQuestionContinuedMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
		return nil
	}
	m.btw.continuing = false
	if msg.Err == nil {
		return nil
	}
	var apiErr *daemon.APIError
	if errors.As(msg.Err, &apiErr) && apiErr.Code == "side_question_continued" && m.btw.exchange != nil && m.btw.exchange.ID == msg.QuestionID && m.btw.exchange.ContinuationSessionID != nil && *m.btw.exchange.ContinuationSessionID != "" {
		// The stream named the session the other Continue created.
		return m.btwContinueCmd()
	}
	m.btw.continueErr = msg.Err.Error()
	return nil
}

// btwPanelView draws the panel box for overlay, at most two fifths of the
// terminal height. The answer scrolls inside it; the question and the hint
// line stay put.
func (m *ChatModel) btwPanelView(width, height int) []string {
	outer := widgets.DialogWidth(width)
	if width >= 96 {
		outer = min(84, width-4)
	}
	inner := max(10, outer-6)
	maxRows := max(7, height*2/5)

	question, status, answer := m.btwPanelContent(inner)
	head := m.btwPanelHeader(question, status, inner)
	hint := ansi.Strip(chrome.KeyHints(m.btwPanelHints(len(answer) > 0)...))

	// head, a blank row and the hint stay; the answer gets what is left.
	visible := max(1, maxRows-2-len(head)-2)
	m.btw.maxScroll = max(0, len(answer)-visible)
	m.btw.scroll = max(0, min(m.btw.scroll, m.btw.maxScroll))
	body := slices.Clone(head)
	if len(answer) > 0 {
		body = append(body, "")
		body = append(body, answer[m.btw.scroll:min(len(answer), m.btw.scroll+visible)]...)
	}
	body = append(body, "")
	body = append(body, strings.Repeat(" ", max(0, inner-ansi.StringWidth(hint)))+chrome.DefaultStyles.Faint.Render(hint))
	return widgets.DialogFrame("/btw", body, outer)
}

func (m *ChatModel) btwPanelContent(inner int) (question, status string, answer []string) {
	switch {
	case m.btw.pending != nil && !m.btw.pending.observed:
		return m.btw.pending.question, "asking…", nil
	case m.btw.exchange != nil:
		exchange := m.btw.exchange
		switch exchange.Status {
		case "running":
			return exchange.Question, "asking…", nil
		case "failed":
			return exchange.Question, btwText(exchange.Error), nil
		case "cancelled":
			return exchange.Question, "cancelled", nil
		case "answered":
			rendered := strings.Trim(transcript.RenderMarkdownAnsi(btwText(exchange.Answer), inner), "\n")
			return exchange.Question, "", strings.Split(rendered, "\n")
		}
		return exchange.Question, "", nil
	case m.btw.notice != "":
		return m.btw.notice, "", nil
	default:
		return "No side question yet.", "", nil
	}
}

func (m *ChatModel) btwPanelHeader(question, status string, inner int) []string {
	var head []string
	for line := range strings.SplitSeq(ansi.Wrap(transcript.PlainText(question), inner, " "), "\n") {
		head = append(head, line)
	}
	if status != "" && (m.btw.exchange == nil || m.btw.exchange.Status != "answered") {
		style := chrome.DefaultStyles.Faint.Render
		if m.btw.exchange != nil && m.btw.exchange.Status == "failed" {
			style = chrome.DefaultStyles.Error.Render
		}
		for line := range strings.SplitSeq(ansi.Wrap(transcript.PlainText(status), inner, " "), "\n") {
			head = append(head, style(line))
		}
	}
	if m.btw.continueErr != "" {
		for line := range strings.SplitSeq(ansi.Wrap(transcript.PlainText(m.btw.continueErr), inner, " "), "\n") {
			head = append(head, chrome.DefaultStyles.Error.Render(line))
		}
	}
	return head
}

func (m *ChatModel) btwPanelHints(hasAnswer bool) []chrome.Hint {
	var hints []chrome.Hint
	if m.btw.exchange != nil && m.btw.exchange.Status == "answered" {
		switch {
		case m.btw.continuing:
			hints = append(hints, chrome.Hint{Does: "opening…"})
		case m.btw.exchange.ContinuationSessionID != nil && *m.btw.exchange.ContinuationSessionID != "":
			hints = append(hints, chrome.Hint{Key: "enter", Does: "open continued session"})
		default:
			hints = append(hints, chrome.Hint{Key: "enter", Does: "continue in new session"})
		}
	}
	if hasAnswer {
		hints = append(hints, chrome.Hint{Key: chrome.VerticalKeys, Does: "scroll"})
	}
	return append(hints, chrome.Hint{Key: "esc", Does: "close"})
}

func btwText(pointer *string) string {
	if pointer == nil {
		return ""
	}
	return *pointer
}

// hostSignIn is the session's host needing a person to sign in over ssh
// before a waiting turn can start. ctrl+l opens the daemon's ControlMaster
// in this terminal when the daemon shares this machine, so ssh can ask for
// the passphrase or code here; then the host is probed again and the
// waiting turn starts on the daemon's next try.
type hostSignIn struct {
	host, controlPath, notice string
	here                      bool
}

// chatHostAuthMsg is the probe of a host a blocked turn may be waiting on.
type chatHostAuthMsg struct {
	SessionID  string
	Generation int64
	Status     daemon.HostStatus
}

type chatSignedInMsg struct {
	SessionID string
	Err       error
}

// hostAuthCmd asks the host of a remote session whose waiting turn is
// blocked whether it needs a sign-in: the daemon's reason is ssh's words,
// and the probe carries the control path the sign-in opens.
func (m *ChatModel) hostAuthCmd(blocked string) tea.Cmd {
	host, _ := daemon.SplitLocation(m.Workspace)
	if host == "" || blocked == "" || m.hostAuth != nil {
		return nil
	}
	client, ctx, id, generation := m.client, m.streamCtx, m.SessionID, m.Generation
	return func() tea.Msg {
		status, err := client.WarmHost(ctx, host)
		if err != nil || status.State != "needs_auth" {
			return nil
		}
		return chatHostAuthMsg{SessionID: id, Generation: generation, Status: status}
	}
}

// offerSignIn says how to sign in: here when the daemon shares this machine
// (its master socket is ours to open), otherwise on the daemon's machine.
func (m *ChatModel) offerSignIn(msg chatHostAuthMsg) {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation || m.hostAuth != nil {
		return
	}
	host := msg.Status.Host
	auth := &hostSignIn{host: host, controlPath: msg.Status.ControlPath, here: m.client.LocalDaemon()}
	auth.notice = "Run `ssh " + host + "` on the machine running the Albedo daemon. The waiting turn starts when the daemon next connects successfully."
	if auth.here {
		auth.notice = "Press ctrl+l to sign in to " + cmp.Or(m.Host, host) + " here; the waiting message goes after."
	}
	m.hostAuth = auth
	m.AddError(auth.notice)
}

// signInCmd runs `ssh -M -fN` on the daemon's control path: ssh prompts in
// the terminal, forks the master into the background once signed in, and the
// daemon's BatchMode connections ride it from then on.
func (m *ChatModel) signInCmd() tea.Cmd {
	auth, client, id := m.hostAuth, m.client, m.SessionID
	return tea.ExecProcess(folder.SignInCommand(auth.host, auth.controlPath), func(err error) tea.Msg {
		if err == nil {
			var status daemon.HostStatus
			status, err = client.WarmHost(context.Background(), auth.host)
			if err == nil && status.State != "ready" {
				err = errors.New(cmp.Or(status.Detail, status.State))
			}
		}
		return chatSignedInMsg{SessionID: id, Err: err}
	})
}

func (m *ChatModel) signedIn(msg chatSignedInMsg) {
	auth := m.hostAuth
	if msg.SessionID != m.SessionID || auth == nil {
		return
	}
	if msg.Err != nil {
		m.AddError("Signing in to " + auth.host + " failed: " + msg.Err.Error())
		return
	}
	m.dropSignIn()
}

// dropSignIn forgets the offer once nothing waits on it: signed in, or the
// turn it was for started or went away.
func (m *ChatModel) dropSignIn() {
	if auth := m.hostAuth; auth != nil {
		m.hostAuth = nil
		m.Notices = slices.DeleteFunc(m.Notices, func(n Notice) bool { return n.Message == auth.notice })
		m.syncViewportHeight()
	}
}
