package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"albedo/cli/internal/daemon/protocol"
)

type DeletionResult struct {
	OK         bool
	Deleted    int
	Remaining  int
	State      string
	DeletedIDs []string
	Truncated  bool
	Message    string
}
type PreviewItem struct {
	Type    string
	Preview string
}
type SessionPreview struct {
	Items   []PreviewItem
	Session *Session
}
type CreateSessionRequest struct {
	Kind, Workspace, Provider, Model, Effort, Name, SourceSessionID, CheckpointID, ParentID, Address, Task, CyberAccess string
	AssistantName                                                                                                       *string
	Prompts                                                                                                             *protocol.PromptSet
	SideQuestionID                                                                                                      string

	// ContextWindow is the tokens a new session compacts against; zero keeps the model's window.
	ContextWindow int64
}
type (
	ForkRequest struct{ Checkpoint string }
	Session     struct {
		ID               string                   `json:"id"`
		Title            string                   `json:"name"`
		AutomaticTitle   string                   `json:"-"`
		LastAssistantAt  *int64                   `json:"activity_at"` // Unix seconds, when observed.
		CreatedAt        *int64                   `json:"-"`           // Unix milliseconds.
		ActivityAt       *int64                   `json:"-"`           // Unix milliseconds: a turn's start or end.
		TranscriptCount  int                      `json:"-"`
		Workspace        string                   `json:"workspace"`
		Location         *Location                `json:"-"`
		Cursor           *Cursor                  `json:"-"`
		Model            string                   `json:"model"`
		AssistantName    string                   `json:"assistant_name,omitempty"`
		Prompts          *protocol.PromptMetadata `json:"prompts,omitempty"`
		CyberAccess      string                   `json:"cyber_access,omitempty"`
		Effort           string                   `json:"effort"`
		Fast             bool                     `json:"fast"`
		ContextWindow    *int64                   `json:"context_window,omitempty"`
		Protocol         string                   `json:"-"`
		Provider         string                   `json:"provider_profile"`
		ETag             string                   `json:"-"`
		FamilyRevision   string                   `json:"family_revision"`
		ParentID         *string                  `json:"parent_id"`
		RootID           string                   `json:"root_id"`
		Depth            int                      `json:"depth"`
		Closed           bool                     `json:"closed"`
		Pinned, Archived bool
		Opens            int
		Status           AgentStatus
		Glances          []PageGlance `json:"-"`
		// Moved is set once the session moved to another daemon; it then refuses
		// input here.
		Moved *SessionMoved `json:"-"`
		// MovePending is set while the session's move waits in checklist.
		MovePending *SessionMovePending `json:"-"`
		// SessionCostUSD is the daemon's estimate; nil when it cannot price the session.
		SessionCostUSD *float64 `json:"-"`
		// SessionToolCalls counts the whole session's tool results, history the
		// client never loaded included; nil when the daemon cannot say.
		SessionToolCalls *int `json:"-"`
		// SideQuestion is the session's latest side question exchange, if any.
		SideQuestion *SideQuestion `json:"-"`
		wire         protocol.Session
	}
)

type Location struct {
	Host  *string `json:"host"`
	User  *string `json:"user"`
	Path  string  `json:"path"`
	Label *string `json:"label"`
}

// HasPromptSource marks a catalog entry only when the active prompt snapshot
// retains the same source identity and revision.
func (s Session) HasPromptSource(persona Persona) bool {
	if s.Prompts == nil {
		return false
	}
	for _, source := range s.Prompts.Sources {
		if source.ID == nil || *source.ID != persona.ID || source.Revision == nil || *source.Revision != persona.Revision {
			continue
		}
		if value(source.Workspace) == persona.Workspace {
			return true
		}
	}
	return false
}

func SplitLocation(workspace string) (host, path string) {
	if workspace == "" || workspace[0] == '/' || workspace[0] == '~' {
		return "", workspace
	}
	i := strings.Index(workspace, ":/")
	if i <= 0 || strings.Contains(workspace[:i], "/") {
		return "", workspace
	}
	return workspace[:i], workspace[i+1:]
}

// ExtensionEnabled reads the effective selection in a full session snapshot.
// List rows do not carry that selection.
func (s Session) ExtensionEnabled(name string) bool {
	return s.wire.EffectiveSelection.Extensions[name]
}

// EditorMCPServers are the MCP servers an ACP session's editor supplied, with
// each HTTP server's origin and sign-in, as a full session snapshot reads
// them. List rows do not carry them.
func (s Session) EditorMCPServers() []protocol.ACPMCPServerState {
	if s.wire.Acp == nil {
		return nil
	}
	return s.wire.Acp.MCPServers
}

// LastUsage is what the provider reported for the session's latest call. It
// is nil for a session read from a list row, which carries no usage, and for
// one that has made no call.
func (s Session) LastUsage() *Usage {
	usage := usageValue(s.wire.Usage)
	if usage.PromptTokens == nil && usage.CompletionTokens == nil {
		return nil
	}
	return usage
}

func sessionValue(wire protocol.Session) Session {
	location := &Location{Host: wire.Location.Host, User: wire.Location.User, Path: wire.Location.Path, Label: wire.Location.Label}
	session := Session{ID: wire.ID, Title: wire.Name, AutomaticTitle: wire.AutomaticName, Cursor: wire.Cursor, LastAssistantAt: timestampSeconds(value(wire.ActivityAt)), CreatedAt: timestampMilliseconds(value(wire.CreatedAt)), ActivityAt: timestampMilliseconds(value(wire.ActivityAt)), TranscriptCount: int(wire.Preview.TranscriptCount), Workspace: wire.Workspace, Location: location, Model: value(wire.Model), AssistantName: value(wire.AssistantName), Prompts: wire.Prompts, CyberAccess: value(wire.CyberAccess), Effort: value(wire.Effort), Fast: wire.Fast, ContextWindow: wire.ContextWindow, Provider: value(wire.ProviderProfile), ETag: wire.ConfigurationEtag, FamilyRevision: wire.FamilyRevision, ParentID: wire.ParentID, RootID: wire.RootID, Depth: int(wire.Depth), Closed: wire.Closed, Pinned: wire.Preferences.Pinned, Archived: wire.Preferences.Archived, Opens: int(wire.Preferences.Opens), Status: capturedStatus(wire), wire: wire}
	session.Glances = glancesValue(wire.Glances)
	session.Moved = movedValue(wire.Moved)
	session.MovePending = movePendingValue(wire.MovePending)
	session.SessionCostUSD = wire.SessionCostUsd
	session.SessionToolCalls = intPointer(wire.SessionToolCalls)
	if wire.SideQuestion != nil {
		question := *wire.SideQuestion
		session.SideQuestion = &question
	}
	return session
}

// glancesValue is what a session and a pushed glances event both say, in the
// order the sidebar lists them.
func glancesValue(glances []protocol.Glance) []PageGlance {
	var values []PageGlance
	for _, glance := range glances {
		values = append(values, *glanceValue(glance))
	}
	slices.SortFunc(values, compareGlances)
	return values
}

func decodeSession(data []byte) (Session, error) {
	var wire protocol.Session
	if err := decodeRequired(data, &wire); err != nil {
		return Session{}, err
	}
	if err := validateSession(wire); err != nil {
		return Session{}, err
	}
	return sessionValue(wire), nil
}

func validateSession(wire protocol.Session) error {
	if wire.ID == "" || wire.RootID == "" || wire.Cursor == nil || !validGeneration(wire.Cursor.Generation) || wire.Cursor.Sequence < 0 || wire.ConfigurationEtag == "" || wire.History.Items == nil || wire.ActiveOutput == nil {
		return fieldError("session")
	}
	if err := validateActiveOutput(wire.ID, wire.ActiveOutput); err != nil {
		return err
	}
	if wire.SideQuestion != nil {
		if err := validSideQuestion(*wire.SideQuestion); err != nil {
			return err
		}
	}
	return validateSessionStatus(wire.Status)
}

func CreateSession(ctx context.Context, conn *Connection, request CreateSessionRequest) (Session, error) {
	handle, err := NewCreation(request)
	if err != nil {
		return Session{}, err
	}
	return CreateSessionOperation(ctx, conn, handle)
}

func CreateSessionOperation(ctx context.Context, conn *Connection, handle *OperationHandle) (Session, error) {
	return executeReceipt(ctx, conn, handle, []int{201}, func(body []byte, _ int) (Session, error) {
		result, err := decodeSession(body)
		if err == nil && result.ID != handle.ID() {
			return result, fieldError("session ID")
		}
		return result, err
	}, func(ctx context.Context) (Session, bool, error) {
		result, err := ResolveCreation(ctx, conn, handle)
		return result, err == nil, err
	})
}

func GetSession(ctx context.Context, conn *Connection, id string) (Session, error) {
	var result Session
	err := executeRead(ctx, conn, operation{Name: "read session", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetSessionRequest(base, id, &protocol.GetSessionParams{Tail: new(int64(0))})
	}, Policy: readRecovery}, func(data []byte) error {
		var err error
		result, err = decodeSession(data)
		if err == nil && result.ID != id {
			return fieldError("session ID")
		}
		return err
	})
	return result, err
}

type (
	SessionCondition     struct{ ETag, FamilyRevision string }
	SessionConfiguration struct {
		Value       protocol.SessionConfiguration
		ETag        string
		Application *protocol.ConfigurationApplication
	}
)

func GetSessionConfiguration(ctx context.Context, conn *Connection, id string) (SessionConfiguration, error) {
	var result SessionConfiguration
	err := executeRead(ctx, conn, operation{Name: "read session configuration", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetSessionConfigurationRequest(base, id)
	}, Validator: &result.ETag, Policy: readRecovery}, func(data []byte) error {
		if err := decodeRequired(data, &result.Value); err != nil {
			return err
		}
		if result.ETag == "" || result.Value.ID != id {
			return fieldError("configuration validator")
		}
		return nil
	})
	return result, err
}

func patchSession(ctx context.Context, conn *Connection, id, etag string, body any) (SessionConfiguration, error) {
	headers, err := observedHeaders(etag)
	if err != nil {
		return SessionConfiguration{}, err
	}
	return patchSessionWithHeaders(ctx, conn, id, headers, body)
}

func patchSessionWithHeaders(ctx context.Context, conn *Connection, id string, headers http.Header, body any) (SessionConfiguration, error) {
	var result SessionConfiguration
	err := executeMutation(ctx, conn, operation{Name: "edit session configuration", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewPatchSessionRequestWithBody(base, id, &protocol.PatchSessionParams{IfMatch: headers.Get("If-Match")}, "application/merge-patch+json", body)
	}, Headers: headers, Body: body, Policy: authRecovery}, []int{200}, func(data []byte, _ int) error {
		var change protocol.SessionConfigurationChange
		if err := decodeRequired(data, &change); err != nil {
			return err
		}
		if change.Resource.ETag == "" || change.Resource.Value.ID != id {
			return fieldError("configuration change")
		}
		result = SessionConfiguration{Value: change.Resource.Value, ETag: change.Resource.ETag, Application: &change.Application}

		return nil
	})
	return result, err
}

// DefaultLiveOutput is the live output mode while nothing chose one.
const DefaultLiveOutput = "capped"

// LiveOutputMode is one live output mode and what it does in a few words.
type LiveOutputMode struct{ Mode, Note string }

// LiveOutputModes are the live output modes in the order clients offer them.
var LiveOutputModes = []LiveOutputMode{
	{"stream", "every frame"},
	{"capped", "slow preview past 200 tok/s"},
	{"off", "replies arrive whole; tool progress stays live"},
}

// LiveOutputResult is a session's live output: Session is its own mode, empty
// while it follows Default, the shared settings' mode.
type LiveOutputResult struct {
	Session, Default, ETag string
}

// Message reads as "live output: off (this session)" or
// "live output: capped (default)".
func (r LiveOutputResult) Message() string {
	if r.Session != "" {
		return "live output: " + r.Session + " (this session)"
	}
	return "live output: " + r.Default + " (default)"
}

// ReadLiveOutput reports the session's live output, and the shared default
// when the session follows it.
func ReadLiveOutput(ctx context.Context, conn *Connection, session Session) (LiveOutputResult, error) {
	configuration, err := GetSessionConfiguration(ctx, conn, session.ID)
	if err != nil {
		return LiveOutputResult{}, err
	}
	return liveOutputResult(ctx, conn, configuration)
}

// SelectLiveOutput saves stream, capped or off as the session's live output,
// or with default clears it so the session follows the shared settings.
func SelectLiveOutput(ctx context.Context, conn *Connection, session Session, raw string) (LiveOutputResult, error) {
	choice := strings.ToLower(strings.TrimSpace(raw))
	var mode *string
	if choice != "default" {
		if !slices.ContainsFunc(LiveOutputModes, func(m LiveOutputMode) bool { return m.Mode == choice }) {
			return LiveOutputResult{}, errors.New("use /live-output [stream|capped|off|default]")
		}
		mode = &choice
	}
	etag := session.ETag
	if etag == "" {
		configuration, err := GetSessionConfiguration(ctx, conn, session.ID)
		if err != nil {
			return LiveOutputResult{}, err
		}
		etag = configuration.ETag
	}
	saved, err := patchSession(ctx, conn, session.ID, etag, protocol.SessionPatch{LiveOutput: nullablePatch(mode)})
	if err != nil {
		return LiveOutputResult{}, err
	}
	return liveOutputResult(ctx, conn, saved)
}

func liveOutputResult(ctx context.Context, conn *Connection, configuration SessionConfiguration) (LiveOutputResult, error) {
	result := LiveOutputResult{Session: value(configuration.Value.LiveOutput), ETag: configuration.ETag}
	if result.Session != "" {
		return result, nil
	}
	ui, err := GetUI(ctx, conn)
	result.Default = ui.LiveOutput
	return result, err
}

func RenameSession(ctx context.Context, conn *Connection, id, name, etag string) (SessionConfiguration, error) {
	return patchSession(ctx, conn, id, etag, protocol.SessionPatch{Name: protocol.SetNullablePatch(name)})
}

// SetContextWindow sets the tokens a session compacts against, or restores the
// model's window when tokens is nil. An empty etag reads the current one.
func SetContextWindow(ctx context.Context, conn *Connection, id, etag string, tokens *int64) (SessionConfiguration, error) {
	if etag == "" {
		configuration, err := GetSessionConfiguration(ctx, conn, id)
		if err != nil {
			return SessionConfiguration{}, err
		}
		etag = configuration.ETag
	}
	return patchSession(ctx, conn, id, etag, protocol.SessionPatch{ContextWindow: nullablePatch(tokens)})
}

func ForkSession(ctx context.Context, conn *Connection, id string, body ForkRequest) (Session, error) {
	return CreateSession(ctx, conn, CreateSessionRequest{Kind: "fork", SourceSessionID: id, CheckpointID: body.Checkpoint})
}

// RewindOutcome is what a rewind leaves for the caller: the archived copy of
// the whole conversation, the removed message's text when a person wrote it,
// and the summary that was added, if one was asked for.
type RewindOutcome struct {
	ArchiveSessionID string
	Input            string
	HasInput         bool
	Summary          string
}

// RewindSession cuts a session back to before the user message at checkpointID.
// A summary waits on a model call, so it gets a longer deadline.
func RewindSession(ctx context.Context, conn *Connection, sessionID, checkpointID string, summarize bool) (RewindOutcome, error) {
	body := protocol.RewindRequest{CheckpointID: checkpointID}
	if summarize {
		body.Summary = &struct {
			Instructions *string `json:"instructions,omitempty" nullable:"true"`
		}{}
	}
	var result RewindOutcome
	op := operation{Capability: "history_rewind", Name: "rewind session", BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewRewindSessionRequest(base, sessionID, body)
	}, Body: body, Policy: authRecovery}
	if summarize {
		op.Timeout = 5 * time.Minute
	}
	err := executeMutation(ctx, conn, op, []int{http.StatusOK}, func(data []byte, _ int) error {
		var wire protocol.RewindResult
		if err := decodeRequired(data, &wire); err != nil {
			return err
		}
		if wire.ArchiveSessionID == "" {
			return fieldError("archive_session_id")
		}
		result.ArchiveSessionID = wire.ArchiveSessionID
		if wire.Input != nil {
			result.Input, result.HasInput = *wire.Input, true
		}
		if wire.Summary != nil {
			result.Summary = *wire.Summary
		}
		return nil
	})
	return result, err
}

func DeleteSession(ctx context.Context, conn *Connection, id string, tree bool, condition SessionCondition) (DeletionResult, error) {
	headers, err := observedHeaders(condition.ETag)
	if err != nil {
		return DeletionResult{}, err
	}
	params := protocol.DeleteSessionParams{Scope: new("leaf"), IfMatch: condition.ETag}
	if tree {
		if condition.FamilyRevision == "" {
			return DeletionResult{}, errors.New("subtree deletion requires the observed family revision")
		}
		params.Scope = new("subtree")
		params.FamilyRevision = &condition.FamilyRevision
	}
	var result DeletionResult
	err = executeMutation(ctx, conn, operation{Name: "delete session", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewDeleteSessionRequest(base, id, &params)
	}, Headers: headers, Policy: authRecovery}, []int{200}, func(data []byte, _ int) error {
		var wire protocol.SessionDeletion
		if decodeErr := decodeRequired(data, &wire); decodeErr != nil {
			return decodeErr
		}
		if wire.DeletedCount < 0 || wire.RemainingCount < 0 || wire.State != "complete" && wire.State != "partial" || wire.State == "complete" && wire.RemainingCount != 0 {
			return fieldError("deletion counts")
		}
		result = DeletionResult{OK: wire.State == "complete", Deleted: int(wire.DeletedCount), Remaining: int(wire.RemainingCount), State: wire.State, DeletedIDs: wire.DeletedIDs, Truncated: wire.Truncated, Message: fmt.Sprintf("Deleted %d sessions; %d remain.", wire.DeletedCount, wire.RemainingCount)}
		for _, remaining := range wire.Remaining {
			result.Message += " " + remaining.ID + ": " + remaining.Reason.Detail
		}
		if wire.Truncated {
			result.Message += " Individual results are truncated; refresh the session list."
		}
		return nil
	})
	return result, err
}

func ListSessions(ctx context.Context, conn *Connection) ([]Session, error) {
	return listSessions(ctx, conn, protocol.ListSessionsParams{Children: new(false)})
}

func listSessions(ctx context.Context, conn *Connection, query protocol.ListSessionsParams) ([]Session, error) {
	result := []Session{}
	total, _ := ctx.Value(totalSink{}).(**TotalCost)
	query.Limit = new(int64(200))
	err := walkPages(func(next *string) (protocol.SessionPage, *string, error) {
		query.Next = next
		var page protocol.SessionPage
		pageErr := executeRead(ctx, conn, operation{Name: "list sessions", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
			return protocol.NewListSessionsRequest(base, &query)
		}, Policy: readRecovery}, func(data []byte) error { return decodeRequired(data, &page) })
		return page, page.Next, pageErr
	}, func(page protocol.SessionPage) error {
		if page.Items == nil {
			return fieldError("items")
		}
		if err := fillTotalCost(total, page); err != nil {
			return err
		}
		for _, row := range page.Items {
			if row.ID == "" || row.RootID == "" || row.Cursor != nil && (!validGeneration(row.Cursor.Generation) || row.Cursor.Sequence < 0) {
				return fieldError("session ID")
			}
			// Summaries intentionally contain no configuration validator.
			result = append(result, summaryValue(row))
		}
		return nil
	}, "repeated session page")
	if err != nil {
		return nil, err
	}
	return result, nil
}

func GetSessionPreview(ctx context.Context, conn *Connection, id string, limit int) (SessionPreview, error) {
	var wire protocol.Session
	err := executeRead(ctx, conn, operation{Name: "read session preview", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetSessionRequest(base, id, &protocol.GetSessionParams{Tail: new(int64(min(200, max(0, limit))))})
	}, Policy: readRecovery}, func(data []byte) error { session, err := decodeSession(data); wire = session.wire; return err })
	if err != nil {
		return SessionPreview{}, err
	}
	session := sessionValue(wire)
	items, err := previewItems(ctx, conn, id, wire.History.Items)
	return SessionPreview{Items: items, Session: &session}, err
}

func previewItems(ctx context.Context, conn *Connection, id string, entries []protocol.HistoryEntry) ([]PreviewItem, error) {
	// Long tool results arrive as references, read in full like the chat's.
	decoded, err := decodeHistoryEntries(entries)
	if err != nil {
		return nil, err
	}
	hydrated, err := hydrateHistory(ctx, conn, id, decoded)
	if err != nil {
		return nil, err
	}
	events, err := historyEvents(hydrated)
	if err != nil {
		return nil, err
	}
	items := []PreviewItem{}
	for _, event := range events {
		text := event.Text
		if event.Type == EventTool {
			text = event.ToolName + ": " + event.ToolResult
		}
		items = append(items, PreviewItem{Type: string(event.Type), Preview: text})
	}
	return items, nil
}

func summaryValue(row protocol.SessionSummary) Session {
	session := sessionValue(protocol.Session{ID: row.ID, Name: row.Name, AutomaticName: row.AutomaticName, Workspace: row.Workspace, Location: row.Location, ParentID: row.ParentID, RootID: row.RootID, Address: row.Address, Depth: row.Depth, Closed: row.Closed, CreatedAt: row.CreatedAt, ActivityAt: row.ActivityAt, ProviderProfile: row.ProviderProfile, Model: row.Model, CyberAccess: row.CyberAccess, Effort: row.Effort, Status: row.Status, Preview: row.Preview, Preferences: row.Preferences, CurrentProgress: row.CurrentProgress, Activity: row.Activity, Cursor: row.Cursor, Moved: row.Moved, MovePending: row.MovePending, Prompts: row.Prompts, AssistantName: row.AssistantName, SessionCostUsd: row.SessionCostUsd})
	session.ETag = row.ConfigurationEtag
	return session
}

func ListAllSessions(ctx context.Context, conn *Connection) ([]Session, error) {
	return listSessions(ctx, conn, protocol.ListSessionsParams{})
}

func capturedStatus(w protocol.Session) AgentStatus {
	status := statusValue(w.Status, w.Kernel)
	status.InputOrder = w.InputOrder
	return status
}

// SessionFilter is what a session query can ask of the daemon besides text.
// A nil field asks nothing.
type SessionFilter struct {
	Worktree, Pinned, Archived, Children, Empty *bool
}

// FilterChip is one active token of a listing's filter, marked when typed in
// the search rather than inherited from the saved default.
type FilterChip struct {
	Token string
	Typed bool
}

// FilterSuggestion is one token completion offered while typing a filter.
type FilterSuggestion struct {
	Token, Description string
}

var sessionFilterNames = [...]string{"worktree", "pinned", "archived", "children", "empty"}

var sessionFilterSuggestions = []FilterSuggestion{
	{"is:worktree", "only worktrees"},
	{"-is:worktree", "hide worktrees"},
	{"is:pinned", "only pinned"},
	{"-is:pinned", "hide pinned"},
	{"is:archived", "only archived"},
	{"-is:archived", "hide archived"},
	{"is:children", "only child sessions"},
	{"-is:children", "hide child sessions"},
	{"is:empty", "only empty sessions"},
	{"-is:empty", "hide empty sessions"},
}

// sessionFilterFields returns f's values in the order of sessionFilterNames.
func sessionFilterFields(f *SessionFilter) [len(sessionFilterNames)]**bool {
	return [...]**bool{&f.Worktree, &f.Pinned, &f.Archived, &f.Children, &f.Empty}
}

// SessionFilterOptions returns every filter token with its description.
func SessionFilterOptions() []FilterSuggestion {
	return slices.Clone(sessionFilterSuggestions)
}

func parseSessionToken(word string) (field int, value, ok bool) {
	name, found := strings.CutPrefix(strings.TrimPrefix(strings.ToLower(word), "-"), "is:")
	if name == "wt" {
		name = "worktree"
	}
	at := slices.Index(sessionFilterNames[:], name)
	if !found || at < 0 {
		return 0, false, false
	}
	return at, !strings.HasPrefix(word, "-"), true
}

// ParseSessionQuery takes the filter tokens out of a query, `is:worktree` or
// `-is:pinned`, and returns the text left and the filter they ask for. `wt`
// stands for worktree. A word that is not a known token stays text.
func ParseSessionQuery(query string) (string, SessionFilter) {
	var filter SessionFilter
	var words []string
	for word := range strings.FieldsSeq(query) {
		if at, value, ok := parseSessionToken(word); ok {
			*sessionFilterFields(&filter)[at] = new(value)
		} else {
			words = append(words, word)
		}
	}
	return strings.Join(words, " "), filter
}

// SetToken returns f with the field named by token set (or cleared if token is invalid).
func (f SessionFilter) SetToken(token string) (SessionFilter, int, bool) {
	at, value, ok := parseSessionToken(token)
	if !ok {
		return f, 0, false
	}
	*sessionFilterFields(&f)[at] = new(value)
	return f, at, true
}

// ClearField returns f with field at cleared.
func (f SessionFilter) ClearField(at int) SessionFilter {
	if at >= 0 && at < len(sessionFilterNames) {
		*sessionFilterFields(&f)[at] = nil
	}
	return f
}

// ToggleToken applies or clears one filter token in typed against defaults.
func (f SessionFilter) ToggleToken(token string, defaults SessionFilter) (SessionFilter, int, bool) {
	at, value, ok := parseSessionToken(token)
	if !ok {
		return f, 0, false
	}
	cur := *sessionFilterFields(&f)[at]
	def := *sessionFilterFields(&defaults)[at]
	if (cur != nil && *cur == value) || (cur != nil && def != nil && *def == value) {
		*sessionFilterFields(&f)[at] = nil
		return f, at, false
	}
	if cur == nil && def != nil && *def == value {
		return f, at, false
	}
	*sessionFilterFields(&f)[at] = new(value)
	return f, at, true
}

// ExtractCompletedTokens promotes filter tokens followed by whitespace out of query.
func ExtractCompletedTokens(query string) (clean string, promoted SessionFilter, order []int, changed bool) {
	last, _ := utf8.DecodeLastRuneInString(query)
	endsWithSpace := unicode.IsSpace(last)
	words := strings.Fields(query)
	var kept []string
	for i, word := range words {
		isLast := i == len(words)-1 && !endsWithSpace
		if !isLast {
			if at, value, ok := parseSessionToken(word); ok {
				*sessionFilterFields(&promoted)[at] = new(value)
				order = append(order, at)
				changed = true
				continue
			}
		}
		kept = append(kept, word)
	}
	if !changed {
		return query, SessionFilter{}, nil, false
	}
	clean = strings.Join(kept, " ")
	if endsWithSpace && clean != "" {
		clean += " "
	}
	return clean, promoted, order, true
}

// RemoveSessionSpan removes the rune span [start:end] after a token moves into chips.
func RemoveSessionSpan(query string, start, end int) (string, int) {
	runes := []rune(query)
	start = max(0, min(start, len(runes)))
	end = max(start, min(end, len(runes)))
	before := strings.TrimRightFunc(string(runes[:start]), unicode.IsSpace)
	after := strings.TrimLeftFunc(string(runes[end:]), unicode.IsSpace)
	if before == "" {
		return after, 0
	}
	if after == "" {
		return before + " ", len([]rune(before)) + 1
	}
	return before + " " + after, len([]rune(before)) + 1
}

// Over is the filter with every field that typed names replaced by typed's.
func (f SessionFilter) Over(typed SessionFilter) SessionFilter {
	own, asked := sessionFilterFields(&f), sessionFilterFields(&typed)
	for i := range own {
		if *asked[i] != nil {
			*own[i] = *asked[i]
		}
	}
	return f
}

func filterToken(name string, on bool) string {
	if on {
		return "is:" + name
	}
	return "-is:" + name
}

// Equal reports whether f and other ask the same value for every field.
func (f SessionFilter) Equal(other SessionFilter) bool {
	a, b := sessionFilterFields(&f), sessionFilterFields(&other)
	for i := range a {
		if (*a[i] == nil) != (*b[i] == nil) || (*a[i] != nil && **a[i] != **b[i]) {
			return false
		}
	}
	return true
}

// Tokens are the words that ask for the filter, in a fixed order.
func (f SessionFilter) Tokens() []string {
	var tokens []string
	for i, value := range sessionFilterFields(&f) {
		if *value != nil {
			tokens = append(tokens, filterToken(sessionFilterNames[i], **value))
		}
	}
	return tokens
}

// Chips are the filter's tokens, marking each field that typed named.
func (f SessionFilter) Chips(typed SessionFilter) []FilterChip {
	var chips []FilterChip
	asked := sessionFilterFields(&typed)
	for i, value := range sessionFilterFields(&f) {
		if *value != nil {
			chips = append(chips, FilterChip{
				Token: filterToken(sessionFilterNames[i], **value),
				Typed: *asked[i] != nil,
			})
		}
	}
	return chips
}

// SuggestSessionTokensAt returns filter completions for the word at cursor (a
// rune offset in query), along with that word's rune span. Complete tokens and
// plain words yield no suggestions.
func SuggestSessionTokensAt(query string, cursor int) (start, end int, items []FilterSuggestion) {
	runes := []rune(query)
	cursor = max(0, min(cursor, len(runes)))
	start = cursor
	for start > 0 && !unicode.IsSpace(runes[start-1]) {
		start--
	}
	end = cursor
	for end < len(runes) && !unicode.IsSpace(runes[end]) {
		end++
	}
	word := strings.ToLower(string(runes[start:end]))
	if word == "" || (!strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "is")) {
		return 0, 0, nil
	}
	if slices.ContainsFunc(sessionFilterSuggestions, func(s FilterSuggestion) bool { return s.Token == word }) {
		return 0, 0, nil
	}
	switch word {
	case "is:wt":
		word = "is:worktree"
	case "-is:wt":
		word = "-is:worktree"
	}
	for _, s := range sessionFilterSuggestions {
		if strings.HasPrefix(s.Token, word) {
			items = append(items, s)
		}
	}
	if len(items) == 0 {
		return 0, 0, nil
	}
	return start, end, items
}

// defaultsApply reports whether a query still lists under the saved default
// filter: only while its search text is empty and it does not ask for
// children, which the default hides.
func defaultsApply(typed SessionFilter, text string) bool {
	return strings.TrimSpace(text) == "" && (typed.Children == nil || !*typed.Children)
}

// InheritedDefaults is the saved filter a query starts from: the saved filter
// while the query keeps it, else nothing. Typing a search therefore lists
// everything the typed tokens do not exclude, so a browse default never hides
// a match.
func InheritedDefaults(saved, typed SessionFilter, text string) SessionFilter {
	if defaultsApply(typed, text) {
		return saved
	}
	return SessionFilter{}
}

// AppliedFilter is the filter a listing is under: the saved defaults when a
// query keeps them, then the tokens typed in the search.
func AppliedFilter(saved, typed SessionFilter, text string) SessionFilter {
	return InheritedDefaults(saved, typed, text).Over(typed)
}

// KeepsPins is whether a listing may add the pinned sessions it leaves out:
// only a filter that is no more than leaving worktrees, children, or empty
// sessions out, so one that names a pin, an archive, or children stays exact.
func (f SessionFilter) KeepsPins() bool {
	hides := func(field *bool) bool { return field != nil && !*field }
	asks := func(field *bool) bool { return field != nil && *field }
	return (hides(f.Worktree) || hides(f.Children) || hides(f.Empty)) && !asks(f.Worktree) && !asks(f.Children) && !asks(f.Empty) &&
		f.Pinned == nil && !asks(f.Archived)
}

// ListSessionsUnder lists sessions under the filter. With keepPins, pinned
// sessions left out by the saved worktree, children, or empty exclusions come
// too, so a pin never disappears by default.
func ListSessionsUnder(ctx context.Context, conn *Connection, filter SessionFilter, keepPins bool) ([]Session, error) {
	query := protocol.ListSessionsParams{Worktree: filter.Worktree, Pinned: filter.Pinned, Archived: filter.Archived, Children: filter.Children, Empty: filter.Empty}
	sessions, err := listSessions(ctx, conn, query)
	if err != nil || !keepPins || !filter.KeepsPins() {
		return sessions, err
	}
	pinned, err := listSessions(ctx, conn, protocol.ListSessionsParams{Pinned: new(true), Archived: filter.Archived})
	if err != nil {
		return nil, err
	}
	listed := map[string]bool{}
	for _, session := range sessions {
		listed[session.ID] = true
	}
	for _, session := range pinned {
		if !listed[session.ID] {
			sessions = append(sessions, session)
		}
	}
	return sessions, nil
}

type (
	Activity = protocol.Activity
	Cursor   = protocol.Cursor
)

func validGeneration(generation string) bool {
	if len(generation) != 22 {
		return false
	}
	for i := range len(generation) {
		if !isGenerationByte(generation[i]) {
			return false
		}
	}
	return true
}

func isGenerationByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

type AgentEvent struct {
	Type                              AgentEventType
	MailID                            string
	Session, From, To, FromName, Kind string
	Bytes                             int
	Running                           bool
	Cursor                            *Cursor
	Status                            *AgentStatus
	CurrentProgress                   []ToolProgress
	Activity                          *Activity
	SessionIDs                        []string
	ScopeDirty                        bool
}

// AgentEventType is what a collection stream event reports.
type AgentEventType string

const (
	AgentReady      AgentEventType = "ready"
	AgentReset      AgentEventType = "reset"
	AgentOverflow   AgentEventType = "overflow"
	AgentActivity   AgentEventType = "activity"
	AgentMail       AgentEventType = "mail"
	AgentInvalidate AgentEventType = "invalidate"
)

type AgentNode struct {
	Parent, Address *string
	Session         Session
	Name            string
	Depth           int
	Running, Closed bool
	Cursor          *Cursor
	Activity        Activity
	CurrentProgress []ToolProgress
}
type AgentsSnapshot struct {
	Root, FamilyRevision string
	Nodes                []AgentNode
}

func StreamAgents(ctx context.Context, conn *Connection, onBatch func([]AgentEvent) error) error {
	consumer := &agentStreamConsumer{first: true, onBatch: onBatch}
	err := conn.followEvents(ctx, followCommand{Type: "sessions"}, nil, consumer.consumePayload)
	return classifyStreamFailure(err)
}

type agentStreamConsumer struct {
	first   bool
	onBatch func([]AgentEvent) error
}

func (consumer *agentStreamConsumer) consumePayload(payload []byte) error {
	var wrapper struct {
		Events []json.RawMessage `json:"events"`
	}
	if err := decodeRequired(payload, &wrapper, "events"); err != nil {
		return streamFailure(StreamProtocol, err)
	}
	if wrapper.Events == nil || len(wrapper.Events) > 256 {
		return streamFailure(StreamProtocol, fieldError("collection batch"))
	}
	events, kinds, err := decodeAgentBatch(wrapper.Events)
	if err != nil {
		return streamFailure(StreamProtocol, err)
	}
	if err := consumer.validateBatchKinds(kinds); err != nil {
		return streamFailure(StreamProtocol, err)
	}
	if err := consumer.onBatch(events); err != nil {
		return streamFailure(StreamTerminal, err)
	}
	if len(kinds) == 1 && kinds[0] == "overflow" {
		return streamFailure(StreamTransient, errors.New("collection stream overflow; capture a fresh snapshot"))
	}
	return nil
}

func decodeAgentBatch(rawEvents []json.RawMessage) ([]AgentEvent, []string, error) {
	events := []AgentEvent{}
	kinds := []string{}
	for _, raw := range rawEvents {
		event, ok, err := decodeAgentEvent(raw)
		if err != nil {
			return nil, nil, err
		}
		var header struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &header)
		kinds = append(kinds, header.Type)
		if ok {
			events = append(events, *event)
		}
	}
	return events, kinds, nil
}

func (consumer *agentStreamConsumer) validateBatchKinds(kinds []string) error {
	if consumer.first {
		if len(kinds) != 2 || kinds[0] != "ready" || kinds[1] != "reset" {
			return errors.New("collection stream requires ready and reset before snapshots")
		}
		consumer.first = false
		return nil
	}
	for _, kind := range kinds {
		if kind == "ready" || kind == "reset" {
			return fieldError("collection readiness")
		}
		if (kind == "overflow" || kind == "failure") && len(kinds) != 1 {
			return fieldError("terminal collection batch")
		}
	}
	return nil
}

func decodeAgentEvent(raw json.RawMessage) (*AgentEvent, bool, error) {
	var envelope struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := decodeRequired(raw, &envelope, "type", "data"); err != nil {
		return nil, false, err
	}
	if envelope.Type == "" || envelope.Data == nil || string(envelope.Data) == "null" {
		return nil, false, fieldError("collection event")
	}
	event := &AgentEvent{Type: AgentEventType(envelope.Type)}
	var err error
	switch event.Type {
	case AgentReady, AgentOverflow:
	case AgentReset:
		err = decodeAgentResetEvent(envelope.Data)
	case AgentActivity:
		err = decodeAgentActivityEvent(envelope.Data, event)
	case AgentMail:
		err = decodeAgentMailEvent(envelope.Data, event)
	case AgentInvalidate:
		err = decodeAgentInvalidateEvent(envelope.Data, event)
	case "failure":
		return nil, false, decodeAgentFailureEvent(envelope.Data)
	default:
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return event, true, nil
}

func decodeAgentResetEvent(data json.RawMessage) error {
	var payload struct {
		Reason ResetReason `json:"reason"`
	}
	if err := decodeRequired(data, &payload, "reason"); err != nil {
		return err
	}
	if payload.Reason != ResetInitial {
		return fieldError("collection reset")
	}
	return nil
}

func decodeAgentMailEvent(data json.RawMessage, event *AgentEvent) error {
	var payload protocol.MailMetadata
	if err := decodeRequired(data, &payload); err != nil {
		return err
	}
	event.MailID = payload.MailID
	event.From = value(payload.SenderSessionID)
	event.To = payload.ReceiverSessionID
	event.FromName = value(payload.SenderLabel)
	event.Kind = payload.Kind
	event.Bytes = int(payload.Bytes)
	return nil
}

func decodeAgentInvalidateEvent(data json.RawMessage, event *AgentEvent) error {
	var payload struct {
		SessionIDs []string `json:"session_ids"`
		ScopeDirty bool     `json:"scope_dirty"`
	}
	if err := decodeRequired(data, &payload, "urls", "session_ids", "scope_dirty"); err != nil {
		return err
	}
	event.SessionIDs = payload.SessionIDs
	event.ScopeDirty = payload.ScopeDirty
	return nil
}

func decodeAgentFailureEvent(data json.RawMessage) error {
	var payload protocol.SafeReason
	if err := decodeRequired(data, &payload); err != nil {
		return err
	}
	return streamFailure(StreamTerminal, &APIError{Code: payload.Code, Message: payload.Detail})
}

func decodeAgentActivityEvent(data json.RawMessage, event *AgentEvent) error {
	var d struct {
		SessionID string                  `json:"session_id"`
		Cursor    Cursor                  `json:"cursor"`
		Status    protocol.SessionStatus  `json:"status"`
		Progress  []protocol.ToolProgress `json:"current_progress"`
		Activity  Activity                `json:"activity"`
	}
	if err := decodeRequired(data, &d, "session_id", "cursor", "status", "current_progress", "activity"); err != nil {
		return err
	}
	if d.SessionID == "" || !validGeneration(d.Cursor.Generation) || d.Cursor.Sequence < 0 || len(d.Progress) > maxActiveToolProgress {
		return fieldError("collection activity")
	}
	if err := validateSessionStatus(d.Status); err != nil {
		return err
	}
	if err := validateActivity(d.Activity); err != nil {
		return err
	}
	event.Session = d.SessionID
	event.Cursor = &d.Cursor
	status := statusValue(d.Status, protocol.Kernel{})
	event.Status = &status
	event.Running = status.Running
	event.Activity = &d.Activity
	event.CurrentProgress = []ToolProgress{}
	seen := map[string]bool{}
	for _, p := range d.Progress {
		if seen[p.CallID] {
			return fieldError("duplicate collection progress")
		}
		seen[p.CallID] = true
		progress, err := validateToolProgress(p)
		if err != nil || progress == nil {
			return fieldError("collection progress")
		}
		event.CurrentProgress = append(event.CurrentProgress, *progress)
	}
	return nil
}

func GetAgents(ctx context.Context, conn *Connection, id string) (AgentsSnapshot, error) {
	selected, err := GetSession(ctx, conn, id)
	if err != nil {
		return AgentsSnapshot{}, err
	}
	params := protocol.ListSessionsParams{FamilyID: &selected.RootID, Limit: new(int64(200))}
	result := AgentsSnapshot{Root: selected.RootID, Nodes: []AgentNode{}}
	err = walkPages(func(next *string) (protocol.SessionPage, *string, error) {
		params.Next = next
		var page protocol.SessionPage
		pageErr := executeRead(ctx, conn, operation{Name: "read session family", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
			return protocol.NewListSessionsRequest(base, &params)
		}, Policy: readRecovery}, func(data []byte) error { return decodeRequired(data, &page, "family") })
		return page, page.Next, pageErr
	}, func(page protocol.SessionPage) error {
		if result.FamilyRevision != "" && page.Family.Revision != result.FamilyRevision {
			return &APIError{StatusCode: 409, Code: "family_changed", Message: "family changed while paging; refresh it"}
		}
		result.FamilyRevision = page.Family.Revision
		for _, row := range page.Items {
			session := summaryValue(row)
			session.FamilyRevision = result.FamilyRevision
			node := AgentNode{Parent: row.ParentID, Address: row.Address, Session: session, Name: session.Title, Depth: session.Depth, Running: session.Status.Running, Closed: session.Closed, Cursor: row.Cursor, Activity: row.Activity, CurrentProgress: []ToolProgress{}}
			for _, p := range row.CurrentProgress {
				progress, progressErr := validateToolProgress(p)
				if progressErr != nil || progress == nil {
					return fieldError("family progress")
				}
				node.CurrentProgress = append(node.CurrentProgress, *progress)
			}
			result.Nodes = append(result.Nodes, node)
		}
		return nil
	}, "family cursor")
	if err != nil {
		return result, err
	}
	return result, nil
}

func validateActivity(activity Activity) error {
	if activity.CurrentRequest != nil && (activity.CurrentRequest.InputID == "" || len([]rune(activity.CurrentRequest.Text)) > 512) {
		return fieldError("activity request")
	}
	if activity.LatestProgress != nil && len([]rune(*activity.LatestProgress)) > 512 {
		return fieldError("activity progress")
	}
	if len(activity.Lines) > 12 || activity.Lines == nil || activity.OutputScalars < 0 || activity.OutputUTF8Bytes < 0 || timestampMilliseconds(activity.ObservedAt) == nil {
		return fieldError("activity")
	}
	for _, line := range activity.Lines {
		if len(line.Text) > 1024 || utf8.RuneCountInString(line.Text) > 256 {
			return fieldError("activity line")
		}
		switch line.Kind {
		case "assistant", "thinking", "tool", "input", "note", "error":
		default:
			return fieldError("activity kind")
		}
	}
	return nil
}

type AgentPhase string

const (
	PhaseResting     AgentPhase = "resting"
	PhaseInterrupted AgentPhase = "interrupted"
	PhasePreparing   AgentPhase = "preparing"
	PhaseReasoning   AgentPhase = "reasoning"
	PhaseTool        AgentPhase = "tool"
	PhaseModel       AgentPhase = "model"
	PhaseIdle        AgentPhase = "idle"
	PhaseCompacting  AgentPhase = "compacting"
)

type AgentStatus struct {
	BlockingReason                string
	Compaction                    *protocol.CompactionProgress
	Phase                         *AgentPhase
	RunID                         *string
	KernelJobs                    *int64
	KernelBuild, KernelInstanceID *string
	KernelLink, KernelStep        string
	RunningJobs                   []protocol.KernelJob
	InputOrder                    int64
	Running, Idle, KernelStale    bool
}

func validateSessionStatus(status protocol.SessionStatus) error {
	switch status.Phase {
	case "idle", "preparing", "generating", "running", "interrupting", "compacting":
		return nil
	}
	return fieldError("status.phase")
}

func statusValue(status protocol.SessionStatus, kernel protocol.Kernel) AgentStatus {
	phase := PhaseIdle
	switch status.Phase {
	case "preparing":
		phase = PhasePreparing
	case "generating":
		phase = PhaseModel
	case "running":
		phase = PhaseTool
	case "interrupting":
		phase = PhaseInterrupted
	case "compacting":
		phase = PhaseCompacting
	}
	result := AgentStatus{Phase: &phase, Running: status.Phase != "idle", Idle: status.Phase == "idle", RunID: status.RunID, Compaction: status.Compaction}
	if status.BlockingReason != nil {
		result.BlockingReason = status.BlockingReason.Detail
	}
	result.ApplyKernel(kernel)
	return result
}

// ApplyKernel updates the facts a kernel event carries, leaving the turn's
// phase and identity as the status events set them.
func (status *AgentStatus) ApplyKernel(kernel protocol.Kernel) {
	status.KernelStale = kernel.Stale
	status.KernelLink = kernel.State
	status.KernelStep = value(kernel.Stage)
	status.KernelJobs = kernel.LiveJobCount
	status.RunningJobs = kernel.RunningJobs
	status.KernelBuild = kernel.Build
	status.KernelInstanceID = kernel.InstanceID
}

func (c *ChatClient) GetSession(ctx context.Context) (Session, error) {
	return GetSession(ctx, c.conn, c.agentID)
}

// GetSessionStatus reads the live facts alone: no configuration, no history,
// no composition. It is the safety read a watching client makes when pushed
// events have gone quiet, not a poll.
func (c *ChatClient) GetSessionStatus(ctx context.Context) (AgentStatus, []PageGlance, error) {
	var read protocol.SessionStatusRead
	err := executeRead(ctx, c.conn, operation{Name: "read session status", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetSessionStatusRequest(base, c.agentID)
	}, Policy: readRecovery}, func(data []byte) error {
		if err := decodeRequired(data, &read); err != nil {
			return err
		}
		if read.ID != c.agentID {
			return fieldError("session ID")
		}
		return validateSessionStatus(read.Status)
	})
	if err != nil {
		return AgentStatus{}, nil, err
	}
	return statusValue(read.Status, read.Kernel), glancesValue(read.Glances), nil
}

// ChatClient retains the cursor and live progress keys for one subscription.
// Callers must serialize stream subscriptions and reset operations.
type ChatClient struct {
	conn            *Connection
	progressCallIDs map[string]struct{}
	agentID         string
	clientID        string
	afterSeq        int64
	afterGeneration string
	mu              sync.Mutex
}

// NewChatClient shares conn's HTTP transport. A nil connection panics.
func NewChatClient(conn *Connection, agentID string) *ChatClient {
	if conn == nil {
		panic("daemon.NewChatClient: nil connection")
	}
	identity := make([]byte, 16)
	_, _ = rand.Read(identity)
	return &ChatClient{
		conn:     conn,
		agentID:  strings.TrimSpace(agentID),
		clientID: "cli-" + hex.EncodeToString(identity),
		afterSeq: -1,
	}
}

func (c *ChatClient) SessionInfo(ctx context.Context) (Session, error) {
	return GetSession(ctx, c.conn, c.agentID)
}

// StartEditorServerSignIn starts the browser sign-in of the MCP server this
// session's editor supplied as server, by its name.
func (c *ChatClient) StartEditorServerSignIn(ctx context.Context, server string) (StartedSignIn, error) {
	return StartEditorServerSignIn(ctx, c.conn, c.agentID, server)
}

// SignOutEditorServer drops the sign-in of the MCP server this session's
// editor supplied as server, by its name.
func (c *ChatClient) SignOutEditorServer(ctx context.Context, server string) error {
	return SignOutEditorServer(ctx, c.conn, c.agentID, server)
}

func (c *ChatClient) SessionCommands(ctx context.Context) ([]SessionCommand, error) {
	return ListSessionCommands(ctx, c.conn, c.agentID)
}

func (c *ChatClient) ACPPlan(ctx context.Context) (protocol.ACPPlan, error) {
	var plan protocol.ACPPlan
	err := executeRead(ctx, c.conn, operation{Name: "read ACP plan", BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewGetACPPlanRequest(base, c.agentID)
	}, Policy: readRecovery}, func(data []byte) error {
		if err := json.Unmarshal(data, &plan); err != nil {
			return err
		}
		if plan.Items == nil || len(plan.Items) > 100 {
			return fieldError("ACP plan items")
		}
		return nil
	})
	return plan, err
}

type TreeCheckpoint struct {
	Timestamp         *int64
	Type, Preview, ID string
	Position          int
}
type TreePage struct {
	NextCursor *int
	Items      []TreeCheckpoint
	HasMore    bool
}

func GetSessionTree(ctx context.Context, conn *Connection, id string, after, limit int) (TreePage, error) {
	params := protocol.GetHistoryParams{View: new("checkpoints"), Limit: new(int64(min(max(limit, 1), 200)))}
	if after > 0 {
		params.After = new(int64(after))
	}
	var result TreePage
	err := executeRead(ctx, conn, operation{Name: "read checkpoints", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetHistoryRequest(base, id, &params)
	}, Policy: readRecovery}, func(data []byte) error {
		var w protocol.CheckpointPage
		if err := decodeRequired(data, &w); err != nil {
			return err
		}
		result.Items = []TreeCheckpoint{}
		previous := after
		for _, row := range w.Items {
			if row.CheckpointID == "" || row.Position <= int64(previous) {
				return fieldError("checkpoint")
			}
			previous = int(row.Position)
			result.Items = append(result.Items, TreeCheckpoint{ID: row.CheckpointID, Position: int(row.Position), Type: row.TurnType, Preview: row.Preview.Text})
		}
		result.HasMore = w.Newer != nil
		if result.HasMore {
			if len(w.Items) == 0 {
				return fieldError("checkpoint page")
			}
			result.NextCursor = &previous
		}
		return nil
	})
	return result, err
}

type FolderList struct {
	Path      string        `json:"path"`
	Home      string        `json:"home"`
	Entries   []FolderEntry `json:"entries"`
	Truncated bool          `json:"truncated"`
}

type FolderEntry struct {
	Name string `json:"name"`
	// VCS is "jj", "git", or empty when the folder is no repository root.
	VCS      string `json:"vcs"`
	Modified int64  `json:"modified"` // Unix seconds; zero means unknown.
	Hidden   bool   `json:"hidden"`
}

// Repo is the repository a folder is in. Fields whose command failed are
// empty; Kind and Root are always there.
type Repo struct {
	Bookmark *Bookmark `json:"bookmark"`
	Changed  *int      `json:"changed"`
	Touched  *int64    `json:"touched"` // Unix seconds, when observed.
	Kind     string    `json:"kind"`
	Root     string    `json:"root"`
	Branch   string    `json:"branch"`
	Commit   string    `json:"commit"`
	Change   string    `json:"change"`
}

type Bookmark struct {
	Name  string `json:"name"`
	Ahead int    `json:"ahead"`
}

type FolderPreview struct {
	Path      string          `json:"path"`
	Repo      *Repo           `json:"repo"`
	Languages []LanguageShare `json:"languages"`
	Tree      []FolderNode    `json:"tree"`
	More      int             `json:"more"`
}

type LanguageShare struct {
	Color *string `json:"color"`
	Name  string  `json:"name"`
	Share float64 `json:"share"`
}

type FolderNode struct {
	Name     string       `json:"name"`
	Language string       `json:"language"`
	Children []FolderNode `json:"children"`
	Changed  int          `json:"changed"`
	More     int          `json:"more"`
	Dir      bool         `json:"dir"`
}

type HostStatus struct {
	Host        string `json:"host"`
	State       string `json:"state"`
	Detail      string `json:"detail"`
	Step        string `json:"step"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Home        string `json:"home"`
	ControlPath string `json:"control_path"`
}

// KnownHost is a host worth offering: one sessions worked on ("recent"), or
// a Host entry of the daemon's ssh config ("config"). State is the cached
// probe's, empty when there is none.
type KnownHost struct {
	Host   string `json:"host"`
	Label  string `json:"label"`
	Source string `json:"source"`
	State  string `json:"state"`
}

func workspaceDirectory(ctx context.Context, conn *Connection, location string, preview bool) (protocol.WorkspaceDirectory, error) {
	params := protocol.GetWorkspacesParams{Location: &location, Limit: new(int64(200))}
	if preview {
		params.Include = new("preview")
	}
	var result protocol.WorkspaceDirectory
	err := walkPages(func(next *string) (protocol.WorkspaceDirectory, *string, error) {
		params.Next = next
		var page protocol.WorkspaceDirectory
		pageErr := executeRead(ctx, conn, operation{Capability: "workspace_browsing", Name: "browse workspace", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
			return protocol.NewGetWorkspacesRequest(base, &params)
		}, Policy: readRecovery}, func(data []byte) error {
			return decodeRequired(data, &page)
		})
		return page, page.Next, pageErr
	}, func(page protocol.WorkspaceDirectory) error {
		if page.Items == nil {
			return fieldError("workspace entries")
		}
		if result.Directory == "" {
			result = page
		} else {
			if result.Directory != page.Directory {
				return fieldError("workspace page")
			}
			result.Items = append(result.Items, page.Items...)
		}
		return nil
	}, "workspace page cursor")
	if err != nil {
		return result, err
	}
	return result, nil
}

func ListFolders(ctx context.Context, conn *Connection, path string) (FolderList, error) {
	w, err := workspaceDirectory(ctx, conn, path, false)
	result := FolderList{Path: w.Directory, Home: value(w.Home), Entries: []FolderEntry{}}
	for _, row := range w.Items {
		var modified int64
		if t := timestampSeconds(value(row.ModifiedAt)); t != nil {
			modified = *t
		}
		result.Entries = append(result.Entries, FolderEntry{Name: row.Name, VCS: value(row.Vcs), Modified: modified, Hidden: row.Hidden})
	}
	return result, err
}

func previewValue(w protocol.WorkspacePreview, path string) (FolderPreview, error) {
	result := FolderPreview{Path: path, More: int(w.More), Languages: []LanguageShare{}, Tree: []FolderNode{}}
	if len(w.Repository) > 0 && string(w.Repository) != "null" {
		var kind struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(w.Repository, &kind); err != nil {
			return result, err
		}
		switch kind.Kind {
		case "git":
			var r protocol.GitFacts
			if err := decodeRequired(w.Repository, &r); err != nil {
				return result, err
			}
			result.Repo = &Repo{Kind: r.Kind, Root: r.Root, Branch: value(r.Branch), Commit: value(r.Revision), Changed: intPointer(r.Changed), Touched: timestampSeconds(value(r.TouchedAt))}
		case "jj":
			var r protocol.JJFacts
			if err := decodeRequired(w.Repository, &r); err != nil {
				return result, err
			}
			result.Repo = &Repo{Kind: r.Kind, Root: r.Root, Change: value(r.ChangeID), Commit: value(r.Revision), Changed: intPointer(r.Changed), Touched: timestampSeconds(value(r.TouchedAt))}
			if r.Bookmark != nil {
				result.Repo.Bookmark = &Bookmark{Name: r.Bookmark.Name, Ahead: int(r.Bookmark.Ahead)}
			}
		default:
			return result, fieldError("repository kind")
		}
	}
	for _, row := range w.Languages {
		result.Languages = append(result.Languages, LanguageShare{Name: row.Name, Color: row.Color, Share: row.Share})
	}
	for _, row := range w.Tree {
		node := FolderNode{Name: row.Name, Language: value(row.Language), Dir: row.Kind == "directory", Changed: int(row.Changed), More: int(row.More)}
		for _, child := range row.Children {
			node.Children = append(node.Children, FolderNode{Name: child.Name, Dir: child.Kind == "directory", Language: value(child.Language), Changed: int(child.Changed)})
		}
		result.Tree = append(result.Tree, node)
	}
	return result, nil
}

func PreviewFolder(ctx context.Context, conn *Connection, path string) (FolderPreview, error) {
	w, err := workspaceDirectory(ctx, conn, path, true)
	if err != nil {
		return FolderPreview{}, err
	}
	if w.Preview == nil {
		return FolderPreview{}, fieldError("workspace preview")
	}
	return previewValue(*w.Preview, w.Directory)
}

func FolderRepo(ctx context.Context, conn *Connection, path string) (*Repo, error) {
	preview, err := PreviewFolder(ctx, conn, path)
	return preview.Repo, err
}

func MoveSession(ctx context.Context, conn *Connection, id, workspace string, condition SessionCondition) (Session, error) {
	var result Session
	headers, err := observedHeaders(condition.ETag)
	if err != nil {
		return result, err
	}
	headers.Set("Content-Type", "application/merge-patch+json")
	body := protocol.SessionPatch{
		Workspace:      protocol.SetPatch(workspace),
		FamilyRevision: protocol.SetPatch(condition.FamilyRevision),
	}
	err = executeMutation(ctx, conn, operation{Name: "move session workspace", Headers: headers, BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewPatchSessionRequestWithBody(base, id, &protocol.PatchSessionParams{IfMatch: condition.ETag}, "application/merge-patch+json", body)
	}, Body: body, Policy: noRecovery}, []int{200}, func(data []byte, _ int) error {
		var change protocol.SessionConfigurationChange
		if decodeErr := decodeRequired(data, &change); decodeErr != nil {
			return decodeErr
		}
		result = Session{
			ID:        change.Resource.Value.ID,
			ETag:      change.Resource.ETag,
			Workspace: change.Resource.Value.Workspace,
		}
		return nil
	})
	return result, err
}

func hostValue(w protocol.Host) HostStatus {
	r := HostStatus{Host: w.Target, State: w.State, Step: value(w.Step), OS: value(w.Os), Arch: value(w.Architecture), Home: value(w.Home)}
	if w.Detail != nil {
		r.Detail = w.Detail.Detail
	}
	if w.Authentication != nil {
		r.ControlPath = value(w.Authentication.ControlPath)
	}
	return r
}

func hosts(ctx context.Context, conn *Connection, target *string) ([]protocol.Host, error) {
	result := []protocol.Host{}
	params := protocol.ListHostsParams{Limit: new(int64(200)), Target: target}
	err := walkPages(func(next *string) (protocol.HostPage, *string, error) {
		params.Next = next
		var page protocol.HostPage
		pageErr := executeRead(ctx, conn, operation{Capability: "host_probes", Name: "list hosts", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
			return protocol.NewListHostsRequest(base, &params)
		}, Policy: readRecovery}, func(data []byte) error { return decodeRequired(data, &page) })
		return page, page.Next, pageErr
	}, func(page protocol.HostPage) error {
		result = append(result, page.Items...)
		return nil
	}, "host page cursor")
	if err != nil {
		return nil, err
	}
	return result, nil
}

func ListHosts(ctx context.Context, conn *Connection) ([]KnownHost, error) {
	rows, err := hosts(ctx, conn, nil)
	result := []KnownHost{}
	for _, row := range rows {
		result = append(result, KnownHost{Host: row.Target, Label: row.Target, State: row.State})
	}
	return result, err
}

func GetHost(ctx context.Context, conn *Connection, host string) (HostStatus, error) {
	rows, err := hosts(ctx, conn, &host)
	if err != nil {
		return HostStatus{}, err
	}
	for _, row := range rows {
		if row.Target == host {
			return hostValue(row), nil
		}
	}
	return HostStatus{Host: host, State: "unknown"}, nil
}

func WarmHost(ctx context.Context, conn *Connection, host string) (HostStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var w protocol.Host
	op := operation{Capability: "host_probes", Name: "probe host", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewProbeHostRequestWithBody(base, host, "application/json", body)
	}, Body: struct{}{}, Policy: noRecovery}
	body, err := conn.binding().requestBytes(ctx, op, responseLimits{successStatus: http.StatusAccepted, bodyBytes: 1024 * 1024, errorBytes: 64 * 1024})
	if err != nil {
		return HostStatus{}, err
	}
	if err = decodeRequired(body, &w); err != nil {
		return HostStatus{}, invalidResponse(op, "", err)
	}
	if w.Target != host {
		return HostStatus{}, errors.New("host probe returned another host")
	}
	status := hostValue(w)
	for status.State == "probing" || status.State == "unknown" {
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return HostStatus{}, ctx.Err()
		case <-timer.C:
		}
		status, err = GetHost(ctx, conn, host)
		if err != nil {
			return HostStatus{}, err
		}
	}
	return status, nil
}

func (c *ChatClient) WarmHost(ctx context.Context, host string) (HostStatus, error) {
	return WarmHost(ctx, c.conn, host)
}

func (c *ChatClient) Host(ctx context.Context, host string) (HostStatus, error) {
	return GetHost(ctx, c.conn, host)
}
func (c *ChatClient) LocalDaemon() bool { return c.conn.Local() }

func NewACPInput(session, token string, blocks []json.RawMessage, keySuffix string) (*OperationHandle, error) {
	id, err := operationID()
	if err != nil {
		return nil, err
	}
	if keySuffix != "" {
		id = id[:14] + keySuffix
	}
	payload, err := json.Marshal(protocol.ACPPromptInputRequest{Kind: "acp_prompt", Blocks: blocks})
	if err != nil {
		return nil, err
	}
	handle := &OperationHandle{id: id, kind: "acp_prompt", sessionID: session}
	handle.operation = operation{Name: "admit ACP input", Body: json.RawMessage(payload), Headers: http.Header{"Albedo-Attachment-Token": {token}}, Policy: receiptRecovery, Handle: handle, BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewPutInputRequestWithBody(base, session, id, &protocol.PutInputParams{AlbedoAttachmentToken: &token}, "application/json", body)
	}}
	return handle, nil
}

// CreateACPSession replays the exact creation request when its acknowledgement is lost.
func CreateACPSession(ctx context.Context, conn *Connection, token string, request protocol.ACPSessionRequest) (string, error) {
	id, err := operationID()
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	handle := &OperationHandle{id: id, kind: "creation", sessionID: id}
	op := operation{Name: "create ACP session", Body: json.RawMessage(payload), Handle: handle, Headers: http.Header{"Albedo-Attachment-Token": {token}, "If-None-Match": {"*"}}, Policy: receiptRecovery, BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewCreateSessionRequestWithBody(base, id, &protocol.CreateSessionParams{IfNoneMatch: "*", AlbedoAttachmentToken: &token}, "application/json", body)
	}}
	handle.operation = op
	for range 2 {
		err = executeMutation(ctx, conn, op, []int{200, 201}, func(_ []byte, _ int) error { return nil })
		if err == nil {
			return id, nil
		}
		if _, ok := errors.AsType[*UncertainOutcomeError](err); !ok {
			return "", err
		}
	}
	return "", err
}

func AttachACP(ctx context.Context, conn *Connection, id, token string, request protocol.ACPAttachRequest) (protocol.ACPAttachment, error) {
	var result protocol.ACPAttachment
	err := executeMutation(ctx, conn, operation{Name: "attach ACP", Body: request, Policy: noRecovery, BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewAttachACPSessionRequestWithBody(base, id, &protocol.AttachACPSessionParams{AlbedoAttachmentToken: token}, "application/json", body)
	}}, []int{200}, func(data []byte, _ int) error { return decodeRequired(data, &result) })
	return result, err
}

func RenewACP(ctx context.Context, conn *Connection, id, token string) error {
	return executeMutation(ctx, conn, operation{Name: "renew ACP", Body: struct{}{}, Policy: noRecovery, BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewRenewACPSessionRequestWithBody(base, id, &protocol.RenewACPSessionParams{AlbedoAttachmentToken: token}, "application/json", body)
	}}, []int{204}, func(_ []byte, _ int) error { return nil })
}

func ReleaseACP(ctx context.Context, conn *Connection, id, token string) error {
	err := executeMutation(ctx, conn, operation{Name: "release ACP", Policy: noRecovery, BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewReleaseACPSessionRequest(base, id, &protocol.ReleaseACPSessionParams{AlbedoAttachmentToken: token})
	}}, []int{204}, func(_ []byte, _ int) error { return nil })
	if err == nil {
		conn.forgetAttachmentCompaction(id, token)
	}
	return err
}

func (c *ChatClient) SeedCursor(cursor protocol.Cursor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.afterSeq = cursor.Sequence
	c.afterGeneration = cursor.Generation
}

func (c *ChatClient) CancelInput(ctx context.Context, id, token string) (protocol.InputCancellation, error) {
	var result protocol.InputCancellation
	params := &protocol.CancelInputParams{}
	if token != "" {
		params.AlbedoAttachmentToken = &token
	}
	err := executeMutation(ctx, c.conn, operation{Name: "cancel input", Body: struct{}{}, Policy: noRecovery, BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewCancelInputRequestWithBody(base, c.agentID, id, params, "application/json", body)
	}}, []int{200}, func(data []byte, _ int) error {
		if err := decodeRequired(data, &result); err != nil {
			return err
		}
		if result.Input.ID != id {
			return fieldError("input identity")
		}
		switch result.Result {
		case "cancelled", "interrupt_requested", "shared_running", "not_pending":
		default:
			return fieldError("cancellation result")
		}
		return validInput(result.Input)
	})
	return result, err
}

// OutputBoundaries exposes byte counts for reset reconciliation, never content.
func (s Session) OutputBoundaries() []protocol.ACPOutputBoundary {
	boundaries := make([]protocol.ACPOutputBoundary, 0, len(s.wire.ActiveOutput))
	for _, output := range s.wire.ActiveOutput {
		boundaries = append(boundaries, protocol.ACPOutputBoundary{LiveID: output.MessageID, UTF8Bytes: output.Bytes})
	}
	return boundaries
}

// ListACPSessions reads one server-filtered page without acquiring attachments.
func ListACPSessions(ctx context.Context, conn *Connection, cwd, cursor *string) (protocol.SessionPage, error) {
	params := protocol.ListSessionsParams{Acp: new(true), Workspace: cwd, Children: new(false), Limit: new(int64(50)), Next: cursor}
	var page protocol.SessionPage
	err := executeRead(ctx, conn, operation{Name: "list ACP sessions", Policy: readRecovery, BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewListSessionsRequest(base, &params)
	}}, func(data []byte) error { return decodeRequired(data, &page) })
	return page, err
}

// ACPHistoryCursor retains the entry offset encoded in the daemon's token.
type ACPHistoryCursor struct {
	Token    string
	Position int64
	Done     bool
}

// ACPHistory reads one display page, excluding entries beyond the captured cutoff.
func ACPHistory(ctx context.Context, conn *Connection, session string, cursor ACPHistoryCursor, cutoff int64) ([]StreamEvent, ACPHistoryCursor, error) {
	rows, next, err := acpHistoryRows(ctx, conn, session, cursor, cutoff)
	if err != nil {
		return nil, cursor, err
	}
	entries, err := decodeHistoryEntries(rows)
	if err != nil {
		return nil, cursor, err
	}
	entries, err = hydrateHistory(ctx, conn, session, entries)
	if err != nil {
		return nil, cursor, err
	}
	events, err := historyEvents(entries)
	return events, next, err
}

// ACPInputIDs reads retained user input identities without hydrating display
// content. A resumed v2 editor needs them when it first submits a keyed prompt.
func (c *ChatClient) ACPInputIDs(ctx context.Context, cutoff int64) ([]string, error) {
	var ids []string
	for cursor := (ACPHistoryCursor{Done: cutoff == 0}); !cursor.Done; {
		rows, next, err := acpHistoryRows(ctx, c.conn, c.agentID, cursor, cutoff)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Kind == "user" && row.InputID != nil {
				ids = append(ids, *row.InputID)
			}
		}
		cursor = next
	}
	return ids, nil
}

func acpHistoryRows(ctx context.Context, conn *Connection, session string, cursor ACPHistoryCursor, cutoff int64) ([]protocol.HistoryEntry, ACPHistoryCursor, error) {
	params := protocol.GetHistoryParams{Limit: new(int64(100))}
	if cursor.Token == "" {
		params.After = new(int64(0))
	} else {
		params.Next = &cursor.Token
	}
	wire, err := readHistory(ctx, conn, session, params)
	if err != nil {
		return nil, cursor, err
	}
	rows := []protocol.HistoryEntry{}
	next := ACPHistoryCursor{Position: cursor.Position}
	if wire.Newer != nil {
		next.Token = *wire.Newer
	}
	seen := map[string]bool{}
	for _, row := range wire.Items {
		if row.Position <= 0 || row.Position < next.Position || seen[row.ID] {
			return nil, cursor, fieldError("ascending history position")
		}
		if row.Position > cutoff {
			next.Done = true
			break
		}
		seen[row.ID] = true
		rows = append(rows, row)
		next.Position = row.Position
	}
	if wire.Newer == nil {
		if wire.HighWater < cutoff {
			return nil, cursor, fieldError("history cutoff unavailable")
		}
		next.Done = true
	}
	if !next.Done && (next.Token == "" || next.Token == cursor.Token) {
		return nil, cursor, fieldError("history pagination")
	}
	return rows, next, nil
}
