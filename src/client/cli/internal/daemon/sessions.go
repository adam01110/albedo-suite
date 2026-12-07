package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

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
type ForkRequest struct{ Checkpoint string }
type Session struct {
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
		if value(source.Workspace) == string(persona.Workspace) {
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
	session := Session{ID: wire.ID, Title: wire.Name, AutomaticTitle: wire.AutomaticName, Cursor: wire.Cursor, LastAssistantAt: timestampSeconds(value(wire.ActivityAt)), CreatedAt: timestampMilliseconds(value(wire.CreatedAt)), ActivityAt: timestampMilliseconds(value(wire.ActivityAt)), TranscriptCount: int(wire.Preview.TranscriptCount), Workspace: wire.Workspace, Location: location, Model: value(wire.Model), AssistantName: value(wire.AssistantName), Prompts: wire.Prompts, CyberAccess: value(wire.CyberAccess), Effort: value(wire.Effort), Fast: wire.Fast, ContextWindow: wire.ConfigurationResource.Value.ContextWindow, Provider: value(wire.ProviderProfile), ETag: wire.ConfigurationResource.ETag, FamilyRevision: wire.FamilyRevision, ParentID: wire.ParentID, RootID: wire.RootID, Depth: int(wire.Depth), Closed: wire.Closed, Pinned: wire.Preferences.Pinned, Archived: wire.Preferences.Archived, Opens: int(wire.Preferences.Opens), Status: capturedStatus(wire), wire: wire}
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
	slices.SortFunc(values, func(first, second PageGlance) int {
		return strings.Compare(glanceOrder(first.Title), glanceOrder(second.Title))
	})
	return values
}

// glanceOrder sorts glances by title, except that the mcp list follows skills.
func glanceOrder(title string) string {
	if title == "mcp" {
		return "skills\x00mcp"
	}
	return title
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
	if wire.ID == "" || wire.RootID == "" || wire.Cursor == nil || !validGeneration(wire.Cursor.Generation) || wire.Cursor.Sequence < 0 || wire.ConfigurationResource.ETag == "" || wire.History.Items == nil || wire.ActiveOutput == nil {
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

type SessionCondition struct{ ETag, FamilyRevision string }
type SessionConfiguration struct {
	Value       protocol.SessionConfiguration
	ETag        string
	Application *protocol.ConfigurationApplication
}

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
	body := protocol.RewindRequest{CheckpointID: protocol.ID(checkpointID)}
	if summarize {
		body.Summary = &struct {
			Instructions *string `json:"instructions,omitempty" nullable:"true"`
		}{}
	}
	var result RewindOutcome
	op := operation{Capability: "history_rewind", Name: "rewind session", BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
		return protocol.NewRewindSessionRequest(base, protocol.ID(sessionID), body)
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
		result.ArchiveSessionID = string(wire.ArchiveSessionID)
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
		if err := decodeRequired(data, &wire); err != nil {
			return err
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
	return listSessions(ctx, conn, protocol.ListSessionsParams{Scope: new("roots")})
}

// TotalCost is the estimated USD of every stored session, archived and child
// sessions included. Partial means sessions with unpriced requests are left out.
type TotalCost struct {
	USD     float64
	Partial bool
}

// totalSink is the context key of the **TotalCost a listing fills from the
// first page that reports one, so filtered listings carry it unchanged.
type totalSink struct{}

// ListSessionsUnderWithTotal is ListSessionsUnder with the daemon's
// all-session cost estimate; nil when the daemon does not report it.
func ListSessionsUnderWithTotal(ctx context.Context, conn *Connection, filter SessionFilter, keepPins bool) ([]Session, *TotalCost, error) {
	var total *TotalCost
	sessions, err := ListSessionsUnder(context.WithValue(ctx, totalSink{}, &total), conn, filter, keepPins)
	if err != nil {
		return nil, nil, err
	}
	return sessions, total, nil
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
		if page.TotalCost != nil {
			if page.TotalCost.Usd < 0 {
				return fieldError("total cost")
			}
			if total != nil && *total == nil {
				*total = &TotalCost{USD: page.TotalCost.Usd, Partial: page.TotalCost.Partial}
			}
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

// PreviewHistory reads a session's newest entries from its stored history.
// Unlike GetSessionPreview it never loads the session in the daemon.
func PreviewHistory(ctx context.Context, conn *Connection, id string, limit int) (SessionPreview, error) {
	wire, err := readHistory(ctx, conn, id, protocol.GetHistoryParams{Limit: new(int64(min(200, max(1, limit))))})
	if err != nil {
		return SessionPreview{}, err
	}
	items, err := previewItems(ctx, conn, id, wire.Items)
	return SessionPreview{Items: items}, err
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
	session.ETag = value(row.ConfigurationEtag)
	return session
}
func ListAllSessions(ctx context.Context, conn *Connection) ([]Session, error) {
	return listSessions(ctx, conn, protocol.ListSessionsParams{Scope: new("all")})
}

func capturedStatus(w protocol.Session) AgentStatus {
	status := statusValue(w.Status, w.Kernel)
	status.InputOrder = w.InputOrder
	return status
}
