package daemon

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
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
		Tier             string                   `json:"tier,omitempty"`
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
		// Pending is what the next request changes, if anything is queued.
		Pending *PendingSwitch `json:"-"`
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

type Location = protocol.SessionLocation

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
	usage := readableUsage(s.wire.Usage)
	if usage.PromptTokens == nil && usage.CompletionTokens == nil {
		return nil
	}
	return usage
}

func sessionValue(wire protocol.Session) Session {
	return Session{ID: wire.ID, Title: wire.Name, AutomaticTitle: wire.AutomaticName, Cursor: wire.Cursor, LastAssistantAt: timestampSeconds(value(wire.ActivityAt)), CreatedAt: timestampMilliseconds(value(wire.CreatedAt)), ActivityAt: timestampMilliseconds(value(wire.ActivityAt)), TranscriptCount: int(wire.Preview.TranscriptCount), Workspace: wire.Workspace, Location: &wire.Location, Model: value(wire.Model), AssistantName: value(wire.AssistantName), Prompts: wire.Prompts, CyberAccess: value(wire.CyberAccess), Effort: value(wire.Effort), Tier: value(wire.Tier), Fast: wire.Fast, ContextWindow: wire.ContextWindow, Provider: value(wire.ProviderProfile), ETag: wire.ConfigurationEtag, FamilyRevision: wire.FamilyRevision, ParentID: wire.ParentID, RootID: wire.RootID, Depth: int(wire.Depth), Closed: wire.Closed, Pinned: wire.Preferences.Pinned, Archived: wire.Preferences.Archived, Opens: int(wire.Preferences.Opens), Status: capturedStatus(wire), Moved: wire.Moved, Pending: wire.PendingSwitch, MovePending: wire.MovePending, SideQuestion: wire.SideQuestion, Glances: sortedGlances(wire.Glances), SessionCostUSD: wire.SessionCostUsd, SessionToolCalls: intPointer(wire.SessionToolCalls), wire: wire}
}

// PendingSwitch is what a session changes to at its next request. A nil choice
// changes nothing.
type PendingSwitch = protocol.PendingSwitch

// PendingValue names a queued choice, "default" when it clears the session's own.
func PendingValue(choice protocol.PendingChoice) string {
	return cmp.Or(value(choice.Value), "default")
}

// savedMessage says when a choice of effort or tier applies.
func savedMessage(name string, waits bool) string {
	if waits {
		return name + " changes at the next request."
	}
	return name + " saved."
}

// sortedGlances is what a session and a pushed glances event both say, in the
// order the sidebar lists them.
func sortedGlances(glances []PageGlance) []PageGlance {
	return slices.SortedFunc(slices.Values(glances), compareGlances)
}

// requestSession reads a full session snapshot, which must be of id.
func requestSession(ctx context.Context, conn *Connection, id string, op operation) (Session, error) {
	return requestAs(ctx, conn, op, func(wire protocol.Session) (Session, error) {
		if err := validateSession(wire); err != nil {
			return Session{}, err
		}
		if wire.ID != id {
			return Session{}, fieldError("session ID")
		}
		return sessionValue(wire), nil
	})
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
	return executeReceipt(ctx, handle, func(ctx context.Context) (Session, error) {
		return requestSession(ctx, conn, handle.id, handle.operation)
	}, func(ctx context.Context) (Session, bool, error) {
		result, err := ResolveCreation(ctx, conn, handle)
		return result, err == nil, err
	})
}

func GetSession(ctx context.Context, conn *Connection, id string) (Session, error) {
	return requestSession(ctx, conn, id, operation{Name: "read session", BuildRequest: protocol.NewGetSessionRequest(id, &protocol.GetSessionParams{Tail: new(int64(0))}), Policy: readRecovery})
}

type (
	SessionCondition     struct{ ETag, FamilyRevision string }
	SessionConfiguration struct {
		Value       protocol.SessionConfiguration
		ETag        string
		Application *protocol.ConfigurationApplication
		Pending     *PendingSwitch
	}
)

func GetSessionConfiguration(ctx context.Context, conn *Connection, id string) (SessionConfiguration, error) {
	var etag string
	return requestAs(ctx, conn, operation{Name: "read session configuration", BuildRequest: protocol.NewGetSessionConfigurationRequest(id), Validator: &etag, Policy: readRecovery}, func(wire protocol.SessionConfiguration) (SessionConfiguration, error) {
		if etag == "" || wire.ID != id {
			return SessionConfiguration{}, fieldError("configuration validator")
		}
		return SessionConfiguration{Value: wire, ETag: etag}, nil
	})
}

func patchSession(ctx context.Context, conn *Connection, id string, params protocol.PatchSessionParams, body any) (SessionConfiguration, error) {
	return requestAs(ctx, conn, operation{Name: "edit session configuration", BuildRequest: protocol.NewPatchSessionRequest(id, &params), Body: body, Policy: authRecovery}, func(change protocol.SessionConfigurationChange) (SessionConfiguration, error) {
		if change.Resource.ETag == "" || change.Resource.Value.ID != id {
			return SessionConfiguration{}, fieldError("configuration change")
		}
		return SessionConfiguration{Value: change.Resource.Value, ETag: change.Resource.ETag, Application: &change.Application, Pending: change.PendingSwitch}, nil
	})
}

// patchCurrentSession is patchSession for a caller that may not have observed
// the session's ETag, as a list row does not: an empty one is read first.
func patchCurrentSession(ctx context.Context, conn *Connection, id string, params protocol.PatchSessionParams, body any) (SessionConfiguration, error) {
	if params.IfMatch == "" {
		configuration, err := GetSessionConfiguration(ctx, conn, id)
		if err != nil {
			return SessionConfiguration{}, err
		}
		params.IfMatch = configuration.ETag
	}
	return patchSession(ctx, conn, id, params, body)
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
	saved, err := patchCurrentSession(ctx, conn, session.ID, protocol.PatchSessionParams{IfMatch: session.ETag}, protocol.SessionPatch{LiveOutput: nullablePatch(mode)})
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
	return patchSession(ctx, conn, id, protocol.PatchSessionParams{IfMatch: etag}, protocol.SessionPatch{Name: protocol.SetNullablePatch(name)})
}

// SetContextWindow sets the tokens a session compacts against, or restores the
// model's window when tokens is nil. An empty etag reads the current one.
func SetContextWindow(ctx context.Context, conn *Connection, id, etag string, tokens *int64) (SessionConfiguration, error) {
	return patchCurrentSession(ctx, conn, id, protocol.PatchSessionParams{IfMatch: etag}, protocol.SessionPatch{ContextWindow: nullablePatch(tokens)})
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
	op := operation{Capability: "history_rewind", Name: "rewind session", BuildRequest: protocol.NewRewindSessionRequest(sessionID), Body: body, Policy: authRecovery}
	if summarize {
		op.Timeout = 5 * time.Minute
	}
	return requestAs(ctx, conn, op, func(wire protocol.RewindResult) (RewindOutcome, error) {
		if wire.ArchiveSessionID == "" {
			return RewindOutcome{}, fieldError("archive_session_id")
		}
		return RewindOutcome{ArchiveSessionID: wire.ArchiveSessionID, Input: value(wire.Input), HasInput: wire.Input != nil, Summary: value(wire.Summary)}, nil
	})
}

func DeleteSession(ctx context.Context, conn *Connection, id string, tree bool, condition SessionCondition) (DeletionResult, error) {
	params := protocol.DeleteSessionParams{Scope: new("leaf"), IfMatch: condition.ETag}
	if tree {
		if condition.FamilyRevision == "" {
			return DeletionResult{}, errors.New("subtree deletion requires the observed family revision")
		}
		params.Scope, params.FamilyRevision = new("subtree"), &condition.FamilyRevision
	}
	return requestAs(ctx, conn, operation{Name: "delete session", BuildRequest: protocol.NewDeleteSessionRequest(id, &params), Policy: authRecovery}, func(wire protocol.SessionDeletion) (DeletionResult, error) {
		if wire.DeletedCount < 0 || wire.RemainingCount < 0 || wire.State != "complete" && wire.State != "partial" || wire.State == "complete" && wire.RemainingCount != 0 {
			return DeletionResult{}, fieldError("deletion counts")
		}
		result := DeletionResult{OK: wire.State == "complete", Deleted: int(wire.DeletedCount), Remaining: int(wire.RemainingCount), State: wire.State, DeletedIDs: wire.DeletedIDs, Truncated: wire.Truncated, Message: fmt.Sprintf("Deleted %d sessions; %d remain.", wire.DeletedCount, wire.RemainingCount)}
		for _, remaining := range wire.Remaining {
			result.Message += " " + remaining.ID + ": " + remaining.Reason.Detail
		}
		if wire.Truncated {
			result.Message += " Individual results are truncated; refresh the session list."
		}
		return result, nil
	})
}

func ListSessions(ctx context.Context, conn *Connection) ([]Session, error) {
	return listSessions(ctx, conn, protocol.ListSessionsParams{Children: new(false)})
}

func listSessions(ctx context.Context, conn *Connection, query protocol.ListSessionsParams) ([]Session, error) {
	result := []Session{}
	total, _ := ctx.Value(totalSink{}).(**TotalCost)
	for page, err := range sessionPages(ctx, conn, &query) {
		if err != nil {
			return nil, err
		}
		if err := fillTotalCost(total, page); err != nil {
			return nil, err
		}
		for _, row := range page.Items {
			result = append(result, summaryValue(row))
		}
	}
	return result, nil
}

func listSessionsOperation(query *protocol.ListSessionsParams) operation {
	return operation{Name: "list sessions", BuildRequest: protocol.NewListSessionsRequest(query), Policy: readRecovery}
}

var checkSessionPage = expect("session ID", func(page protocol.SessionPage) bool {
	return !slices.ContainsFunc(page.Items, func(row protocol.SessionSummary) bool {
		return row.ID == "" || row.RootID == "" || row.Cursor != nil && (!validGeneration(row.Cursor.Generation) || row.Cursor.Sequence < 0)
	})
})

// sessionPages reads the whole collection query names, in the largest pages
// the daemon serves.
func sessionPages(ctx context.Context, conn *Connection, query *protocol.ListSessionsParams) iter.Seq2[protocol.SessionPage, error] {
	query.Limit = new(int64(200))
	return requestPages(ctx, conn, listSessionsOperation(query), &query.Next, func(page protocol.SessionPage) *string { return page.Next }, checkSessionPage)
}

func summaryValue(row protocol.SessionSummary) Session {
	session := sessionValue(protocol.Session{ID: row.ID, Name: row.Name, AutomaticName: row.AutomaticName, Workspace: row.Workspace, Location: row.Location, ParentID: row.ParentID, RootID: row.RootID, Address: row.Address, Depth: row.Depth, Closed: row.Closed, CreatedAt: row.CreatedAt, ActivityAt: row.ActivityAt, ProviderProfile: row.ProviderProfile, Model: row.Model, CyberAccess: row.CyberAccess, Effort: row.Effort, Tier: row.Tier, Status: row.Status, Preview: row.Preview, Preferences: row.Preferences, CurrentProgress: row.CurrentProgress, Activity: row.Activity, Cursor: row.Cursor, Moved: row.Moved, MovePending: row.MovePending, Prompts: row.Prompts, AssistantName: row.AssistantName})
	session.ETag = row.ConfigurationEtag
	session.SessionCostUSD = row.SessionCostUsd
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

func (f SessionFilter) params() protocol.ListSessionsParams {
	return protocol.ListSessionsParams{
		Worktree: f.Worktree, Pinned: f.Pinned, Archived: f.Archived,
		Children: f.Children, Empty: f.Empty,
	}
}

// ListSessionsUnder lists sessions under the filter. With keepPins, pinned
// sessions left out by the saved worktree, children, or empty exclusions come
// too, so a pin never disappears by default.
func ListSessionsUnder(ctx context.Context, conn *Connection, filter SessionFilter, keepPins bool) ([]Session, error) {
	sessions, err := listSessions(ctx, conn, filter.params())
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

// SessionSearch asks the daemon for the sessions Text matches by name, id,
// folder or transcript, under Filter.
type SessionSearch struct {
	Filter SessionFilter
	Text   string
}

// SessionMatches is one page of a search, most recently active first.
type SessionMatches struct {
	// Excerpts holds each session found, by id, with the transcript text that
	// matched; empty when the session matched some other way.
	Excerpts map[string]string
	// Next continues the search, empty after its last page.
	Next string
}

// SearchSessions reads one page of a search, the first when next is empty.
func SearchSessions(ctx context.Context, conn *Connection, search SessionSearch, next string) (SessionMatches, error) {
	query := search.Filter.params()
	query.Search = &search.Text
	query.Limit = new(int64(50))
	query.Next = optionalText(next)
	page, err := requestJSON(ctx, conn, listSessionsOperation(&query), checkSessionPage)
	if err != nil {
		return SessionMatches{}, err
	}
	matches := SessionMatches{Excerpts: make(map[string]string, len(page.Items)), Next: value(page.Next)}
	for _, row := range page.Items {
		matches.Excerpts[row.ID] = value(row.SearchMatch)
	}
	return matches, nil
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
		event, kind, err := decodeAgentEvent(raw)
		if err != nil {
			return nil, nil, err
		}
		kinds = append(kinds, kind)
		if event != nil {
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

var agentEventDecoders = map[string]func(json.RawMessage) (*AgentEvent, error){
	"ready":      eventOf(func(protocol.CollectionReadyEvent) (*AgentEvent, error) { return &AgentEvent{}, nil }),
	"reset":      eventOf(agentResetEvent),
	"overflow":   eventOf(func(protocol.CollectionOverflowEvent) (*AgentEvent, error) { return &AgentEvent{}, nil }),
	"activity":   eventOf(agentActivityEvent),
	"mail":       eventOf(agentMailEvent),
	"invalidate": eventOf(agentInvalidateEvent),
	"failure": eventOf(func(event protocol.FailureEvent) (*AgentEvent, error) {
		return nil, streamFailure(StreamTerminal, &APIError{Code: event.Data.Code, Message: event.Data.Detail})
	}),
}

func decodeAgentEvent(raw json.RawMessage) (*AgentEvent, string, error) {
	var envelope struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := decodeRequired(raw, &envelope, "type", "data"); err != nil {
		return nil, "", err
	}
	if envelope.Type == "" || envelope.Data == nil || string(envelope.Data) == "null" {
		return nil, "", fieldError("collection event")
	}
	decode, ok := agentEventDecoders[envelope.Type]
	if !ok {
		return nil, envelope.Type, nil
	}
	event, err := decode(raw)
	if err != nil {
		return nil, "", err
	}
	event.Type = AgentEventType(envelope.Type)
	return event, envelope.Type, nil
}

func agentResetEvent(event protocol.CollectionResetEvent) (*AgentEvent, error) {
	if ResetReason(event.Data.Reason) != ResetInitial {
		return nil, fieldError("collection reset")
	}
	return &AgentEvent{}, nil
}

func agentMailEvent(event protocol.CollectionMailEvent) (*AgentEvent, error) {
	mail := event.Data
	return &AgentEvent{MailID: mail.MailID, From: value(mail.SenderSessionID), To: mail.ReceiverSessionID, FromName: value(mail.SenderLabel), Kind: mail.Kind, Bytes: int(mail.Bytes)}, nil
}

func agentInvalidateEvent(event protocol.CollectionInvalidateEvent) (*AgentEvent, error) {
	return &AgentEvent{SessionIDs: event.Data.SessionIDs, ScopeDirty: event.Data.ScopeDirty}, nil
}

func agentActivityEvent(event protocol.ActivityEvent) (*AgentEvent, error) {
	data := event.Data
	if data.SessionID == "" || !validGeneration(data.Cursor.Generation) || data.Cursor.Sequence < 0 || len(data.CurrentProgress) > maxActiveToolProgress {
		return nil, fieldError("collection activity")
	}
	if err := validateSessionStatus(data.Status); err != nil {
		return nil, err
	}
	if err := validateActivity(data.Activity); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, progress := range data.CurrentProgress {
		if seen[progress.CallID] {
			return nil, fieldError("duplicate collection progress")
		}
		seen[progress.CallID] = true
	}
	if err := checkProgress(data.CurrentProgress); err != nil {
		return nil, fieldError("collection progress")
	}
	status := statusValue(data.Status, protocol.Kernel{})
	return &AgentEvent{Session: data.SessionID, Cursor: &data.Cursor, Status: &status, Running: status.Running, Activity: &data.Activity, CurrentProgress: data.CurrentProgress}, nil
}

func GetAgents(ctx context.Context, conn *Connection, id string) (AgentsSnapshot, error) {
	selected, err := GetSession(ctx, conn, id)
	if err != nil {
		return AgentsSnapshot{}, err
	}
	params := protocol.ListSessionsParams{FamilyID: &selected.RootID, Limit: new(int64(200))}
	result := AgentsSnapshot{Root: selected.RootID, Nodes: []AgentNode{}}
	op := operation{Name: "read session family", BuildRequest: protocol.NewListSessionsRequest(&params), Policy: readRecovery}
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.SessionPage) *string { return page.Next },
		expect("family", func(page protocol.SessionPage) bool { return page.Family != nil })) {
		if err != nil {
			return result, err
		}
		if result.FamilyRevision != "" && page.Family.Revision != result.FamilyRevision {
			return result, &APIError{StatusCode: 409, Code: "family_changed", Message: "family changed while paging; refresh it"}
		}
		result.FamilyRevision = page.Family.Revision
		for _, row := range page.Items {
			session := summaryValue(row)
			session.FamilyRevision = result.FamilyRevision
			if checkProgress(row.CurrentProgress) != nil {
				return result, fieldError("family progress")
			}
			result.Nodes = append(result.Nodes, AgentNode{Parent: row.ParentID, Address: row.Address, Session: session, Name: session.Title, Depth: session.Depth, Running: session.Status.Running, Closed: session.Closed, Cursor: row.Cursor, Activity: row.Activity, CurrentProgress: row.CurrentProgress})
		}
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
	read, err := requestJSON(ctx, c.conn, operation{Name: "read session status", BuildRequest: protocol.NewGetSessionStatusRequest(c.agentID), Policy: readRecovery},
		expect("session ID", func(read protocol.SessionStatusRead) bool { return read.ID == c.agentID }),
		func(read protocol.SessionStatusRead) error { return validateSessionStatus(read.Status) })
	if err != nil {
		return AgentStatus{}, nil, err
	}
	return statusValue(read.Status, read.Kernel), sortedGlances(read.Glances), nil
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
	return requestJSON(ctx, c.conn, operation{Name: "read ACP plan", BuildRequest: protocol.NewGetACPPlanRequest(c.agentID), Policy: readRecovery}, expect("ACP plan items", func(plan protocol.ACPPlan) bool { return len(plan.Items) <= 100 }))
}

// GetSessionTree reads a page of the checkpoints after a position, and the
// position the next page starts after when there is one.
func GetSessionTree(ctx context.Context, conn *Connection, id string, after, limit int64) ([]protocol.Checkpoint, *int64, error) {
	params := protocol.GetHistoryParams{View: new("checkpoints"), Limit: new(min(max(limit, 1), 200))}
	if after > 0 {
		params.After = &after
	}
	page, err := requestJSON(ctx, conn, operation{Name: "read checkpoints", BuildRequest: protocol.NewGetHistoryRequest(id, &params), Policy: readRecovery}, expect("checkpoint", func(page protocol.CheckpointPage) bool {
		previous := after
		for _, row := range page.Items {
			if row.CheckpointID == "" || row.Position <= previous {
				return false
			}
			previous = row.Position
		}
		return page.Newer == nil || len(page.Items) > 0
	}))
	if err != nil || page.Newer == nil {
		return page.Items, nil, err
	}
	return page.Items, &page.Items[len(page.Items)-1].Position, nil
}

type FolderList struct {
	Path, Home string
	Entries    []FolderEntry
}

type FolderEntry struct {
	Name string
	// VCS is "jj", "git", or empty when the folder is no repository root.
	VCS      string
	Modified int64 // Unix seconds; zero means unknown.
	Hidden   bool
}

// Repo is the repository a folder is in. Fields whose command failed are
// empty; Kind and Root are always there.
type Repo struct {
	Bookmark                           *Bookmark
	Changed                            *int
	Touched                            *int64 // Unix seconds, when observed.
	Kind, Root, Branch, Commit, Change string
}

type Bookmark struct {
	Name  string
	Ahead int
}

// FolderPreview is what a folder holds, with its repository decoded.
type FolderPreview struct {
	Repo     *Repo
	Contents protocol.WorkspacePreview
}

type HostStatus struct {
	Host, State, Detail, Step, OS, Arch, Home, ControlPath string
}

// KnownHost is a host worth offering: one sessions worked on ("recent"), or
// a Host entry of the daemon's ssh config ("config"). State is the cached
// probe's, empty when there is none.
type KnownHost struct{ Host, Label, Source, State string }

func workspaceDirectory(ctx context.Context, conn *Connection, location string, preview bool) (protocol.WorkspaceDirectory, error) {
	params := protocol.GetWorkspacesParams{Location: &location, Limit: new(int64(200))}
	if preview {
		params.Include = new("preview")
	}
	var result protocol.WorkspaceDirectory
	op := operation{Capability: "workspace_browsing", Name: "browse workspace", BuildRequest: protocol.NewGetWorkspacesRequest(&params), Policy: readRecovery}
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.WorkspaceDirectory) *string { return page.Next }) {
		switch {
		case err != nil:
			return result, err
		case result.Directory == "":
			result = page
		case result.Directory != page.Directory:
			return result, fieldError("workspace page")
		default:
			result.Items = append(result.Items, page.Items...)
		}
	}
	return result, nil
}

func ListFolders(ctx context.Context, conn *Connection, path string) (FolderList, error) {
	w, err := workspaceDirectory(ctx, conn, path, false)
	result := FolderList{Path: w.Directory, Home: value(w.Home), Entries: []FolderEntry{}}
	for _, row := range w.Items {
		result.Entries = append(result.Entries, FolderEntry{Name: row.Name, VCS: value(row.Vcs), Modified: value(timestampSeconds(value(row.ModifiedAt))), Hidden: row.Hidden})
	}
	return result, err
}

func folderRepo(facts json.RawMessage) (*Repo, error) {
	var kind struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(facts, &kind); err != nil {
		return nil, err
	}
	switch kind.Kind {
	case "git":
		var r protocol.GitFacts
		err := decodeRequired(facts, &r)
		return &Repo{Kind: r.Kind, Root: r.Root, Branch: value(r.Branch), Commit: value(r.Revision), Changed: intPointer(r.Changed), Touched: timestampSeconds(value(r.TouchedAt))}, err
	case "jj":
		var r protocol.JJFacts
		err := decodeRequired(facts, &r)
		repo := &Repo{Kind: r.Kind, Root: r.Root, Change: value(r.ChangeID), Commit: value(r.Revision), Changed: intPointer(r.Changed), Touched: timestampSeconds(value(r.TouchedAt))}
		if r.Bookmark != nil {
			repo.Bookmark = &Bookmark{Name: r.Bookmark.Name, Ahead: int(r.Bookmark.Ahead)}
		}
		return repo, err
	}
	return nil, fieldError("repository kind")
}

func PreviewFolder(ctx context.Context, conn *Connection, path string) (FolderPreview, error) {
	w, err := workspaceDirectory(ctx, conn, path, true)
	if err != nil {
		return FolderPreview{}, err
	}
	if w.Preview == nil {
		return FolderPreview{}, fieldError("workspace preview")
	}
	preview := FolderPreview{Contents: *w.Preview}
	if facts := w.Preview.Repository; len(facts) > 0 && string(facts) != "null" {
		if preview.Repo, err = folderRepo(facts); err != nil {
			return FolderPreview{}, err
		}
	}
	return preview, nil
}

func FolderRepo(ctx context.Context, conn *Connection, path string) (*Repo, error) {
	preview, err := PreviewFolder(ctx, conn, path)
	return preview.Repo, err
}

func MoveSession(ctx context.Context, conn *Connection, id, workspace string, condition SessionCondition) (Session, error) {
	body := protocol.SessionPatch{Workspace: protocol.SetPatch(workspace), FamilyRevision: protocol.SetPatch(condition.FamilyRevision)}
	change, err := requestJSON[protocol.SessionConfigurationChange](ctx, conn, operation{Name: "move session workspace", BuildRequest: protocol.NewPatchSessionRequest(id, &protocol.PatchSessionParams{IfMatch: condition.ETag}), Body: body, Policy: noRecovery})
	return Session{ID: change.Resource.Value.ID, ETag: change.Resource.ETag, Workspace: change.Resource.Value.Workspace}, err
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
	op := operation{Capability: "host_probes", Name: "list hosts", BuildRequest: protocol.NewListHostsRequest(&params), Policy: readRecovery}
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.HostPage) *string { return page.Next }) {
		if err != nil {
			return nil, err
		}
		result = append(result, page.Items...)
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

// hostProbeTimeout covers a whole probe: starting it and following it.
const hostProbeTimeout = 90 * time.Second

func WarmHost(ctx context.Context, conn *Connection, host string) (HostStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, hostProbeTimeout)
	defer cancel()
	probe, err := requestJSON(ctx, conn, operation{Capability: "host_probes", Name: "probe host", BuildRequest: protocol.NewProbeHostRequest(host), Body: struct{}{}, Policy: noRecovery, Timeout: hostProbeTimeout, Statuses: []int{http.StatusAccepted}},
		expect("host probe target", func(probe protocol.Host) bool { return probe.Target == host }))
	if err != nil {
		return HostStatus{}, err
	}
	status := hostValue(probe)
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
	id, err := NewID()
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
	handle.operation = operation{Name: "admit ACP input", Body: json.RawMessage(payload), Policy: receiptRecovery, Handle: handle, Statuses: []int{http.StatusAccepted}, BuildRequest: protocol.NewPutInputRequest(session, id, &protocol.PutInputParams{AlbedoAttachmentToken: &token})}
	return handle, nil
}

// CreateACPSession replays the exact creation request when its acknowledgement is lost.
func CreateACPSession(ctx context.Context, conn *Connection, token string, request protocol.ACPSessionRequest) (string, error) {
	id, err := NewID()
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	handle := &OperationHandle{id: id, kind: "creation", sessionID: id}
	handle.operation = operation{Name: "create ACP session", Body: json.RawMessage(payload), Handle: handle, Policy: receiptRecovery, Statuses: []int{http.StatusOK, http.StatusCreated}, BuildRequest: protocol.NewCreateSessionRequest(id, &protocol.CreateSessionParams{IfNoneMatch: "*", AlbedoAttachmentToken: &token})}
	for range 2 {
		err = requestDone(ctx, conn, handle.operation)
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
	return requestJSON[protocol.ACPAttachment](ctx, conn, operation{Name: "attach ACP", Body: request, Policy: noRecovery, BuildRequest: protocol.NewAttachACPSessionRequest(id, &protocol.AttachACPSessionParams{AlbedoAttachmentToken: token})})
}

func RenewACP(ctx context.Context, conn *Connection, id, token string) error {
	return requestDone(ctx, conn, operation{Name: "renew ACP", Body: struct{}{}, Policy: noRecovery, BuildRequest: protocol.NewRenewACPSessionRequest(id, &protocol.RenewACPSessionParams{AlbedoAttachmentToken: token})})
}

func ReleaseACP(ctx context.Context, conn *Connection, id, token string) error {
	err := requestDone(ctx, conn, operation{Name: "release ACP", Policy: noRecovery, BuildRequest: protocol.NewReleaseACPSessionRequest(id, &protocol.ReleaseACPSessionParams{AlbedoAttachmentToken: token})})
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
	params := &protocol.CancelInputParams{AlbedoAttachmentToken: optionalText(token)}
	return requestJSON(ctx, c.conn, operation{Name: "cancel input", Body: struct{}{}, Policy: noRecovery, BuildRequest: protocol.NewCancelInputRequest(c.agentID, id, params)}, func(result protocol.InputCancellation) error {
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
	return requestJSON[protocol.SessionPage](ctx, conn, operation{Name: "list ACP sessions", Policy: readRecovery, BuildRequest: protocol.NewListSessionsRequest(&params)})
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
	events, err := readHistoryEvents(ctx, conn, session, rows)
	if err != nil {
		return nil, cursor, err
	}
	return events, next, nil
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

type TierOption = protocol.Tier

type TierResult struct {
	Session, Default, Source, Status, Detail, Message, ETag string
	Available                                               []TierOption
	Pending                                                 *PendingSwitch
}

func ReadTier(ctx context.Context, conn *Connection, session Session) (TierResult, error) {
	wire, err := requestJSON[protocol.SessionTier](ctx, conn, operation{Name: "read session tier", BuildRequest: protocol.NewGetSessionTierRequest(session.ID), Policy: readRecovery})
	if err != nil {
		return TierResult{}, err
	}
	result := TierResult{
		Session:   value(wire.Tier),
		Default:   value(wire.Support.Default),
		Source:    value(wire.Support.Source),
		Status:    wire.Support.Status,
		Detail:    value(wire.Support.Detail),
		Message:   wire.Message,
		Available: wire.Support.List,
		ETag:      session.ETag,
	}
	return result, nil
}

func SelectTier(ctx context.Context, conn *Connection, session Session, raw string) (TierResult, error) {
	choice := strings.TrimSpace(raw)
	var tier *string
	switch strings.ToLower(choice) {
	case "", "default", "reset", "off":
	default:
		tier = &choice
	}
	saved, err := patchCurrentSession(ctx, conn, session.ID, protocol.PatchSessionParams{IfMatch: session.ETag}, protocol.SessionPatch{Tier: nullablePatch(tier)})
	if err != nil {
		return TierResult{}, err
	}
	waits := saved.Pending != nil && saved.Pending.Tier != nil
	return TierResult{Session: value(saved.Value.Tier), Message: savedMessage("Tier", waits), ETag: saved.ETag, Pending: saved.Pending}, nil
}
