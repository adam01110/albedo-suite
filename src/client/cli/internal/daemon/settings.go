package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"albedo/cli/internal/config"
	"albedo/cli/internal/daemon/protocol"
)

type (
	ReloadResult       struct{ Message, Warning string }
	UIPreferencesPatch struct {
		AssistantName *string `json:"assistant_name,omitempty"`
		Thinking      *bool   `json:"thinking,omitempty"`
		Tools         *bool   `json:"tools,omitempty"`
		Pinned        *bool   `json:"pinned,omitempty"`
		Archived      *bool   `json:"archived,omitempty"`
		ETag          string  `json:"-"`
	}
)

type UIPreferences struct {
	AssistantName    string
	DismissedNotices []string
	WebAllow         []string
	ProxyAllow       []string
	Opens            map[string]int
	Pinned, Archived []string
	Thinking, Tools  bool
	ETag             string
	SessionETags     map[string]string
}
type Settings struct {
	Credentials  Credentials
	Profiles     config.Profiles
	Capabilities config.CapabilityPrefs
	MCP          map[string]config.MCPServer
	UI           UIPreferences
	ETags        map[string]string
	Extensions   map[string]bool
}

func GetSettings(ctx context.Context, conn *Connection) (Settings, error) {
	var wire protocol.Settings
	err := executeRead(ctx, conn, operation{Name: "read shared settings", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetSettingsRequest(base)
	}, Policy: readRecovery}, func(data []byte) error {
		return decodeRequired(data, &wire)
	})
	if err != nil {
		return Settings{}, err
	}
	result := Settings{Profiles: config.Profiles{Active: value(wire.Providers.DefaultProfile), Providers: map[string]config.Settings{}, ETag: wire.GroupResources.Providers.ETag}, MCP: map[string]config.MCPServer{}, Credentials: Credentials{MCP: map[string]MCPSecretNames{}}, ETags: map[string]string{"providers": wire.GroupResources.Providers.ETag, "mcp": wire.GroupResources.MCP.ETag, "extensions": wire.GroupResources.Extensions.ETag, "extension_settings": wire.GroupResources.ExtensionSettings.ETag, "capabilities": wire.GroupResources.Capabilities.ETag, "models": wire.GroupResources.Models.ETag, "ui": wire.GroupResources.UI.ETag}, Extensions: wire.Extensions.Defaults}
	for name, profile := range wire.Providers.Profiles {
		result.Profiles.Providers[name] = config.Settings{ProfileName: name, Enabled: profile.Enabled, Extension: profile.Extension, API: value(profile.API), BaseURL: value(profile.Endpoint), Model: profile.Model, Protocol: profile.Protocol, HasKey: profile.HasKey, Effort: profile.Effort, ImageEdge: intPointer(profile.ImageEdge), AccountID: profile.AccountID, AccountIDs: idsToStrings(profile.AccountIDs), Rotation: profile.Rotation, Project: profile.Project, Location: profile.Location}
		if profile.HasKey {
			result.Credentials.Providers = append(result.Credentials.Providers, name)
		}
	}
	for name, server := range wire.MCP.Definitions {
		enabled := server.Enabled
		oauth := server.Oauth
		result.MCP[name] = config.MCPServer{Enabled: &enabled, OAuth: &oauth, Type: server.Transport, Socket: value(server.Socket), Channel: server.Channel, URL: value(server.URL), Command: value(server.Command), Args: server.Arguments, CWD: value(server.Cwd), BearerTokenEnvVar: value(server.BearerTokenEnvVar), Env: sourceValues(server.Environment), Headers: sourceValues(server.Headers), EnabledTools: server.EnabledTools, DisabledTools: server.DisabledTools, StartupTimeoutMs: int(server.StartupTimeoutMs), CallTimeoutMs: int(server.CallTimeoutMs)}
		result.Credentials.MCP[name] = MCPSecretNames{BearerToken: server.SecretPresence.BearerToken, Headers: server.SecretPresence.Headers, Env: server.SecretPresence.Environment, Auth: mcpAuth(server.Auth)}
	}
	result.Capabilities = config.CapabilityPrefs{Global: map[string]map[string]bool{"mcp": {}}, Sessions: map[string]map[string]map[string]bool{}}
	for name := range result.MCP {
		if preference, ok := wire.Capabilities.Preferences["mcp:"+name]; ok {
			result.Capabilities.Global["mcp"][name] = preference
		}
	}
	result.UI = uiPreferences(wire.UI, wire.GroupResources.UI.ETag)
	for _, etag := range result.ETags {
		if etag == "" {
			return Settings{}, fieldError("settings group validator")
		}
	}
	return result, nil
}

func sourceValues(values map[string]protocol.ValueSource) map[string]map[string]string {
	result := map[string]map[string]string{}
	for name, value := range values {
		result[name] = map[string]string{"source": value.Source, "value": value.Value}
	}
	return result
}

func ProviderProfiles(ctx context.Context, conn *Connection) (config.Profiles, error) {
	settings, err := GetSettings(ctx, conn)
	return settings.Profiles, err
}

func patchSettingsGroup(ctx context.Context, conn *Connection, group, etag string, body, target any) error {
	headers, err := observedHeaders(etag)
	if err != nil {
		return err
	}
	return executeMutation(ctx, conn, operation{Name: "edit " + group + " settings", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return buildSettingsPatchRequest(base, group, etag, body)
	}, Headers: headers, Body: body, Policy: authRecovery}, []int{200}, func(data []byte, _ int) error {
		if err := decodeRequired(data, target); err != nil {
			return err
		}
		savedGroup, savedURL, savedETag, ok := settingsChangeResource(target)
		if !ok {
			return fieldError("settings group")
		}
		if savedGroup != group || savedETag == "" || savedURL != "/settings/"+group {
			return fieldError("settings resource")
		}
		return nil
	})
}

func buildSettingsPatchRequest(base, group, etag string, body io.Reader) (*http.Request, error) {
	switch group {
	case "providers":
		return protocol.NewPatchProviderSettingsRequestWithBody(base, &protocol.PatchProviderSettingsParams{IfMatch: etag}, "application/merge-patch+json", body)
	case "mcp":
		return protocol.NewPatchMCPSettingsRequestWithBody(base, &protocol.PatchMCPSettingsParams{IfMatch: etag}, "application/merge-patch+json", body)
	case "extensions":
		return protocol.NewPatchExtensionSettingsRequestWithBody(base, &protocol.PatchExtensionSettingsParams{IfMatch: etag}, "application/merge-patch+json", body)
	case "extension_settings":
		return protocol.NewPatchDeclaredSettingsRequestWithBody(base, &protocol.PatchDeclaredSettingsParams{IfMatch: etag}, "application/merge-patch+json", body)
	case "capabilities":
		return protocol.NewPatchCapabilitySettingsRequestWithBody(base, &protocol.PatchCapabilitySettingsParams{IfMatch: etag}, "application/merge-patch+json", body)
	case "models":
		return protocol.NewPatchModelSettingsRequestWithBody(base, &protocol.PatchModelSettingsParams{IfMatch: etag}, "application/merge-patch+json", body)
	case "ui":
		return protocol.NewPatchUISettingsRequestWithBody(base, &protocol.PatchUISettingsParams{IfMatch: etag}, "application/merge-patch+json", body)
	default:
		return nil, fieldError("settings group")
	}
}

func settingsChangeResource(target any) (string, string, string, bool) {
	switch change := target.(type) {
	case *protocol.ProviderSettingsChange:
		return change.Group, change.Resource.URL, change.Resource.ETag, true
	case *protocol.CapabilitySettingsChange:
		return change.Group, change.Resource.URL, change.Resource.ETag, true
	case *protocol.MCPSettingsChange:
		return change.Group, change.Resource.URL, change.Resource.ETag, true
	case *protocol.DeclaredSettingsChange:
		return change.Group, change.Resource.URL, change.Resource.ETag, true
	case *protocol.ExtensionSettingsChange:
		return change.Group, change.Resource.URL, change.Resource.ETag, true
	case *protocol.ModelSettingsChange:
		return change.Group, change.Resource.URL, change.Resource.ETag, true
	case *protocol.UISettingsChange:
		return change.Group, change.Resource.URL, change.Resource.ETag, true
	default:
		return "", "", "", false
	}
}

func SaveProvider(ctx context.Context, conn *Connection, name string, profile config.Settings, etag string) error {
	return saveProvider(ctx, conn, name, profile, etag, false, false)
}

func SaveAndSelectProvider(ctx context.Context, conn *Connection, name string, profile config.Settings, etag string) error {
	return saveProvider(ctx, conn, name, profile, etag, true, false)
}

// SaveSignedInProvider saves the profile a browser sign-in produced and removes a
// saved api key the profile still carries: an omitted key is kept by the daemon,
// so a provider whose only credential is a stored sign-in account sends an
// explicit null. Without a clear, the leftover key refuses every later turn and
// the refusal's instruction to sign in again cannot take effect.
func SaveSignedInProvider(ctx context.Context, conn *Connection, name string, profile config.Settings, etag string, selectDefault bool) error {
	return saveProvider(ctx, conn, name, profile, etag, selectDefault, true)
}

func saveProvider(ctx context.Context, conn *Connection, name string, profile config.Settings, etag string, selectDefault, clearKey bool) error {
	profilePatch := protocol.ProviderProfilePatch{
		Extension: protocol.SetPatch(profile.Extension), Endpoint: nullablePatch(optionalText(profile.BaseURL)),
		Protocol: protocol.SetPatch(profile.Protocol), Model: protocol.SetPatch(profile.Model), Effort: nullablePatch(profile.Effort),
		ImageEdge: nullablePatch(int64Pointer(profile.ImageEdge)), AccountID: nullablePatch(profile.AccountID),
		AccountIDs: nullableSlicePatch(profile.AccountIDs), Project: nullablePatch(profile.Project), Location: nullablePatch(profile.Location),
	}
	if profile.API != "" {
		profilePatch.API = protocol.SetPatch(profile.API)
	}
	if profile.Rotation != "" {
		profilePatch.Rotation = protocol.SetPatch(profile.Rotation)
	}
	if profile.APIKey != "" {
		profilePatch.APIKey = protocol.SetNullablePatch(profile.APIKey)
	} else if clearKey {
		profilePatch.APIKey = protocol.ClearPatch[string]()
	}
	body := protocol.ProviderSettingsPatch{Profiles: protocol.SetPatch(map[string]*protocol.ProviderProfilePatch{name: &profilePatch})}
	if selectDefault {
		body.DefaultProfile = protocol.SetNullablePatch(name)
	}

	var change protocol.ProviderSettingsChange
	err := patchSettingsGroup(ctx, conn, "providers", etag, body, &change)
	return err
}

// RenameProvider renames a saved profile. The default profile, its saved key
// and every session on it follow the new name.
func SetProviderEnabled(ctx context.Context, conn *Connection, name string, enabled bool, etag string) error {
	var change protocol.ProviderSettingsChange
	return patchSettingsGroup(ctx, conn, "providers", etag,
		map[string]any{"profiles": map[string]any{name: map[string]any{"enabled": enabled}}}, &change)
}

func RenameProvider(ctx context.Context, conn *Connection, from, to, etag string) error {
	var change protocol.ProviderSettingsChange
	return patchSettingsGroup(ctx, conn, "providers", etag, protocol.ProviderSettingsPatch{Renames: protocol.SetPatch(map[string]string{from: to})}, &change)
}

func DeleteProvider(ctx context.Context, conn *Connection, name string, profiles config.Profiles) error {
	body := protocol.ProviderSettingsPatch{Profiles: protocol.SetPatch(map[string]*protocol.ProviderProfilePatch{name: nil})}
	if profiles.Active == name {
		body.DefaultProfile = protocol.ClearPatch[string]()
	}
	var change protocol.ProviderSettingsChange
	err := patchSettingsGroup(ctx, conn, "providers", profiles.ETag, body, &change)
	return err
}

type CapabilitySelectionRequest struct {
	Kind, Name, Scope, ETag, Revision string
	Enabled                           *bool
}

func SetCapability(ctx context.Context, conn *Connection, session string, request CapabilitySelectionRequest) (ReloadResult, error) {
	return setSelection(ctx, conn, session, request.Kind, request.Name, request.Revision, request.Scope, request.ETag, request.Enabled)
}

func setSelection(ctx context.Context, conn *Connection, session, kind, id, revision, scope, etag string, enabled *bool) (ReloadResult, error) {
	if scope == "global" {
		var change protocol.CapabilitySettingsChange
		err := patchSettingsGroup(ctx, conn, "capabilities", etag, protocol.CapabilitySettingsPatch{
			CatalogSessionID: session, CatalogRevision: revision, Choices: map[string]*bool{id: enabled},
		}, &change)
		return ReloadResult{Message: "Saved the global default; reload open sessions to apply it."}, err
	}
	choices := protocol.SetNullablePatch(map[string]*bool{id: enabled})
	selection := protocol.SelectionPatch{}
	switch kind {
	case "extensions":
		selection.Extensions = choices
	case "skills":
		selection.Skills = choices
	case "instructions":
		selection.Instructions = choices
	case "mcp":
		selection.MCP = choices
	default:
		return ReloadResult{}, fieldError("selection kind")
	}
	body := protocol.SessionPatch{Selection: protocol.SetPatch(selection)}
	if kind == "skills" || kind == "instructions" {
		body.CatalogRevision = protocol.SetPatch(revision)
	}
	_, err := patchSession(ctx, conn, session, etag, body)
	return ReloadResult{Message: "Saved the session selection; reload the session to apply it."}, err
}

type MCPUpdateRequest struct {
	Name, ETag    string
	Server        *config.MCPServer
	Secrets       MCPSecretsPatch
	StoredSecrets MCPSecretNames
}

func SaveMCP(ctx context.Context, conn *Connection, session string, request MCPUpdateRequest) (ReloadResult, error) {
	var definition *protocol.MCPDefinitionPatch
	if request.Server != nil {
		server := request.Server
		secrets := request.Secrets
		if secrets.ClearHeaders {
			secrets.ClearHeaders = false
			secrets.Headers = map[string]*string{}
			for _, name := range request.StoredSecrets.Headers {
				secrets.Headers[name] = nil
			}
		}
		if secrets.ClearEnv {
			secrets.ClearEnv = false
			secrets.Env = map[string]*string{}
			for _, name := range request.StoredSecrets.Env {
				secrets.Env[name] = nil
			}
		}
		secretPatch, err := secrets.wire()
		if err != nil {
			return ReloadResult{}, err
		}
		definition = &protocol.MCPDefinitionPatch{
			Enabled: protocol.SetPatch(server.Enabled == nil || *server.Enabled), Transport: protocol.SetPatch(server.Type),
			Socket: nullablePatch(optionalText(server.Socket)), Channel: protocol.SetPatch(server.Channel), Command: nullablePatch(optionalText(server.Command)), Arguments: protocol.SetPatch(nonNil(server.Args)),
			Cwd: nullablePatch(optionalText(server.CWD)), URL: nullablePatch(optionalText(server.URL)),
			Environment: protocol.SetNullablePatch(mcpValueSources(server.Env)), Headers: protocol.SetNullablePatch(mcpValueSources(server.Headers)),
			BearerTokenEnvVar: nullablePatch(optionalText(server.BearerTokenEnvVar)),
			EnabledTools:      protocol.ClearPatch[[]string](), DisabledTools: protocol.SetPatch(nonNil(server.DisabledTools)),
			Secrets: protocol.SetPatch(secretPatch),
		}
		if len(server.EnabledTools) > 0 {
			definition.EnabledTools = protocol.SetNullablePatch(server.EnabledTools)
		}
		if server.StartupTimeoutMs != 0 {
			definition.StartupTimeoutMs = protocol.SetPatch(int64(server.StartupTimeoutMs))
		}
		if server.CallTimeoutMs != 0 {
			definition.CallTimeoutMs = protocol.SetPatch(int64(server.CallTimeoutMs))
		}
	}
	var change protocol.MCPSettingsChange
	err := patchSettingsGroup(ctx, conn, "mcp", request.ETag, protocol.MCPSettingsPatch{
		Definitions: protocol.SetPatch(map[string]*protocol.MCPDefinitionPatch{request.Name: definition}),
	}, &change)
	return applicationResult(change.Application), err
}

// SignOutMCP drops an MCP server's OAuth tokens; the server stays saved and
// asks for a sign-in on its next request.
func SignOutMCP(ctx context.Context, conn *Connection, name, etag string) error {
	var change protocol.MCPSettingsChange
	return patchSettingsGroup(ctx, conn, "mcp", etag, protocol.MCPSettingsPatch{
		Definitions:        protocol.SetPatch(map[string]*protocol.MCPDefinitionPatch{name: {Secrets: protocol.SetPatch(protocol.MCPSecretsPatch{Oauth: protocol.ClearPatch[any]()})}}),
		ValidateConnection: protocol.SetPatch(false),
	}, &change)
}

// StartMCPSignIn starts the daemon's browser sign-in for one MCP server.
func StartMCPSignIn(ctx context.Context, conn *Connection, name string) (StartedSignIn, error) {
	return StartProviderLogin(ctx, conn, "mcp:"+name, "browser", nil)
}

func mcpAuth(wire protocol.MCPAuth) MCPAuth {
	auth := MCPAuth{State: wire.State, Account: value(wire.Account), Scope: value(wire.Scope), StepUp: value(wire.StepUp), Reason: value(wire.Reason), Client: value(wire.Client)}
	if at := value(wire.ExpiresAt); at != "" {
		auth.ExpiresAt, _ = time.Parse(time.RFC3339, at)
	}
	return auth
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func mcpValueSources(values map[string]map[string]string) map[string]*protocol.ValueSource {
	sources := make(map[string]*protocol.ValueSource, len(values))
	for key, value := range values {
		sources[key] = &protocol.ValueSource{Source: value["source"], Value: value["value"]}
	}
	return sources
}

func nonNilMap[K comparable, V any](m map[K]V) map[K]V {
	if m == nil {
		return map[K]V{}
	}
	return m
}

func applicationResult(application protocol.SettingsApplication) ReloadResult {
	result := ReloadResult{Message: "Saved settings."}
	if application.CompositionChanged {
		result.Message = "Saved settings; reload open sessions to apply them."
	}
	for _, warning := range application.Warnings {
		if result.Warning != "" {
			result.Warning += "; "
		}
		result.Warning += warning.Detail
	}
	return result
}

func PatchUI(ctx context.Context, conn *Connection, patch UIPreferencesPatch) (UIPreferences, error) {
	if patch.Pinned != nil || patch.Archived != nil {
		return UIPreferences{}, errors.New("pin and archive are session preferences")
	}
	var change protocol.UISettingsChange
	err := patchSettingsGroup(ctx, conn, "ui", patch.ETag, patch, &change)
	return uiPreferences(change.Resource.Value, change.Resource.ETag), err
}

func GetUI(ctx context.Context, conn *Connection) (UIPreferences, error) {
	var wire protocol.UISettings
	var etag string
	err := executeRead(ctx, conn, operation{Name: "read ui settings", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetUISettingsRequest(base)
	}, Validator: &etag, Policy: readRecovery}, func(data []byte) error {
		return decodeRequired(data, &wire)
	})
	return uiPreferences(wire, etag), err
}

// DismissNotice adds id to the shared dismissed notices and returns the ui
// preferences the daemon saved. A list another client changed first is read
// again, so neither dismissal is lost.
func DismissNotice(ctx context.Context, conn *Connection, id string) (UIPreferences, error) {
	for attempt := 0; ; attempt++ {
		ui, err := GetUI(ctx, conn)
		if err != nil {
			return UIPreferences{}, err
		}
		if slices.Contains(ui.DismissedNotices, id) {
			return ui, nil
		}
		var change protocol.UISettingsChange
		err = patchSettingsGroup(ctx, conn, "ui", ui.ETag, protocol.UISettingsPatch{DismissedNotices: protocol.SetPatch(append(slices.Clip(ui.DismissedNotices), id))}, &change)
		if apiErr, stale := errors.AsType[*APIError](err); stale && apiErr.StatusCode == http.StatusPreconditionFailed && attempt == 0 {
			continue
		}
		if err != nil {
			return UIPreferences{}, err
		}
		return uiPreferences(change.Resource.Value, change.Resource.ETag), nil
	}
}

func uiPreferences(wire protocol.UISettings, etag string) UIPreferences {
	return UIPreferences{AssistantName: value(wire.AssistantName), DismissedNotices: wire.DismissedNotices, WebAllow: wire.WebAllow, ProxyAllow: wire.ProxyAllow, Thinking: wire.Thinking, Tools: wire.Tools, ETag: etag}
}

// PatchSessionUI pins or archives one session. Session lists carry no ETag,
// so a caller without one has the session's current ETag read first.
func PatchSessionUI(ctx context.Context, conn *Connection, session string, patch UIPreferencesPatch) (UIPreferences, error) {
	if patch.AssistantName != nil || patch.Thinking != nil || patch.Tools != nil {
		return UIPreferences{}, errors.New("thinking and tools are shared preferences")
	}
	if patch.ETag == "" {
		current, err := GetSessionConfiguration(ctx, conn, session)
		if err != nil {
			return UIPreferences{}, err
		}
		patch.ETag = current.ETag
	}
	body := protocol.SessionPatch{Preferences: protocol.SetPatch(protocol.PreferencePatch{Pinned: patchIfPresent(patch.Pinned), Archived: patchIfPresent(patch.Archived)})}
	updated, err := patchSession(ctx, conn, session, patch.ETag, body)
	prefs := UIPreferences{SessionETags: map[string]string{session: updated.ETag}}
	if updated.Value.Preferences.Pinned {
		prefs.Pinned = []string{session}
	}
	if updated.Value.Preferences.Archived {
		prefs.Archived = []string{session}
	}
	return prefs, err
}

func RecordOpen(ctx context.Context, conn *Connection, session string) (UIPreferences, error) {
	id, err := operationID()
	if err != nil {
		return UIPreferences{}, err
	}
	var visit protocol.Visit
	err = executeMutation(ctx, conn, operation{Name: "record session visit", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewRecordVisitRequestWithBody(base, session, id, "application/json", body)
	}, Body: struct{}{}, Policy: noRecovery}, []int{201, 200}, func(data []byte, _ int) error {
		if decodeErr := decodeRequired(data, &visit); decodeErr != nil {
			return decodeErr
		}
		if visit.VisitID != id || visit.SessionID != session {
			return fieldError("visit identity")
		}
		return nil
	})
	return UIPreferences{Opens: map[string]int{session: int(visit.Opens)}}, err
}

// SettingKind is how a declared setting's value reads: a boolean, a whole
// number, text of at most SettingTextLimit bytes, a limit, which is a whole
// number or SettingNoLimit, a map of names to text, or choices, a map of rows
// to options.
type SettingKind string

const (
	SettingBoolean SettingKind = "boolean"
	SettingInteger SettingKind = "integer"
	SettingText    SettingKind = "text"
	SettingLimit   SettingKind = "limit"
	SettingMap     SettingKind = "map"
	SettingInfo    SettingKind = "info"
	SettingChoices SettingKind = "choices"

	// SettingTextLimit is the most bytes a text setting holds; the daemon
	// refuses more.
	SettingTextLimit = 4096
	// SettingNoLimit is the value a limit takes when it has no cap.
	SettingNoLimit = -1
	// SettingMapEntries is the most names a map setting holds, and
	// SettingMapKeyLimit the most bytes in one name.
	SettingMapEntries  = 64
	SettingMapKeyLimit = 64
)

// SettingCategory is the part of /config a declared section belongs to.
type SettingCategory string

const (
	SettingWebSearch        SettingCategory = "web_search"
	SettingContext          SettingCategory = "context"
	SettingAgents           SettingCategory = "agents"
	SettingModelsAndCaching SettingCategory = "models_and_caching"
	SettingTools            SettingCategory = "tools"
)

// SettingValue is a declared setting's value as its kind reads it: a boolean,
// whole number, text or a map, only one of them. Nothing set means nothing is
// saved, so the setting's default applies.
type SettingValue struct {
	Boolean *bool
	Number  *int64
	Text    *string
	Map     map[string]string
}

// Set reports whether a value is there.
func (v SettingValue) Set() bool {
	return v.Boolean != nil || v.Number != nil || v.Text != nil || v.Map != nil
}

// String renders the value, a map as name=value pairs by name, or "" when
// nothing is set.
func (v SettingValue) String() string {
	switch {
	case v.Boolean != nil:
		return strconv.FormatBool(*v.Boolean)
	case v.Number != nil:
		return strconv.FormatInt(*v.Number, 10)
	case v.Text != nil:
		return *v.Text
	case v.Map != nil:
		pairs := make([]string, 0, len(v.Map))
		for _, name := range slices.Sorted(maps.Keys(v.Map)) {
			pairs = append(pairs, name+"="+v.Map[name])
		}
		return strings.Join(pairs, ", ")
	}
	return ""
}

// ExtensionSetting is one declared setting, with the value it has saved, if
// any. Minimum and Maximum bound an integer or limit setting. A choices
// setting saves one of Options, or a name in the section's OptionsFrom map,
// for each of Rows it sets.
type ExtensionSetting struct {
	Key, Label, Description string
	Minimum, Maximum        *int64
	Kind                    SettingKind
	Default, Saved          SettingValue
	Rows                    []protocol.DeclaredSettingRow
	Options                 []string
	OptionsFrom             string
	AllowEmpty              bool
}

// ExtensionSettingsSection is one declared section of the extension_settings
// group: the daemon's own or an installed extension's, saved under Name.
// Label says what the section configures and Category where /config groups
// it; a non-empty Problem says why its owner cannot use its saved section.
type ExtensionSettingsSection struct {
	Name, Label, Description, Problem string
	Category                          SettingCategory
	Fields                            []ExtensionSetting
}

// ExtensionSettings is the extension_settings group as the daemon holds it,
// with the group validator a save has to match.
type ExtensionSettings struct {
	Sections []ExtensionSettingsSection
	ETag     string
}

// GetExtensionSettings reads every declared section, with its fields and
// their saved values, under the group validator.
func GetExtensionSettings(ctx context.Context, conn *Connection) (ExtensionSettings, error) {
	var result ExtensionSettings
	err := executeRead(ctx, conn, operation{Name: "read extension settings", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewGetDeclaredSettingsRequest(base)
	}, Validator: &result.ETag, Policy: readRecovery}, func(data []byte) error {
		var wire protocol.DeclaredSettings
		if err := decodeRequired(data, &wire); err != nil {
			return err
		}
		if result.ETag == "" {
			return fieldError("settings group validator")
		}
		sections, err := declaredSettings(wire)
		result.Sections = sections
		return err
	})
	if err != nil {
		return ExtensionSettings{}, err
	}
	return result, nil
}

// SaveExtensionSetting saves one declared setting: value replaces the saved
// one, and a nil value removes it so the setting's default applies again. The
// etag is the group's last observed validator; a stale one is refused.
func SaveExtensionSetting(ctx context.Context, conn *Connection, etag, section, key string, value json.RawMessage) (ExtensionSettings, error) {
	// A nil value marshals to JSON null, which is how the daemon is asked to
	// drop the saved value.
	var change protocol.DeclaredSettingsChange
	body := protocol.DeclaredSettingsPatch{Values: map[string]map[string]json.RawMessage{section: {key: value}}}
	if err := patchSettingsGroup(ctx, conn, "extension_settings", etag, body, &change); err != nil {
		return ExtensionSettings{}, err
	}
	sections, err := declaredSettings(change.Resource.Value)
	if err != nil {
		return ExtensionSettings{}, err
	}
	return ExtensionSettings{Sections: sections, ETag: change.Resource.ETag}, nil
}

// declaredSettings reads the wire group into the typed values the screens
// render, decoding each default and saved value by its declared kind.
func declaredSettings(wire protocol.DeclaredSettings) ([]ExtensionSettingsSection, error) {
	sections := make([]ExtensionSettingsSection, 0, len(wire.Sections))
	for _, section := range wire.Sections {
		category := SettingCategory(section.Category)
		switch category {
		case SettingWebSearch, SettingContext, SettingAgents, SettingModelsAndCaching, SettingTools:
		default:
			return nil, fmtField(section.Name, fieldError("category"))
		}
		fields := make([]ExtensionSetting, 0, len(section.Fields))
		for _, field := range section.Fields {
			kind := SettingKind(field.Kind)
			if kind != SettingBoolean && kind != SettingInteger && kind != SettingText && kind != SettingLimit && kind != SettingMap && kind != SettingChoices && kind != SettingInfo {
				return nil, fmtField(field.Key, fieldError("kind"))
			}
			declared, err := declaredValue(kind, field.Default)
			if err != nil {
				return nil, fmtField(field.Key+" default", err)
			}
			saved, err := declaredValue(kind, field.Value)
			if err != nil {
				return nil, fmtField(field.Key+" value", err)
			}
			fields = append(fields, ExtensionSetting{Key: field.Key, Label: field.Label, Description: field.Description, Minimum: field.Minimum, Maximum: field.Maximum, Kind: kind, Default: declared, Saved: saved, Rows: field.Rows, Options: field.Options, OptionsFrom: value(field.OptionsFrom)})
		}
		sections = append(sections, ExtensionSettingsSection{Name: section.Name, Label: section.Label, Category: category, Description: section.Description, Problem: value(section.Problem), Fields: fields})
	}
	return sections, nil
}

// declaredValue reads one default or saved value as its kind reads it. The
// union's null is nothing set.
func declaredValue(kind SettingKind, raw json.RawMessage) (SettingValue, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return SettingValue{}, nil
	}
	if kind == SettingBoolean {
		var boolean bool
		if err := json.Unmarshal(raw, &boolean); err != nil {
			return SettingValue{}, err
		}
		return SettingValue{Boolean: &boolean}, nil
	}
	if kind == SettingMap || kind == SettingChoices {
		var pairs map[string]string
		if err := json.Unmarshal(raw, &pairs); err != nil {
			return SettingValue{}, err
		}
		return SettingValue{Map: pairs}, nil
	}
	if kind == SettingText || kind == SettingInfo {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return SettingValue{}, err
		}
		return SettingValue{Text: &text}, nil
	}
	var number int64
	if err := json.Unmarshal(raw, &number); err != nil {
		return SettingValue{}, err
	}
	return SettingValue{Number: &number}, nil
}

// Pointer adapters make the caller's existing omission or clear intent explicit.
func patchIfPresent[T any](value *T) protocol.PatchField[T] {
	if value == nil {
		return protocol.PatchField[T]{}
	}
	return protocol.SetPatch(*value)
}

func nullablePatch[T any](value *T) protocol.NullablePatchField[T] {
	if value == nil {
		return protocol.ClearPatch[T]()
	}
	return protocol.SetNullablePatch(*value)
}

func nullableSlicePatch[T any](value []T) protocol.NullablePatchField[[]T] {
	if value == nil {
		return protocol.ClearPatch[[]T]()
	}
	return protocol.SetNullablePatch(value)
}

func int64Pointer(value *int) *int64 {
	if value == nil {
		return nil
	}
	converted := int64(*value)
	return &converted
}
