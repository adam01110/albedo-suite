package tui

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"albedo/cli/internal/daemon"

	"albedo/cli/internal/tui/chrome"
	"albedo/cli/internal/tui/localprompt"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type ActiveStreamKind string

const (
	StreamKindNone     ActiveStreamKind = ""
	StreamKindText     ActiveStreamKind = "text"
	StreamKindThinking ActiveStreamKind = "thinking"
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
	MaxLiveStreamBytes   = 64 * 1024
	MaxPendingUsers      = 10
	MaxSettledLines      = 1000
	MaxSettledLinesBytes = 256 * 1024
	// readingSlack multiplies the caps while you are scrolled up, so output
	// arriving as you read does not shrink the transcript above you.
	readingSlack = 8
	// olderPageRows is how many transcript rows a reset replays and each
	// older page adds; the daemon widens both back to a turn's start.
	olderPageRows = 120
	fnvOffset64   = 14695981039346656037
	fnvPrime64    = 1099511628211
)

func fnv1a(h uint64, s string) uint64 {
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

var (
	sgrCode        = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	phaseResting   = daemon.PhaseResting
	phaseReasoning = daemon.PhaseReasoning
	phaseTool      = daemon.PhaseTool
)

// burstRowsKey is what the cached live burst rows were rendered for: which
// entries end the transcript (count and evictions, since an eviction swaps the
// head without changing the count), how wide they render, where paths are
// named from, and which of them group at all.
type burstRowsKey struct {
	workspace string
	flags     DisplayFlags
	entries   int
	evicted   int
	epoch     int
	width     int
}

// liveRowsKey is what the cached rows of the reply streaming in were
// rendered for: the same transcript end as a burst, and the reply itself.
type liveRowsKey struct {
	text         string
	kind         EntryKind
	burstRowsKey burstRowsKey
}

// liveFrame is the shortest wait between two renderings of a growing reply.
const liveFrame = 120 * time.Millisecond

type ChatModel struct {
	openingPreview    []HistoryEntry
	transcript        transcriptState
	Renderer          TranscriptRenderer
	liveDrawn         time.Time
	streamCtx         context.Context
	Usage             *daemon.Usage
	progressByCallID  map[string]*daemon.ToolProgress
	eventChan         chan streamDelivery
	activityEnded     bool
	activityRemainder PageRow
	// activityTools counts tool calls in loaded history and live work.
	activityTools int
	// sessionTools is the daemon's whole-session tool count, which history
	// outside the loaded pages cannot change; nil falls back to activityTools.
	sessionTools *int
	// window is the context window of windowModel, read once per model so
	// the footer can say how full the context is.
	window             *int
	client             *daemon.ChatClient
	shellIDsByCommand  map[string]string
	shellOutputLoading map[string]bool
	artifactConn       *daemon.Connection
	openBrowser        func(string)
	// termsFor is the terms warning a message on a profile still owes, if
	// any; terms holds termsHeld back until it is answered.
	termsFor           func(profile string) *daemon.Terms
	terms              *termsBox
	History            *BoundedHistory
	toolImageSelection *toolImageSelection
	// Selection coordinates use frameLines, the whole transcript as last
	// drawn, so a selection can extend beyond the viewport.
	dragAnchor   *Point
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
	settled map[settledKey]settledBlock
	// editing is the queued message the composer is editing, held meanwhile.
	editing              *queuedEdit
	pendingContinuations map[string]pendingOperation
	// frame caches the pieces of the last frame; see frameCache in chat_view.go.
	frame       *frameCache
	hostAuth    *hostSignIn
	liveRowsKey liveRowsKey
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
	Flags             DisplayFlags
	CommandMenu       CommandMenuModel
	Status            daemon.AgentStatus
	btw               btwState
	questions         questionDock
	terminalClipboard terminalClipboardRead
	Viewport          pane
	TextArea          textarea.Model
	backspace         heldBackspace
	burstRowsKey      burstRowsKey
	dragHead          Point
	liveInterval      time.Duration
	// layoutSidebar is the sidebar width the last layout reserved.
	layoutSidebar      int
	vim                vimState
	effortSelected     int
	Generation         int64
	copyStatusRevision uint64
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
	scrollOffset        int
	scrollLimit         int
	dragDir             int
	dragGen             int
	// olderBefore is the first transcript row carried by the reset or last older page.
	olderBefore int64
	// settledOffset counts notice rows above the settled transcript.
	settledOffset   int
	streamStopped   bool
	shellSubmitting bool
	Fast            bool
	liveDue         bool
	// queueHold is set while a hold on a queued message is in flight, so a
	// second Up does not hold the same message twice.
	queueHold        bool
	dragCtrl         bool
	composerDragging bool
	Follow           bool
	TurnFailed       bool
	Stopping         bool
	Stopped          bool
	animationActive  bool
	// blurred is set while the terminal reports it is unfocused, where a face
	// nobody sees is not worth a frame.
	blurred bool
	// notifyMode, notifyTitle and notifyPending drive turn notifications; see
	// chat_notify.go. notifyTitle names the session when one is sent.
	notifyMode    notifyMode
	notifyTitle   func() string
	notifyPending string
	// rebuilding defers trimming until a re-render has placed the reading position.
	rebuilding bool
	// olderMore reports whether transcript rows precede olderBefore.
	olderMore bool
	// loadingOlder prevents overlapping history fetches.
	loadingOlder      bool
	isSending         bool
	interruptDeferred bool
	interruptPending  bool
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

	bh := NewBoundedHistory(500, 2*1024*1024)

	ctx, cancel := context.WithCancel(context.Background())
	gen := time.Now().UnixNano()

	m := ChatModel{
		SessionID:    session.ID,
		Generation:   gen,
		AgentName:    cmp.Or(session.AssistantName, "albedo"),
		Workspace:    session.Workspace,
		Host:         sessionHost(*session),
		Model:        session.Model,
		CyberAccess:  session.CyberAccess,
		Effort:       session.Effort,
		Fast:         session.Fast,
		Provider:     session.Provider,
		Glances:      session.Glances,
		moved:        session.Moved,
		movePending:  session.MovePending,
		client:       client,
		notifyMode:   turnNotifyMode(),
		History:      bh,
		Renderer:     TranscriptRenderer{Workspace: session.Workspace, highlights: &highlightCache{}},
		Viewport:     vp,
		TextArea:     ta,
		vim:          vimState{normal: true},
		CommandMenu:  NewCommandMenuModel(),
		Flags:        DisplayFlags{Diffs: true},
		Follow:       true,
		transcript:   newTranscriptState(),
		btw:          btwState{exchange: session.SideQuestion},
		streamCtx:    ctx,
		streamCancel: cancel,
		eventChan:    make(chan streamDelivery, 16),
	}

	return m
}

func (m *ChatModel) Close() {
	m.terminalClipboard = terminalClipboardRead{}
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
	if msg.RequestGen < m.questions.reqGen || msg.Err != nil {
		return
	}
	m.questions.applySets(msg.Sets, strings.TrimSpace(m.TextArea.Value()) != "", msg.ForceOpen)
	m.syncLayout()
}

func (m *ChatModel) handleQuestionsSettledMsg(msg ChatQuestionsSettledMsg) tea.Cmd {
	if msg.SessionID != m.SessionID || msg.Generation != m.Generation {
		return nil
	}
	m.questions.submitting = false
	if msg.Err != nil {
		m.questions.errMsg = msg.Err.Error()
	}
	m.syncLayout()
	// Re-read after a refused answer too: the set may have settled elsewhere.
	return m.loadQuestionsCmd(false)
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
		m.transcript.activeKind != StreamKindNone ||
		m.transcript.turn != nil && m.transcript.turn.begun()
}

func (m *ChatModel) settleIdleStatus() {
	m.settleActiveStream()
	m.observeActivity(daemon.StreamEvent{Type: daemon.EventTurnCompleted})
	m.clearAction()
	if m.transcript.turn != nil && m.transcript.turn.begun() {
		ends := m.transcript.closeTurn(false)
		for _, entry := range ends {
			m.appendSettledEntry(entry)
		}
		m.queueTurnNotification(ends)
	}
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
	before, entries := m.transcript, m.History.Len()
	refreshShellID := m.shellIDToRefresh(msg.Event)
	m.handleStreamEvent(msg.Event)
	var shellRefresh tea.Cmd
	if refreshShellID != "" {
		shellRefresh = m.shellOutputCmd(refreshShellID)
	}
	var draw tea.Cmd
	if m.onlyGrew(before, entries) && time.Since(m.liveDrawn) < m.liveInterval {
		draw = m.drawLiveLater()
	} else {
		m.refreshViewportContent()
	}

	var fade, window tea.Cmd
	if msg.Event.Type == daemon.EventUsage {
		fade, window = m.cacheFadeCmd(), m.windowCmd()
	}
	reconcile := m.streamReconcileCmds(msg.Event)
	reconcile = append(reconcile, m.waitForNextEvent(), m.startAnimation(), window, fade, draw, shellRefresh, m.takeTurnNotification())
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
	if entry.ShellOutputLoaded && m.Renderer.Open[entryKey(entry)] && evt.ShellCommand.OutputBytes > int64(len(entry.ShellExpandedOutput)) {
		return entry.ID
	}
	return ""
}

func (m *ChatModel) streamReconcileCmds(evt daemon.StreamEvent) []tea.Cmd {
	var reconcile []tea.Cmd
	// An answer given somewhere this client hears no notice from, such as a
	// Discord card, still arrives as the person's message.
	if evt.Type == daemon.EventUser && !evt.Replayed && m.questions.hasOpen() {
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
			m.observeActivity(daemon.StreamEvent{Type: daemon.EventRetry})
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
	m.observeActivity(daemon.StreamEvent{Type: daemon.EventRetry})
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
