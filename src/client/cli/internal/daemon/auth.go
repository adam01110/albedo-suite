package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"albedo/cli/internal/config"
	"albedo/cli/internal/daemon/protocol"
)

type SignIn struct {
	Provider, Label, Detail, Protocol, Kind string
	Flows                                   []string
	Fields                                  []FormField
	Terms                                   *Terms
}

// Terms is a provider's warning that its sign-in breaks its terms outside its
// own apps. ID is the notice id its dismissal is saved under.
type Terms struct {
	ID, About, Headline string
	Paragraphs          []string
}
type Account struct {
	Endpoint                                                *string
	Provider, ID, Label, Detail, Kind, Source, LimitedUntil string
	// Email and Plan are what the provider reported for a sign-in; empty
	// when it reported nothing.
	Email, Plan        string
	RotatedByProfiles  []string
	SelectedByProfiles []string
	Selected           bool
	// NeedsSignIn marks a saved sign-in the provider no longer accepts; it
	// works again after signing in again.
	NeedsSignIn bool
	// Disabled marks a saved account switched off by the user: it stays
	// signed in, but no rotation or pin uses it until it is enabled again.
	Disabled bool
}
type SignIns struct {
	Logins   []SignIn
	Accounts []Account
}
type (
	StartedSignIn struct{ ID, URL, ETag string }
	SignInStatus  struct {
		State, Message, ETag, Instructions, URL, Provider string
		Accounts                                          []Account
	}
)

func accountValue(w protocol.Account) Account {
	return Account{Provider: w.Provider, ID: w.ID, Label: w.Label, Detail: w.Detail, Kind: w.Kind, Source: w.Source, Endpoint: w.Endpoint, LimitedUntil: value(w.LimitedUntil), Email: value(w.Email), Plan: value(w.Plan), NeedsSignIn: w.NeedsSignIn, Disabled: w.Enabled != nil && !*w.Enabled, RotatedByProfiles: idsToStrings(w.RotatedByProfiles), Selected: len(w.SelectedByProfiles) > 0, SelectedByProfiles: idsToStrings(w.SelectedByProfiles)}
}

func idsToStrings(ids []protocol.ID) []string {
	if len(ids) == 0 {
		return nil
	}
	result := make([]string, len(ids))
	copy(result, ids)
	return result
}

// PutKeyAccount stores a key under a client-generated UUIDv7.
func PutKeyAccount(ctx context.Context, conn *Connection, provider, endpoint, key, label string) (Account, error) {
	id, err := operationID()
	if err != nil {
		return Account{}, err
	}
	body := protocol.KeyAccountRequest{Provider: provider, APIKey: &key, Endpoint: endpoint, Label: optionalText(label)}
	var result Account
	err = executeMutation(ctx, conn, operation{Capability: "provider_auth", Name: "save API key", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewPutKeyAccountRequestWithBody(base, id, "application/json", body)
	}, Body: body, Policy: noRecovery}, []int{200, 201}, func(data []byte, _ int) error {
		var wire protocol.Account
		if decodeErr := decodeRequired(data, &wire); decodeErr != nil {
			return decodeErr
		}
		result = accountValue(wire)
		return nil
	})
	return result, err
}

// RenameAccount changes a saved account label; the daemon rejects env accounts.
func RenameAccount(ctx context.Context, conn *Connection, id, label string) (Account, error) {
	var result Account
	err := executeMutation(ctx, conn, operation{Capability: "provider_auth", Name: "rename provider account", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewPatchAccountRequestWithBody(base, id, "application/merge-patch+json", body)
	}, Body: protocol.AccountPatch{Label: protocol.SetPatch(label)}, Policy: noRecovery}, []int{200}, func(data []byte, _ int) error {
		var wire protocol.Account
		if err := decodeRequired(data, &wire); err != nil {
			return err
		}
		result = accountValue(wire)
		return nil
	})
	return result, err
}

// SetAccountEnabled switches one saved account on or off without signing it
// out; the daemon rejects environment accounts and tool sign-ins.
func SetAccountEnabled(ctx context.Context, conn *Connection, id string, enabled bool) (Account, error) {
	var result Account
	err := executeMutation(ctx, conn, operation{Capability: "provider_auth", Name: "toggle provider account", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewPatchAccountRequestWithBody(base, id, "application/merge-patch+json", body)
	}, Body: protocol.AccountPatch{Enabled: protocol.SetPatch(enabled)}, Policy: noRecovery}, []int{200}, func(data []byte, _ int) error {
		var wire protocol.Account
		if err := decodeRequired(data, &wire); err != nil {
			return err
		}
		result = accountValue(wire)
		return nil
	})
	return result, err
}

func SignInList(ctx context.Context, conn *Connection) (SignIns, error) {
	var result SignIns
	err := executeRead(ctx, conn, operation{Capability: "provider_auth", Name: "list provider accounts", BuildRequest: func(base string, body io.Reader) (*http.Request, error) { return protocol.NewGetAuthRequest(base) }, Policy: readRecovery}, func(data []byte) error {
		var w protocol.Auth
		if err := json.Unmarshal(data, &w); err != nil {
			return err
		}
		if w.Providers == nil || w.Accounts == nil {
			return fieldError("auth")
		}
		result = SignIns{Logins: []SignIn{}, Accounts: []Account{}}
		for _, p := range w.Providers {
			login := SignIn{Provider: p.ID, Label: p.Label, Detail: p.Detail, Kind: p.Kind, Flows: p.Flows, Fields: p.Fields}
			if t := p.Terms; t != nil {
				login.Terms = &Terms{ID: t.ID, About: t.About, Headline: t.Headline, Paragraphs: t.Paragraphs}
			}
			result.Logins = append(result.Logins, login)
		}
		for _, a := range w.Accounts {
			result.Accounts = append(result.Accounts, accountValue(a))
		}
		return nil
	})
	return result, err
}

func loginValue(w protocol.Login, etag string) (SignInStatus, error) {
	if w.ID == "" || etag == "" || w.Accounts == nil {
		return SignInStatus{}, fieldError("login")
	}
	switch w.State {
	// "confirming" is the Zed browser sign-in's identity confirmation, which
	// the daemon publishes before the account is saved.
	case "waiting", "exchanging", "confirming", "complete", "failed", "cancelled", "expired":
	default:
		return SignInStatus{}, fieldError("login state")
	}
	if urlText := value(w.URL); urlText != "" {
		parsed, err := url.Parse(urlText)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return SignInStatus{}, fieldError("login URL")
		}
	}
	r := SignInStatus{State: w.State, Message: w.Progress, ETag: etag, Instructions: value(w.Instructions), URL: value(w.URL), Provider: w.Provider, Accounts: []Account{}}
	if w.Failure != nil {
		r.Message = w.Failure.Detail
	}
	for _, a := range w.Accounts {
		r.Accounts = append(r.Accounts, accountValue(a))
	}
	return r, nil
}

// signInTimeout outlasts the daemon's own 60 s wait for its sign-in owner, so a
// busy owner reads as the daemon's timeout, not the client's.
const signInTimeout = 70 * time.Second

// StartSignInWithID retains the same admitted intent when a transport failure is retried.
func StartSignInWithID(ctx context.Context, conn *Connection, id, provider, flow string, values map[string]json.RawMessage) (StartedSignIn, error) {
	result := StartedSignIn{ID: id}
	body := protocol.LoginRequest{Provider: provider, Flow: optionalText(flow), Values: nonNilMap(values)}
	frozen, err := json.Marshal(body)
	if err != nil {
		return result, err
	}
	op := operation{Capability: "provider_auth", Name: "start provider login", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewCreateLoginRequestWithBody(base, id, "application/json", body)
	}, Body: json.RawMessage(frozen), Validator: &result.ETag, Policy: noRecovery, Timeout: signInTimeout}
	for attempt := range 2 {
		err = submitSignInAttempt(ctx, conn, op, id, provider, &result)
		if err == nil {
			return result, nil
		}
		if !canRetryUncertainSignIn(ctx, err) {
			return result, err
		}
		resolved, resolveErr := resolveUncertainSignIn(ctx, conn, id, provider, &result)
		if resolved {
			return result, resolveErr
		}
		if attempt == 1 {
			return result, err
		}
	}
	panic("unreachable login retry budget")
}

func submitSignInAttempt(ctx context.Context, conn *Connection, op operation, id, provider string, result *StartedSignIn) error {
	return executeMutation(ctx, conn, op, []int{201, 200}, func(data []byte, _ int) error {
		var wire protocol.Login
		if decodeErr := json.Unmarshal(data, &wire); decodeErr != nil {
			return decodeErr
		}
		if wire.ID != id || wire.Provider != provider {
			return fieldError("login identity")
		}
		status, loginErr := loginValue(wire, result.ETag)
		if loginErr != nil {
			return loginErr
		}
		result.URL = status.URL
		return nil
	})
}

func canRetryUncertainSignIn(ctx context.Context, err error) bool {
	if _, uncertain := errors.AsType[*UncertainOutcomeError](err); !uncertain {
		return false
	}
	return ctx == nil || ctx.Err() == nil
}

func resolveUncertainSignIn(ctx context.Context, conn *Connection, id, provider string, result *StartedSignIn) (bool, error) {
	status, lookupErr := PollSignIn(ctx, conn, id)
	if lookupErr == nil {
		if status.Provider != provider {
			return true, fieldError("login provider")
		}
		result.URL, result.ETag = status.URL, status.ETag
		return true, nil
	}
	if api, ok := errors.AsType[*APIError](lookupErr); ok && api.StatusCode == http.StatusGone {
		return true, lookupErr
	}
	return false, nil
}

func PollSignIn(ctx context.Context, conn *Connection, id string) (SignInStatus, error) {
	var result SignInStatus
	var etag string
	err := executeRead(ctx, conn, operation{Capability: "provider_auth", Name: "read provider login", BuildRequest: func(base string, body io.Reader) (*http.Request, error) { return protocol.NewGetLoginRequest(base, id) }, Validator: &etag, Policy: readRecovery, Timeout: signInTimeout}, func(data []byte) error {
		var w protocol.Login
		if err := json.Unmarshal(data, &w); err != nil {
			return err
		}
		if w.ID != id {
			return fieldError("login identity")
		}
		var err error
		result, err = loginValue(w, etag)
		return err
	})
	return result, err
}

func SignInInput(ctx context.Context, conn *Connection, id, input, etag string) error {
	headers, err := observedHeaders(etag)
	if err != nil {
		return err
	}
	var next string
	return executeMutation(ctx, conn, operation{Capability: "provider_auth", Name: "answer provider login", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewAnswerLoginRequestWithBody(base, id, &protocol.AnswerLoginParams{IfMatch: etag}, "application/merge-patch+json", body)
	}, Body: protocol.LoginPatch{Response: protocol.SetPatch(input)}, Headers: headers, Validator: &next, Policy: noRecovery, Timeout: signInTimeout}, []int{200}, func(data []byte, _ int) error {
		var w protocol.Login
		if err := json.Unmarshal(data, &w); err != nil {
			return err
		}
		_, err := loginValue(w, next)
		return err
	})
}

func CancelSignIn(ctx context.Context, conn *Connection, id string) error {
	return executeMutation(ctx, conn, operation{Capability: "provider_auth", Name: "cancel provider login", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewCancelLoginRequest(base, id)
	}, Policy: noRecovery, Timeout: signInTimeout}, []int{204}, func([]byte, int) error { return nil })
}

func SelectProfileAccount(ctx context.Context, conn *Connection, profile string, account Account, profiles config.Profiles, clearKey bool) error {
	saved, ok := profiles.Providers[profile]
	if !ok || saved.Extension != account.Provider {
		return errors.New("select a profile for this account provider")
	}
	saved.AccountID = &account.ID
	saved.AccountIDs = nil
	if clearKey {
		return SaveSignedInProvider(ctx, conn, profile, saved, profiles.ETag, false)
	}
	return SaveProvider(ctx, conn, profile, saved, profiles.ETag)
}

func RemoveAccount(ctx context.Context, conn *Connection, id string) error {
	return executeMutation(ctx, conn, operation{Capability: "provider_auth", Name: "remove provider account", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewDeleteAccountRequest(base, id)
	}, Policy: noRecovery}, []int{204}, func([]byte, int) error { return nil })
}

func StartProviderLogin(ctx context.Context, conn *Connection, provider, flow string, values map[string]json.RawMessage) (StartedSignIn, error) {
	id, err := operationID()
	if err != nil {
		return StartedSignIn{}, err
	}
	return StartSignInWithID(ctx, conn, id, provider, flow, values)
}
