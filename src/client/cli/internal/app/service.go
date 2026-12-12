// Package app owns daemon-backed workflows without terminal interaction or rendering.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"albedo/cli/internal/daemon"
)

// Service obtains connections only when an operation needs one.
type Service struct {
	Connect  func(context.Context) (*daemon.Connection, error)
	Existing func(context.Context) (*daemon.Connection, error)
}
type OpenOptions struct {
	CyberAccess          *string
	SessionID, Workspace string
	Fresh, Terminal      bool
	Latest               bool
}
type PreparedOpen struct {
	Connection    *daemon.Connection
	Settings      daemon.Settings
	Selected      *daemon.Session
	Workspace     string
	Sessions      []daemon.Session
	LoginRequired bool
}

// absoluteWorkspace resolves a local workspace against the current
// directory; a location on another host is the daemon's to read.
func absoluteWorkspace(workspace string) string {
	if host, _ := daemon.SplitLocation(workspace); host != "" {
		return workspace
	}
	if abs, err := filepath.Abs(workspace); err == nil {
		return abs
	}
	return workspace
}

func (s *Service) PrepareOpen(ctx context.Context, options OpenOptions) (PreparedOpen, error) {
	absWorkspace := absoluteWorkspace(options.Workspace)

	conn, err := s.Connect(ctx)
	if err != nil {
		return PreparedOpen{}, err
	}
	sessions, err := daemon.ListSessions(ctx, conn)
	if err != nil {
		return PreparedOpen{}, err
	}
	selectedID, err := resolveOptionalSessionID(options.SessionID, sessions)
	if err != nil {
		return PreparedOpen{}, err
	}
	if selectedID == "" && options.Latest {
		if session, found := latestSessionIn(sessions, absWorkspace); found {
			selectedID = session.ID
		}
	}
	settings, err := daemon.GetSettings(ctx, conn)
	if err != nil {
		return PreparedOpen{}, err
	}
	configured := settings.Profiles.Active != ""
	if !configured && (!options.Terminal || accessValue(options.CyberAccess) == "daybreak_blue") {
		return PreparedOpen{}, errors.New("no model provider is configured; run albedo login in a terminal to set one up")
	}

	if options.Latest && selectedID == "" && configured {
		return PreparedOpen{}, fmt.Errorf("no session has run in %s; run albedo new to start one", absWorkspace)
	}

	sessions, initial, err := selectInitialSession(ctx, conn, options, absWorkspace, selectedID, configured, sessions)
	if err != nil {
		return PreparedOpen{}, err
	}
	return PreparedOpen{
		Connection:    conn,
		Settings:      settings,
		Sessions:      sessions,
		Selected:      initial,
		Workspace:     absWorkspace,
		LoginRequired: !configured,
	}, nil
}

func resolveOptionalSessionID(id string, sessions []daemon.Session) (string, error) {
	if id == "" {
		return "", nil
	}
	return resolveSessionID(id, sessions)
}

func selectInitialSession(
	ctx context.Context,
	conn *daemon.Connection,
	options OpenOptions,
	absWorkspace, selectedID string,
	configured bool,
	sessions []daemon.Session,
) ([]daemon.Session, *daemon.Session, error) {
	var initial *daemon.Session
	switch {
	case selectedID != "":
		captured, err := daemon.GetSession(ctx, conn, selectedID)
		if err != nil {
			return nil, nil, sessionLookupError(options.SessionID, err)
		}
		initial = &captured
	case configured && (options.Fresh || len(sessions) == 0):
		created, err := daemon.CreateSession(ctx, conn, daemon.CreateSessionRequest{
			Workspace:   absWorkspace,
			CyberAccess: accessValue(options.CyberAccess),
		})
		if err != nil {
			return nil, nil, err
		}
		initial = &created
	default:
		return sessions, nil, nil
	}
	return upsertSession(sessions, *initial), initial, nil
}

func upsertSession(sessions []daemon.Session, session daemon.Session) []daemon.Session {
	if i := slices.IndexFunc(sessions, func(existing daemon.Session) bool { return existing.ID == session.ID }); i >= 0 {
		sessions[i] = session
		return sessions
	}
	return append([]daemon.Session{session}, sessions...)
}

func (s *Service) RootSessions(ctx context.Context) ([]daemon.Session, error) {
	conn, err := s.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return daemon.ListSessions(ctx, conn)
}

// resolveSessionID addresses full IDs directly and expands prefixes against roots.
func resolveSessionID(id string, sessions []daemon.Session) (string, error) {
	if IsFullSessionID(id) {
		return id, nil
	}
	selectedIndex, matchCount := -1, 0
	for i := range sessions {
		if sessions[i].ID == id {
			return sessions[i].ID, nil
		}
		if strings.HasPrefix(sessions[i].ID, id) {
			selectedIndex = i
			matchCount++
		}
	}
	switch matchCount {
	case 0:
		return "", noSessionMatch(id)
	case 1:
		return sessions[selectedIndex].ID, nil
	default:
		return "", fmt.Errorf("more than one session ID starts with %q; use a longer ID or run albedo sessions to find it", id)
	}
}

// latestSessionIn is the session with the newest observed activity in
// workspace, which is what `resume` reopens without an ID. The daemon lists
// sessions newest first, so an earlier entry wins a tie, including the all-nil
// activity of sessions with no reply yet.
func latestSessionIn(sessions []daemon.Session, workspace string) (daemon.Session, bool) {
	var latest daemon.Session
	found := false
	for _, session := range sessions {
		if session.Archived || session.Workspace != workspace {
			continue
		}
		if !found || activityAt(session) > activityAt(latest) {
			latest, found = session, true
		}
	}
	return latest, found
}

func activityAt(session daemon.Session) int64 {
	if session.LastAssistantAt == nil {
		return 0
	}
	return *session.LastAssistantAt
}

// The UUIDv7 shape in the daemon's operation validator and OpenAPI schema.
var fullSessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// IsFullSessionID reports whether resume can address the session without a prefix lookup.
func IsFullSessionID(id string) bool { return fullSessionID.MatchString(id) }

func noSessionMatch(id string) error {
	return fmt.Errorf("no session matches %q; run albedo sessions to see the available sessions", id)
}

func sessionLookupError(id string, err error) error {
	if problem, ok := errors.AsType[*daemon.APIError](err); ok && problem.StatusCode == http.StatusNotFound && IsFullSessionID(id) {
		return noSessionMatch(id)
	}
	return err
}

// resolveSession validates full IDs directly and lists roots only for prefixes.
func resolveSession(ctx context.Context, conn *daemon.Connection, id string) (string, error) {
	var sessions []daemon.Session
	if !IsFullSessionID(id) {
		var err error
		sessions, err = daemon.ListSessions(ctx, conn)
		if err != nil {
			return "", err
		}
	}
	resolved, err := resolveSessionID(id, sessions)
	if err != nil {
		return "", err
	}
	if IsFullSessionID(id) {
		configuration, err := daemon.GetSessionConfiguration(ctx, conn, resolved)
		return configuration.Value.ID, sessionLookupError(id, err)
	}
	return resolved, nil
}

func (s *Service) Send(ctx context.Context, id, prompt string) (daemon.SendResult, error) {
	conn, err := s.Connect(ctx)
	if err != nil {
		return daemon.SendResult{}, err
	}
	id, err = resolveSession(ctx, conn, id)
	if err != nil {
		return daemon.SendResult{}, err
	}
	return daemon.Submit(ctx, conn, id, daemon.SubmissionRequest{Content: &prompt})
}

type InterruptionResult struct {
	Interrupted bool `json:"interrupted"`
}

func (s *Service) Stop(ctx context.Context, id string) (InterruptionResult, error) {
	conn, err := s.Connect(ctx)
	if err != nil {
		return InterruptionResult{}, err
	}
	id, err = resolveSession(ctx, conn, id)
	if err != nil {
		return InterruptionResult{}, err
	}
	interrupted, err := daemon.InterruptSession(ctx, conn, id)
	return InterruptionResult{Interrupted: interrupted}, err
}

func (s *Service) DeleteSessions(ctx context.Context, ids []string) error {
	conn, err := s.Connect(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		configuration, err := daemon.GetSessionConfiguration(ctx, conn, id)
		if err != nil {
			return err
		}
		result, err := daemon.DeleteSession(ctx, conn, id, false, daemon.SessionCondition{ETag: configuration.ETag})
		if err != nil {
			return err
		}
		if !result.OK {
			return errors.New(result.Message)
		}
	}
	return nil
}

func (s *Service) StopDaemon(ctx context.Context, stopKernels bool) error {
	conn, err := s.Existing(ctx)
	if err != nil || conn == nil {
		return err
	}
	if err := daemon.StopDaemon(ctx, conn, stopKernels); err != nil {
		return err
	}
	return daemon.WaitForExit(ctx, conn.Snapshot().Pid)
}

func (s *Service) PrepareLogin(ctx context.Context) (PreparedOpen, error) {
	conn, err := s.Connect(ctx)
	if err != nil {
		return PreparedOpen{}, err
	}
	settings, err := daemon.GetSettings(ctx, conn)
	return PreparedOpen{Connection: conn, Settings: settings}, err
}
