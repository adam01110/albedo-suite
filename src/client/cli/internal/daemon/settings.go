package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/platform/config"
)

type ReloadResult struct{ Message, Warning string }

type UIPreferences struct {
	AssistantName string
	// LiveOutput is the live output mode of sessions without their own.
	LiveOutput string
	// Prometheus is requested at the next daemon start; nil on older daemons.
	Prometheus       *bool
	PrometheusStatus string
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
	wire, err := requestJSON[protocol.Settings](ctx, conn, operation{Name: "read shared settings", BuildRequest: protocol.NewGetSettingsRequest(), Policy: readRecovery})
	if err != nil {
		return Settings{}, err
	}
	result := Settings{Profiles: profilesValue(wire.Providers, wire.GroupResources.Providers.ETag), MCP: map[string]config.MCPServer{}, Credentials: Credentials{MCP: map[string]MCPSecretNames{}}, ETags: map[string]string{"providers": wire.GroupResources.Providers.ETag, "mcp": wire.GroupResources.MCP.ETag, "extensions": wire.GroupResources.Extensions.ETag, "extension_settings": wire.GroupResources.ExtensionSettings.ETag, "capabilities": wire.GroupResources.Capabilities.ETag, "models": wire.GroupResources.Models.ETag, "ui": wire.GroupResources.UI.ETag}, Extensions: wire.Extensions.Defaults}
	for name, profile := range wire.Providers.Profiles {
		if profile.HasKey {
			result.Credentials.Providers = append(result.Credentials.Providers, name)
		}
	}
	for name, server := range wire.MCP.Definitions {
		enabled := server.Enabled
		oauth := server.Oauth
		result.MCP[name] = config.MCPServer{Enabled: &enabled, OAuth: &oauth, Type: server.Transport, Socket: value(server.Socket), Channel: server.Channel, URL: value(server.URL), Command: value(server.Command), Args: server.Arguments, CWD: value(server.Cwd), BearerTokenEnvVar: value(server.BearerTokenEnvVar), Env: sourceValues(server.Environment), Headers: sourceValues(server.Headers), EnabledTools: server.EnabledTools, DisabledTools: server.DisabledTools, StartupTimeoutMs: int(server.StartupTimeoutMs), CallTimeoutMs: int(server.CallTimeoutMs), MaxCallTimeoutMs: int(value(server.MaxCallTimeoutMs)), ProtocolVersion: value(server.ProtocolVersion)}
		result.Credentials.MCP[name] = MCPSecretNames{BearerToken: server.SecretPresence.BearerToken, Headers: server.SecretPresence.Headers, Env: server.SecretPresence.Environment, Auth: server.Auth}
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

func profilesValue(wire protocol.ProviderSettings, etag string) config.Profiles {
	result := config.Profiles{Active: value(wire.DefaultProfile), Providers: map[string]config.Settings{}, ETag: etag}
	for name, profile := range wire.Profiles {
		result.Providers[name] = config.Settings{ProfileName: name, Enabled: profile.Enabled, Extension: profile.Extension, API: value(profile.API), BaseURL: value(profile.Endpoint), Model: profile.Model, Protocol: profile.Protocol, HasKey: profile.HasKey, Effort: profile.Effort, ImageEdge: intPointer(profile.ImageEdge), AccountID: profile.AccountID, AccountIDs: slices.Concat(profile.AccountIDs), Rotation: profile.Rotation, Project: profile.Project, Location: profile.Location, Agent: agentValue(profile.Agent), NoChat: profile.Chat != nil && !*profile.Chat}
	}
	return result
}

func sourceValues(values map[string]protocol.ValueSource) map[string]map[string]string {
	result := map[string]map[string]string{}
	for name, value := range values {
		result[name] = map[string]string{"source": value.Source, "value": value.Value}
	}
	return result
}

func agentValue(wire *protocol.ProviderAgent) *config.Agent {
	if wire == nil {
		return nil
	}
	agent := config.Agent{Command: wire.Command, Mode: value(wire.Mode), Flavor: value(wire.Flavor), Models: wire.Models, Fallback: value(wire.Fallback)}
	if len(wire.Environment) > 0 {
		agent.Env = make(map[string]*config.AgentValue, len(wire.Environment))
	}
	for name, variable := range wire.Environment {
		agent.Env[name] = &config.AgentValue{Value: variable.Value, FromEnv: variable.Source == "env"}
	}
	return &agent
}

// agentPatch makes the saved agent hold what agent does: an empty member is
// removed, and so is a variable whose value is nil.
func agentPatch(agent config.Agent) protocol.ProviderAgentPatch {
	patch := protocol.ProviderAgentPatch{
		Command: protocol.SetPatch(agent.Command), Mode: nullablePatch(optionalText(agent.Mode)),
		Flavor: nullablePatch(optionalText(agent.Flavor)), Fallback: nullablePatch(optionalText(agent.Fallback)),
		Models: nullableSlicePatch(agent.Models),
	}
	if len(agent.Env) > 0 {
		variables := make(map[string]*protocol.ValueSource, len(agent.Env))
		for name, variable := range agent.Env {
			variables[name] = nil
			if variable != nil {
				source := "literal"
				if variable.FromEnv {
					source = "env"
				}
				variables[name] = &protocol.ValueSource{Source: source, Value: variable.Value}
			}
		}
		patch.Environment = protocol.SetNullablePatch(variables)
	}
	return patch
}

func ProviderProfiles(ctx context.Context, conn *Connection) (config.Profiles, error) {
	settings, err := GetSettings(ctx, conn)
	return settings.Profiles, err
}

// patchSettings sends one settings group's merge patch and reads back its
// Change type, whose resource must be the same group's.
func patchSettings[Change any](ctx context.Context, conn *Connection, group, etag string, body any) (Change, error) {
	var change, none Change
	op := operation{
		Name: "edit " + group + " settings", Method: http.MethodPatch, Path: "/settings/" + group, Body: body, Policy: authRecovery,
		Headers: http.Header{"Content-Type": {"application/merge-patch+json"}, "If-Match": {etag}},
	}
	err := execute(ctx, conn, op, func(data []byte) error {
		if err := decodeRequired(data, &change); err != nil {
			return err
		}
		var saved struct {
			Group    string `json:"group"`
			Resource struct {
				ETag string `json:"etag"`
				URL  string `json:"url"`
			} `json:"resource"`
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			return err
		}
		if saved.Group != group || saved.Resource.ETag == "" || saved.Resource.URL != op.Path {
			return fieldError("settings resource")
		}
		return nil
	})
	if err != nil {
		return none, err
	}
	return change, nil
}

// SaveProvider saves a profile, and makes it the default when selectDefault
// is set.
func SaveProvider(ctx context.Context, conn *Connection, name string, profile config.Settings, etag string, selectDefault bool) error {
	profilePatch := protocol.ProviderProfilePatch{
		Extension: protocol.SetPatch(profile.Extension), Endpoint: nullablePatch(optionalText(profile.BaseURL)),
		Protocol: protocol.SetPatch(profile.Protocol), Model: protocol.SetPatch(profile.Model), Effort: nullablePatch(profile.Effort),
		ImageEdge: nullablePatch(int64Pointer(profile.ImageEdge)), AccountID: nullablePatch(profile.AccountID),
		AccountIDs: nullableSlicePatch(profile.AccountIDs), Project: nullablePatch(profile.Project), Location: nullablePatch(profile.Location),
	}
	if profile.API != "" {
		profilePatch.API = protocol.SetPatch(profile.API)
	}
	if profile.NoChat {
		profilePatch.Chat = protocol.SetPatch(false)
	}
	if profile.Rotation != "" {
		profilePatch.Rotation = protocol.SetPatch(profile.Rotation)
	}
	if profile.APIKey != "" {
		profilePatch.APIKey = protocol.SetNullablePatch(profile.APIKey)
	}
	if SignInOnly(profile.Extension) {
		profilePatch.APIKey = protocol.ClearPatch[string]()
	}
	if profile.Agent != nil {
		profilePatch.Agent = protocol.SetNullablePatch(agentPatch(*profile.Agent))
	}
	body := protocol.ProviderSettingsPatch{Profiles: protocol.SetPatch(map[string]*protocol.ProviderProfilePatch{name: &profilePatch})}
	if selectDefault {
		body.DefaultProfile = protocol.SetNullablePatch(name)
	}
	_, err := patchSettings[protocol.ProviderSettingsChange](ctx, conn, "providers", etag, body)
	return err
}

// RenameProvider renames a saved profile. The default profile, its saved key
// and every session on it follow the new name.
func RenameProvider(ctx context.Context, conn *Connection, from, to, etag string) error {
	_, err := patchSettings[protocol.ProviderSettingsChange](ctx, conn, "providers", etag, protocol.ProviderSettingsPatch{Renames: protocol.SetPatch(map[string]string{from: to})})
	return err
}

func DeleteProvider(ctx context.Context, conn *Connection, name string, profiles config.Profiles) error {
	body := protocol.ProviderSettingsPatch{Profiles: protocol.SetPatch(map[string]*protocol.ProviderProfilePatch{name: nil})}
	if profiles.Active == name {
		body.DefaultProfile = protocol.ClearPatch[string]()
	}
	_, err := patchSettings[protocol.ProviderSettingsChange](ctx, conn, "providers", profiles.ETag, body)
	return err
}

// CapabilitySelectionRequest chooses whether one capability is on, for the
// session or, in the global scope, for every session. A nil Enabled drops the
// choice.
type CapabilitySelectionRequest struct {
	Kind, Name, Scope, ETag, Revision string
	Enabled                           *bool
}

func SetCapability(ctx context.Context, conn *Connection, session string, request CapabilitySelectionRequest) (ReloadResult, error) {
	choices := map[string]*bool{request.Name: request.Enabled}
	if request.Scope == "global" {
		_, err := patchSettings[protocol.CapabilitySettingsChange](ctx, conn, "capabilities", request.ETag, protocol.CapabilitySettingsPatch{
			CatalogSessionID: session, CatalogRevision: request.Revision, Choices: choices,
		})
		return ReloadResult{Message: "Saved the global default; reload open sessions to apply it."}, err
	}
	selected := protocol.SetNullablePatch(choices)
	selection := protocol.SelectionPatch{}
	switch request.Kind {
	case "extensions":
		selection.Extensions = selected
	case "skills":
		selection.Skills = selected
	case "instructions":
		selection.Instructions = selected
	case "mcp":
		selection.MCP = selected
	default:
		return ReloadResult{}, fieldError("selection kind")
	}
	body := protocol.SessionPatch{Selection: protocol.SetPatch(selection)}
	if request.Kind == "skills" || request.Kind == "instructions" {
		body.CatalogRevision = protocol.SetPatch(request.Revision)
	}
	_, err := patchSession(ctx, conn, session, protocol.PatchSessionParams{IfMatch: request.ETag}, body)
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
		secretPatch, err := request.Secrets.wire(request.StoredSecrets)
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
			Secrets: protocol.SetPatch(secretPatch), ProtocolVersion: keptPatch(server.ProtocolVersion),
		}
		if len(server.EnabledTools) > 0 {
			definition.EnabledTools = protocol.SetNullablePatch(server.EnabledTools)
		}
		setTimeouts(definition, server)
	}
	change, err := patchSettings[protocol.MCPSettingsChange](ctx, conn, "mcp", request.ETag, protocol.MCPSettingsPatch{
		Definitions: protocol.SetPatch(map[string]*protocol.MCPDefinitionPatch{request.Name: definition}),
	})
	return applicationResult(change.Application), err
}

// setTimeouts sends the timeouts a server sets. A server without its own
// ceiling keeps none: sending the default would save it and change the
// server's fingerprint.
func setTimeouts(definition *protocol.MCPDefinitionPatch, server *config.MCPServer) {
	if server.StartupTimeoutMs != 0 {
		definition.StartupTimeoutMs = protocol.SetPatch(int64(server.StartupTimeoutMs))
	}
	if server.CallTimeoutMs != 0 {
		definition.CallTimeoutMs = protocol.SetPatch(int64(server.CallTimeoutMs))
	}
	if server.MaxCallTimeoutMs != 0 {
		definition.MaxCallTimeoutMs = protocol.SetNullablePatch(int64(server.MaxCallTimeoutMs))
	}
}

// SignOutMCP drops an MCP server's OAuth tokens; the server stays saved and
// asks for a sign-in on its next request.
func SignOutMCP(ctx context.Context, conn *Connection, name, etag string) error {
	_, err := patchSettings[protocol.MCPSettingsChange](ctx, conn, "mcp", etag, protocol.MCPSettingsPatch{
		Definitions:        protocol.SetPatch(map[string]*protocol.MCPDefinitionPatch{name: {Secrets: protocol.SetPatch(protocol.MCPSecretsPatch{Oauth: protocol.ClearPatch[any]()})}}),
		ValidateConnection: protocol.SetPatch(false),
	})
	return err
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

// PatchUI saves the shared ui preferences patch names. The etag is the last
// observed validator.
func PatchUI(ctx context.Context, conn *Connection, etag string, patch protocol.UISettingsPatch) (UIPreferences, error) {
	change, err := patchSettings[protocol.UISettingsChange](ctx, conn, "ui", etag, patch)
	return uiPreferences(change.Resource.Value, change.Resource.ETag), err
}

func GetUI(ctx context.Context, conn *Connection) (UIPreferences, error) {
	var etag string
	wire, err := requestJSON[protocol.UISettings](ctx, conn, operation{Name: "read ui settings", BuildRequest: protocol.NewGetUISettingsRequest(), Validator: &etag, Policy: readRecovery})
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
		saved, err := PatchUI(ctx, conn, ui.ETag, protocol.UISettingsPatch{DismissedNotices: protocol.SetPatch(append(slices.Clip(ui.DismissedNotices), id))})
		if apiErr, stale := errors.AsType[*APIError](err); stale && apiErr.StatusCode == http.StatusPreconditionFailed && attempt == 0 {
			continue
		}
		return saved, err
	}
}

func uiPreferences(wire protocol.UISettings, etag string) UIPreferences {
	return UIPreferences{
		AssistantName: value(wire.AssistantName), LiveOutput: cmp.Or(value(wire.LiveOutput), DefaultLiveOutput),
		Prometheus: wire.Prometheus, PrometheusStatus: value(wire.PrometheusStatus),
		DismissedNotices: wire.DismissedNotices, WebAllow: wire.WebAllow, ProxyAllow: wire.ProxyAllow,
		Thinking: wire.Thinking, Tools: wire.Tools, ETag: etag,
	}
}

// PatchSessionUI pins or archives one session. Session lists carry no ETag,
// so a caller without one has the session's current ETag read first.
func PatchSessionUI(ctx context.Context, conn *Connection, session, etag string, patch protocol.PreferencePatch) (UIPreferences, error) {
	updated, err := patchCurrentSession(ctx, conn, session, protocol.PatchSessionParams{IfMatch: etag}, protocol.SessionPatch{Preferences: protocol.SetPatch(patch)})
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
	id, err := NewID()
	if err != nil {
		return UIPreferences{}, err
	}
	visit, err := requestJSON(ctx, conn, operation{Name: "record session visit", BuildRequest: protocol.NewRecordVisitRequest(session, id), Body: struct{}{}, Policy: noRecovery, Statuses: []int{201, 200}},
		expect("visit identity", func(visit protocol.Visit) bool { return visit.VisitID == id && visit.SessionID == session }))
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
	var etag string
	return requestAs(ctx, conn, operation{Name: "read extension settings", BuildRequest: protocol.NewGetDeclaredSettingsRequest(), Validator: &etag, Policy: readRecovery}, func(wire protocol.DeclaredSettings) (ExtensionSettings, error) {
		if etag == "" {
			return ExtensionSettings{}, fieldError("settings group validator")
		}
		sections, err := declaredSettings(wire)
		return ExtensionSettings{Sections: sections, ETag: etag}, err
	})
}

// SaveExtensionSetting saves one declared setting: value replaces the saved
// one, and a nil value removes it so the setting's default applies again. The
// etag is the group's last observed validator; a stale one is refused.
func SaveExtensionSetting(ctx context.Context, conn *Connection, etag, section, key string, value json.RawMessage) (ExtensionSettings, error) {
	// A nil value marshals to JSON null, which is how the daemon is asked to
	// drop the saved value.
	body := protocol.DeclaredSettingsPatch{Values: map[string]map[string]json.RawMessage{section: {key: value}}}
	change, err := patchSettings[protocol.DeclaredSettingsChange](ctx, conn, "extension_settings", etag, body)
	if err != nil {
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
	var value SettingValue
	var target any
	switch kind {
	case SettingBoolean:
		target = &value.Boolean
	case SettingMap, SettingChoices:
		target = &value.Map
	case SettingText, SettingInfo:
		target = &value.Text
	case SettingInteger, SettingLimit:
		target = &value.Number
	default:
		return value, fieldError("kind")
	}
	if len(raw) == 0 {
		return value, nil
	}
	err := json.Unmarshal(raw, target)
	return value, err
}

// nullablePatch sets a field to value, or clears it when value is nil.
func nullablePatch[T any](value *T) protocol.NullablePatchField[T] {
	if value == nil {
		return protocol.ClearPatch[T]()
	}
	return protocol.SetNullablePatch(*value)
}

// keptPatch sets a field only when value is not empty, so a save that does not
// name one leaves the saved value alone.
func keptPatch(value string) protocol.NullablePatchField[string] {
	if value == "" {
		return protocol.NullablePatchField[string]{}
	}
	return protocol.SetNullablePatch(value)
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

// SignIn is a sign-in service the daemon offers.
type SignIn = protocol.LoginProvider

// Terms is a provider's warning that its sign-in breaks its terms outside its
// own apps. ID is the notice id its dismissal is saved under.
type Terms = protocol.LoginTerms

// Account is a saved sign-in or key. Email and Plan are what the provider
// reported, nil when it reported nothing.
type Account = protocol.Account

// SignIns are the sign-ins on offer and the accounts already saved.
type SignIns = protocol.Auth

type (
	// StartedSignIn is a sign-in the daemon admitted. Failure is the daemon's
	// reason when it ended as it started, as a refused client registration
	// does; it then has no URL.
	StartedSignIn struct{ ID, URL, ETag, Failure string }
	SignInStatus  struct {
		State, Message, ETag, Instructions, URL string
		Accounts                                []Account
	}
)

// PutKeyAccount stores a key under a client-generated UUIDv7.
func PutKeyAccount(ctx context.Context, conn *Connection, provider, endpoint, key, label string) (Account, error) {
	id, err := NewID()
	if err != nil {
		return Account{}, err
	}
	body := protocol.KeyAccountRequest{Provider: provider, APIKey: &key, Endpoint: endpoint, Label: optionalText(label)}
	return requestAccount(ctx, conn, operation{Name: "save API key", BuildRequest: protocol.NewPutKeyAccountRequest(id), Body: body, Policy: noRecovery, Statuses: []int{http.StatusOK, http.StatusCreated}})
}

// RenameAccount changes a saved account label; the daemon rejects env accounts.
func RenameAccount(ctx context.Context, conn *Connection, id, label string) (Account, error) {
	return requestAccount(ctx, conn, operation{Name: "rename provider account", BuildRequest: protocol.NewPatchAccountRequest(id), Body: protocol.AccountPatch{Label: protocol.SetPatch(label)}, Policy: noRecovery})
}

// ClearAccountLimit forgets the rate or usage limit recorded against an
// account and returns the account without it.
func ClearAccountLimit(ctx context.Context, conn *Connection, id string) (Account, error) {
	return requestAccount(ctx, conn, operation{Name: "clear provider account limit", BuildRequest: protocol.NewClearAccountLimitRequest(id), Policy: noRecovery})
}

func requestAccount(ctx context.Context, conn *Connection, op operation) (Account, error) {
	op.Capability = "provider_auth"
	return requestJSON[Account](ctx, conn, op)
}

func SignInList(ctx context.Context, conn *Connection) (SignIns, error) {
	return requestJSON[SignIns](ctx, conn, operation{Capability: "provider_auth", Name: "list provider accounts", BuildRequest: protocol.NewGetAuthRequest(), Policy: readRecovery})
}

// requestLogin reads the login id and its validator. The id alone matches the
// answer: a resolver may show a provider other than the one asked for, such as
// an editor server's origin for its full URL.
func requestLogin(ctx context.Context, conn *Connection, id string, op operation) (SignInStatus, error) {
	var etag string
	op.Capability, op.Validator, op.Timeout = "provider_auth", &etag, signInTimeout
	return requestAs(ctx, conn, op, func(wire protocol.Login) (SignInStatus, error) {
		if wire.ID != id {
			return SignInStatus{}, fieldError("login identity")
		}
		return loginValue(wire, etag)
	})
}

func loginValue(w protocol.Login, etag string) (SignInStatus, error) {
	if etag == "" {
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
	r := SignInStatus{State: w.State, Message: w.Progress, ETag: etag, Instructions: value(w.Instructions), URL: value(w.URL), Accounts: w.Accounts}
	if w.Failure != nil {
		r.Message = w.Failure.Detail
	}
	return r, nil
}

// signInTimeout outlasts the daemon's own 60 s wait for its sign-in owner, so a
// busy owner reads as the daemon's timeout, not the client's.
const signInTimeout = 70 * time.Second

// StartSignInWithID retains the same admitted intent when a transport failure is retried.
func StartSignInWithID(ctx context.Context, conn *Connection, id, provider, flow string, values map[string]json.RawMessage) (StartedSignIn, error) {
	body := protocol.LoginRequest{Provider: provider, Flow: optionalText(flow), Values: nonNilMap(values)}
	return startSignIn(ctx, conn, id, "start provider login", body, protocol.NewCreateLoginRequest(id))
}

// StartEditorServerSignIn starts the browser sign-in of the MCP server an ACP
// session's editor supplied as server; the daemon reads its URL, which the
// client never sees. It is followed and cancelled at /auth/logins like any
// other sign-in.
func StartEditorServerSignIn(ctx context.Context, conn *Connection, sessionID, server string) (StartedSignIn, error) {
	id, err := NewID()
	if err != nil {
		return StartedSignIn{}, err
	}
	body := protocol.ACPMCPSignInRequest{Server: server, Flow: new("browser")}
	return startSignIn(ctx, conn, id, "start editor MCP server sign-in", body, protocol.NewStartACPMCPSignInRequest(sessionID, id))
}

// SignOutEditorServer drops the sign-in the MCP server an ACP session's
// editor supplied as server uses: the one for the session's workspace and the
// server's URL, which the client never sees.
func SignOutEditorServer(ctx context.Context, conn *Connection, sessionID, server string) error {
	return requestDone(ctx, conn, operation{Capability: "provider_auth", Name: "sign out of editor MCP server", BuildRequest: protocol.NewSignOutACPMCPServerRequest(sessionID, server), Policy: authRecovery})
}

// startSignIn admits login id with the request build makes for body, and
// resolves an uncertain answer by reading the login back rather than
// starting another.
func startSignIn(ctx context.Context, conn *Connection, id, name string, body any, build protocol.RequestBuilder) (StartedSignIn, error) {
	started := StartedSignIn{ID: id}
	frozen, err := json.Marshal(body)
	if err != nil {
		return started, err
	}
	op := operation{Name: name, BuildRequest: build, Body: json.RawMessage(frozen), Policy: noRecovery, Statuses: []int{http.StatusCreated, http.StatusOK}}
	for attempt := range 2 {
		status, err := requestLogin(ctx, conn, id, op)
		if err != nil {
			if !canRetryUncertainSignIn(ctx, err) {
				return started, err
			}
			var lookupErr error
			status, lookupErr = PollSignIn(ctx, conn, id)
			if api, ok := errors.AsType[*APIError](lookupErr); ok && api.StatusCode == http.StatusGone {
				return started, lookupErr
			}
			if lookupErr != nil {
				if attempt == 1 {
					return started, err
				}
				continue
			}
		}
		started.URL, started.ETag, started.Failure = status.URL, status.ETag, failureOf(status)
		return started, nil
	}
	panic("unreachable login retry budget")
}

// failureOf is why a sign-in that ended did not complete, or "" for one
// still running or complete.
func failureOf(status SignInStatus) string {
	switch status.State {
	case "failed", "cancelled", "expired":
		return cmp.Or(status.Message, "the sign-in "+status.State)
	}
	return ""
}

func canRetryUncertainSignIn(ctx context.Context, err error) bool {
	if _, uncertain := errors.AsType[*UncertainOutcomeError](err); !uncertain {
		return false
	}
	return ctx == nil || ctx.Err() == nil
}

func PollSignIn(ctx context.Context, conn *Connection, id string) (SignInStatus, error) {
	return requestLogin(ctx, conn, id, operation{Name: "read provider login", BuildRequest: protocol.NewGetLoginRequest(id), Policy: readRecovery})
}

func SignInInput(ctx context.Context, conn *Connection, id, input, etag string) error {
	_, err := requestLogin(ctx, conn, id, operation{Name: "answer provider login", BuildRequest: protocol.NewAnswerLoginRequest(id, &protocol.AnswerLoginParams{IfMatch: etag}), Body: protocol.LoginPatch{Response: protocol.SetPatch(input)}, Policy: noRecovery})
	return err
}

func CancelSignIn(ctx context.Context, conn *Connection, id string) error {
	return requestDone(ctx, conn, operation{Capability: "provider_auth", Name: "cancel provider login", BuildRequest: protocol.NewCancelLoginRequest(id), Policy: noRecovery, Timeout: signInTimeout})
}

func SelectProfileAccount(ctx context.Context, conn *Connection, profile string, account Account, profiles config.Profiles) error {
	saved, ok := profiles.Providers[profile]
	if !ok || saved.Extension != account.Provider {
		return errors.New("select a profile for this account provider")
	}
	saved.AccountID = &account.ID
	saved.AccountIDs = nil
	return SaveProvider(ctx, conn, profile, saved, profiles.ETag, false)
}

func RemoveAccount(ctx context.Context, conn *Connection, id string) error {
	return requestDone(ctx, conn, operation{Capability: "provider_auth", Name: "remove provider account", BuildRequest: protocol.NewDeleteAccountRequest(id), Policy: noRecovery})
}

func StartProviderLogin(ctx context.Context, conn *Connection, provider, flow string, values map[string]json.RawMessage) (StartedSignIn, error) {
	id, err := NewID()
	if err != nil {
		return StartedSignIn{}, err
	}
	return StartSignInWithID(ctx, conn, id, provider, flow, values)
}

// The daemon alone reads and writes creds.json. A client changes a profile's
// api key or an MCP server's secrets through these routes and only ever learns
// which secrets are saved, never what they are.

// Credentials names the saved secrets.
type Credentials struct {
	MCP map[string]MCPSecretNames `json:"mcp"`
	// Providers are the profiles with a saved api key.
	Providers []string `json:"providers"`
}

// MCPSecretNames is what an MCP server has saved, by name only, and where
// its OAuth sign-in stands.
type MCPSecretNames struct {
	Headers     []string `json:"headers"`
	Env         []string `json:"env"`
	BearerToken bool     `json:"bearerToken"`
	Auth        MCPAuth  `json:"auth"`
}

// MCPAuth is an HTTP server's OAuth sign-in as the daemon reports it. State
// is "none" until the server asks for a sign-in, then "needs_sign_in",
// "signed_in" or "signed_out"; StepUp names a wider scope a signed-in
// server asked for. Tokens never reach the client.
type MCPAuth = protocol.MCPAuth

// Any reports whether the server has any secret saved.
func (n MCPSecretNames) Any() bool {
	return n.BearerToken || len(n.Headers) > 0 || len(n.Env) > 0
}

// MCPSecretsPatch keeps fields whose pointers or maps are nil. RemoveBearerToken
// and the Clear flags remove whole fields; a nil map entry removes that name.
type MCPSecretsPatch struct {
	BearerToken       *string
	RemoveBearerToken bool
	Headers           map[string]*string
	ClearHeaders      bool
	Env               map[string]*string
	ClearEnv          bool
}

// wire is the patch the daemon takes. It names every stored secret a Clear flag
// removes.
func (patch MCPSecretsPatch) wire(stored MCPSecretNames) (protocol.MCPSecretsPatch, error) {
	var fields protocol.MCPSecretsPatch
	switch {
	case patch.BearerToken != nil && patch.RemoveBearerToken:
		return fields, errors.New("secret patch cannot replace and clear the same field")
	case patch.BearerToken != nil:
		fields.BearerToken = protocol.SetNullablePatch(*patch.BearerToken)
	case patch.RemoveBearerToken:
		fields.BearerToken = protocol.ClearPatch[string]()
	}
	if patch.ClearHeaders {
		patch.Headers = removals(stored.Headers)
	}
	if patch.ClearEnv {
		patch.Env = removals(stored.Env)
	}
	if patch.Headers != nil {
		fields.Headers = protocol.SetPatch(patch.Headers)
	}
	if patch.Env != nil {
		fields.Environment = protocol.SetPatch(patch.Env)
	}
	return fields, nil
}

func removals(names []string) map[string]*string {
	removed := make(map[string]*string, len(names))
	for _, name := range names {
		removed[name] = nil
	}
	return removed
}

type CapabilityCatalog struct {
	Workspace, Revision string
	Extensions          map[string]bool
	Diagnostics         []string
	Candidates          []CatalogCandidate
	Commands            []SessionCommand
	Pages               []*PageDocument
}

// CatalogCandidate is an installed capability. Its Kind is the plural name a
// session's selection files it under.
type CatalogCandidate = protocol.CatalogCandidate

type CatalogDiscoveryError struct{ Code, Detail string }

func (e *CatalogDiscoveryError) Error() string { return e.Detail }

func GetCapabilityCatalog(ctx context.Context, conn *Connection, session string) (CapabilityCatalog, error) {
	return readCapabilityCatalog(ctx, conn, session, true)
}

func readCapabilityCatalog(ctx context.Context, conn *Connection, session string, withDiscovery bool) (CapabilityCatalog, error) {
	state := catalogPageState{
		result:        CapabilityCatalog{Extensions: map[string]bool{}, Candidates: []CatalogCandidate{}, Commands: []SessionCommand{}},
		withDiscovery: withDiscovery, seenCandidates: map[string]bool{}, seenCommands: map[string]bool{}, seenTokens: map[string]bool{},
	}
	params := protocol.GetCatalogParams{Limit: new(int64(200))}
	for {
		catalog, err := requestJSON[protocol.Catalog](ctx, conn, operation{Capability: "catalog", Name: "read session catalog", BuildRequest: protocol.NewGetCatalogRequest(session, &params), Policy: readRecovery})
		if err != nil {
			return CapabilityCatalog{}, err
		}
		if err := state.validatePage(catalog); err != nil {
			return CapabilityCatalog{}, err
		}
		if withDiscovery {
			state.mergeDiscovery(catalog)
		}
		if err := state.mergeCommandsAndPages(catalog); err != nil {
			return CapabilityCatalog{}, err
		}
		if params.Next = state.nextToken(catalog); params.Next == nil {
			return state.result, nil
		}
	}
}

// catalogPageState accumulates a session's catalog while its pages are read.
type catalogPageState struct {
	result         CapabilityCatalog
	first          *protocol.Catalog
	seenCandidates map[string]bool
	seenCommands   map[string]bool
	seenTokens     map[string]bool
	pending        []string
	withDiscovery  bool
}

func (s *catalogPageState) validatePage(catalog protocol.Catalog) error {
	discovery, failure := catalog.Discovery, catalog.DiscoveryFailure
	if catalog.Loaded.Commands == nil || (discovery == nil) != (failure != nil) {
		return fieldError("catalog")
	}
	if failure != nil {
		if err := catalogFailure(*failure, s.withDiscovery || catalog.Loaded.Revision == nil); err != nil {
			return err
		}
	}
	if s.withDiscovery && (discovery.Revision == "" || discovery.Candidates == nil) {
		return fieldError("catalog discovery")
	}
	if s.first == nil {
		s.first = &catalog
		if s.withDiscovery {
			s.result.Workspace, s.result.Revision = discovery.Workspace, discovery.Revision
		}
		return nil
	}
	if s.withDiscovery && s.result.Revision != discovery.Revision {
		return &APIError{StatusCode: http.StatusConflict, Code: protocol.ProblemCatalogChanged, Message: "the catalog changed during paging; refresh it"}
	}
	return expect("loaded catalog revision", s.sameLoadedRevision)(catalog)
}

// catalogFailure is why discovery failed, when the caller needs what it finds.
func catalogFailure(failure protocol.SafeReason, needed bool) error {
	switch {
	case failure.Code == "" || failure.Detail == "":
		return fieldError("catalog discovery failure")
	case needed:
		return &CatalogDiscoveryError{Code: failure.Code, Detail: failure.Detail}
	}
	return nil
}

func (s *catalogPageState) sameLoadedRevision(catalog protocol.Catalog) bool {
	first, loaded := s.first.Loaded.Revision, catalog.Loaded.Revision
	return (first == nil) == (loaded == nil) && value(first) == value(loaded)
}

func (s *catalogPageState) mergeDiscovery(catalog protocol.Catalog) {
	for _, candidate := range catalog.Discovery.Candidates {
		if s.seenCandidates[candidate.ID] {
			continue
		}
		s.seenCandidates[candidate.ID] = true
		if candidate.Kind == "extension" {
			s.result.Extensions[candidate.ID] = candidate.EffectiveEnabled
		}
		candidate.Kind = catalogKind(candidate.Kind)
		s.result.Candidates = append(s.result.Candidates, candidate)
	}
	for _, reason := range catalog.Discovery.Diagnostics {
		s.result.Diagnostics = append(s.result.Diagnostics, reason.Detail)
	}
}

func (s *catalogPageState) mergeCommandsAndPages(catalog protocol.Catalog) error {
	declared := catalog.Loaded.Commands
	if catalog.Loaded.Revision == nil {
		declared = slices.Concat(catalog.NativeCommands, declared)
	}
	for _, raw := range declared {
		command, err := decodeSessionCommand(raw)
		if err != nil {
			return err
		}
		if !s.seenCommands[command.ID] {
			s.seenCommands[command.ID] = true
			s.result.Commands = append(s.result.Commands, command)
		}
	}
	for _, page := range catalog.Pages {
		converted, err := pageValue(page)
		if err != nil {
			return err
		}
		s.result.Pages = append(s.result.Pages, converted)
	}
	return nil
}

func (s *catalogPageState) nextToken(catalog protocol.Catalog) *string {
	nextPages := []*string{catalog.Loaded.Next}
	if s.withDiscovery {
		nextPages = append(nextPages, catalog.Discovery.Next)
	}
	for _, next := range nextPages {
		if next != nil && !s.seenTokens[*next] {
			s.seenTokens[*next] = true
			s.pending = append(s.pending, *next)
		}
	}
	if len(s.pending) == 0 {
		return nil
	}
	token := &s.pending[0]
	s.pending = s.pending[1:]
	return token
}

func catalogKind(kind string) string {
	switch kind {
	case "extension":
		return "extensions"
	case "skill":
		return "skills"
	case "instruction":
		return "instructions"
	}
	return kind
}

type Model struct {
	ID, Label, CyberStatus, CyberDetail, DefaultEffort, DefaultEffortSource string
	Efforts, Input                                                          []string
	Context, MaxContext, Output                                             int
	Raised                                                                  bool
	// Listed is set on models the daemon's catalog returned, as opposed to
	// IDs a client only knows by name.
	Listed bool
	// CompactAt is the tokens every session compacts this model at; zero
	// follows the model's window.
	CompactAt int
}
type EffortResult struct {
	Effort, Message, ETag, DefaultEffort, DefaultEffortSource string
	Available                                                 []string
	Pending                                                   *PendingSwitch
}
type CompactAtResult struct {
	ContextWindow *int64
	Message, ETag string
}
type (
	ModelSelection struct {
		// Profiles are the saved profiles once the default is saved too.
		Profiles                                                   *config.Profiles
		Provider, Model, Protocol, Effort, Tier, ETag, CyberAccess string
	}
	ModelSelectionRequest struct {
		CyberAccess                                    *string // nil leaves mode implicit; empty explicitly selects Standard.
		Model, Provider, Effort, ETag, AttachmentToken string
	}
)

type ModelChangeRequest struct {
	CyberAccess                                *string
	Model, Provider, Effort, ETag, DefaultETag string
	// SaveEffort also saves the reasoning on the profile.
	SaveEffort bool
}

// ModelCapsRequest changes what is saved for one model in one write: raise its
// cap, set the window it compacts at, or clear that window with zero. A nil
// field is left as it is.
type ModelCapsRequest struct {
	Model, ETag string
	Raise       *bool
	CompactAt   *int
}

// PatchSessionEffort changes only the saved reasoning choice for one session.
// An ACP attachment token may authorize this model-scoped setting.
func PatchSessionEffort(ctx context.Context, conn *Connection, id, effort, token string) (SessionConfiguration, error) {
	return patchCurrentSession(ctx, conn, id, protocol.PatchSessionParams{AlbedoAttachmentToken: optionalText(token)}, protocol.SessionPatch{Effort: protocol.SetNullablePatch(effort)})
}

func PatchSessionContextWindow(ctx context.Context, conn *Connection, id string, tokens *int, token string) (SessionConfiguration, error) {
	return patchCurrentSession(ctx, conn, id, protocol.PatchSessionParams{AlbedoAttachmentToken: optionalText(token)}, protocol.SessionPatch{ContextWindow: nullablePatch(int64Pointer(tokens))})
}

func ListProfileModels(ctx context.Context, conn *Connection, profile config.Settings) ([]Model, error) {
	if profile.ProfileName != "" {
		return listModels(ctx, conn, protocol.ListModelsParams{ProviderProfile: &profile.ProfileName})
	}
	return ListModels(ctx, conn, profile.Extension, profile.BaseURL)
}

// ListSessionProfileModels binds capability metadata to this session's exact account.
// Generic profile catalog results must never be used to offer a Blue action.
func ListSessionProfileModels(ctx context.Context, conn *Connection, session, profile string) ([]Model, error) {
	if session == "" || profile == "" {
		return nil, fieldError("session model catalog scope")
	}
	return listModels(ctx, conn, protocol.ListModelsParams{Session: &session, ProviderProfile: &profile})
}

type SessionModelMetadata struct {
	ProfileEffort string
	Model         Model
}

// SessionProfileModel looks up an exact ID, including models absent from the listing.
func SessionProfileModel(ctx context.Context, conn *Connection, session, profile, id string) (Model, error) {
	rows, err := listModels(ctx, conn, protocol.ListModelsParams{Session: &session, ProviderProfile: &profile, Model: &id})
	if err != nil {
		return Model{}, err
	}
	for _, model := range rows {
		if model.ID == id {
			return model, nil
		}
	}
	return Model{}, fmt.Errorf("model %q has no metadata", id)
}

// ModelMetadata reads presentation and capability facts for this session's account.
func (c *ChatClient) ModelMetadata(ctx context.Context, profile, id string) (SessionModelMetadata, error) {
	model, err := SessionProfileModel(ctx, c.conn, c.agentID, profile, id)
	if err != nil {
		return SessionModelMetadata{}, err
	}
	profiles, err := ProviderProfiles(ctx, c.conn)
	if err != nil {
		return SessionModelMetadata{}, err
	}
	profileEffort := ""
	if effort := profiles.Providers[profile].Effort; effort != nil {
		profileEffort = *effort
	}
	return SessionModelMetadata{Model: model, ProfileEffort: profileEffort}, nil
}

func ListModels(ctx context.Context, conn *Connection, provider, endpoint string) ([]Model, error) {
	return listModels(ctx, conn, protocol.ListModelsParams{Provider: &provider, Endpoint: optionalText(endpoint)})
}

func listModels(ctx context.Context, conn *Connection, params protocol.ListModelsParams) ([]Model, error) {
	result := []Model{}
	params.Limit = new(int64(200))
	op := operation{Name: "list models", BuildRequest: protocol.NewListModelsRequest(&params), Policy: readRecovery}
	for page, err := range requestPages(ctx, conn, op, &params.Next, func(page protocol.ModelPage) *string { return page.Next }) {
		if err != nil {
			return nil, err
		}
		for _, row := range page.Items {
			if row.ID == "" {
				return nil, fieldError("model")
			}
			model := Model{DefaultEffortSource: value(row.DefaultEffortSource), DefaultEffort: value(row.DefaultEffort), ID: row.ID, Label: row.Label, Listed: true, Efforts: row.Efforts, Input: row.InputModalities, Context: int(value(row.DefaultContextTokens)), MaxContext: int(value(row.MaxContextTokens)), Output: int(value(row.MaxOutputTokens)), Raised: row.Raised, CompactAt: int(value(row.CompactAt))}
			if row.CyberAccess != nil {
				model.CyberStatus, model.CyberDetail = row.CyberAccess.Status, value(row.CyberAccess.Detail)
			}
			result = append(result, model)
		}
	}
	return result, nil
}

func SelectModel(ctx context.Context, conn *Connection, id string, request ModelSelectionRequest) (ModelSelection, error) {
	body := protocol.SessionPatch{}
	if request.Model != "" {
		body.Model = protocol.SetPatch(request.Model)
	}
	if request.CyberAccess != nil {
		body.CyberAccess = nullablePatch(optionalText(*request.CyberAccess))
	}
	if request.Provider != "" {
		body.ProviderProfile = protocol.SetPatch(request.Provider)
	}
	if request.Effort != "" {
		body.Effort = protocol.SetNullablePatch(request.Effort)
	}
	session, err := patchSession(ctx, conn, id, protocol.PatchSessionParams{IfMatch: request.ETag, AlbedoAttachmentToken: optionalText(request.AttachmentToken)}, body)
	return ModelSelection{Provider: value(session.Value.ProviderProfile), Model: value(session.Value.Model), Effort: value(session.Value.Effort), Tier: value(session.Value.Tier), CyberAccess: value(session.Value.CyberAccess), ETag: session.ETag}, err
}

// ChangeModel switches the session, then has new sessions start on the same
// profile and model. When only the second step fails, the returned selection
// is the session's new one.
func ChangeModel(ctx context.Context, conn *Connection, id string, request ModelChangeRequest) (ModelSelection, error) {
	selection, err := SelectModel(ctx, conn, id, ModelSelectionRequest{Model: request.Model, Provider: request.Provider, Effort: request.Effort, ETag: request.ETag, CyberAccess: request.CyberAccess})
	if err != nil {
		return selection, err
	}
	// A change waiting for the turn to end still reports the model before it.
	profileChange := protocol.ProviderProfilePatch{Model: protocol.SetPatch(request.Model)}
	// Inherit follows the existing profile choice. Saving the model must
	// not turn that choice into a new reasoning override.
	if request.SaveEffort && request.Effort != "inherit" {
		profileChange.Effort = nullablePatch(optionalText(request.Effort))
	}
	change, err := patchSettings[protocol.ProviderSettingsChange](ctx, conn, "providers", request.DefaultETag, protocol.ProviderSettingsPatch{
		DefaultProfile: protocol.SetNullablePatch(request.Provider),
		Profiles:       protocol.SetPatch(map[string]*protocol.ProviderProfilePatch{request.Provider: &profileChange}),
	})
	if err != nil {
		return selection, fmt.Errorf("switched session; saving the default model: %w", err)
	}
	profiles := profilesValue(change.Resource.Value, change.Resource.ETag)
	selection.Profiles = &profiles
	return selection, nil
}

// SetModelCaps saves the changes in request and returns the settings' new ETag.
func SetModelCaps(ctx context.Context, conn *Connection, request ModelCapsRequest) (string, error) {
	if request.Model == "" {
		return "", fieldError("model")
	}
	patch := map[string]any{}
	if request.Raise != nil {
		patch["raised_caps"] = map[string]bool{request.Model: *request.Raise}
	}
	if request.CompactAt != nil {
		patch["compact_at"] = map[string]*int{request.Model: optionalWindow(*request.CompactAt)}
	}
	change, err := patchSettings[protocol.ModelSettingsChange](ctx, conn, "models", request.ETag, patch)
	return change.Resource.ETag, err
}

// optionalWindow is a window for the settings patch, null for none.
func optionalWindow(tokens int) *int {
	if tokens == 0 {
		return nil
	}
	return &tokens
}

func ReadEffort(ctx context.Context, conn *Connection, session Session) (EffortResult, error) {
	models, err := listModels(ctx, conn, protocol.ListModelsParams{Model: &session.Model, ProviderProfile: optionalText(session.Provider)})
	if err != nil {
		return EffortResult{}, err
	}
	for _, model := range models {
		if model.ID == session.Model {
			return EffortResult{Effort: session.Effort, DefaultEffort: model.DefaultEffort, DefaultEffortSource: model.DefaultEffortSource, Available: model.Efforts}, nil
		}
	}
	return EffortResult{}, fmt.Errorf("model %q has no metadata", session.Model)
}

// SelectEffort clears the preference when effort is empty.
func SelectEffort(ctx context.Context, conn *Connection, session Session, effort string) (EffortResult, error) {
	result, err := patchSession(ctx, conn, session.ID, protocol.PatchSessionParams{IfMatch: session.ETag}, protocol.SessionPatch{Effort: nullablePatch(optionalText(effort))})
	waits := result.Pending != nil && result.Pending.Effort != nil
	return EffortResult{Effort: value(result.Value.Effort), Message: savedMessage("Effort", waits), ETag: result.ETag, Pending: result.Pending}, err
}

// maxContextWindow is the daemon's ceiling on a session window (context_limits.is_window).
const maxContextWindow = 100_000_000

// ParseTokenWindow parses a positive token count such as 100k, 1.5m, or 250000.
func ParseTokenWindow(raw string) (int64, error) {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	cleaned = strings.ReplaceAll(strings.ReplaceAll(cleaned, "_", ""), ",", "")
	cleaned, multiplier := splitTokenMultiplier(cleaned)
	var tokens int64
	if wholeText, fracText, hasDot := strings.Cut(cleaned, "."); hasDot {
		parsed, ok := parseFractionalTokenWindow(wholeText, fracText, multiplier)
		if !ok {
			return 0, invalidTokenWindowError(raw)
		}
		tokens = parsed
	} else {
		whole, err := strconv.ParseInt(cleaned, 10, 64)
		if err != nil {
			return 0, invalidTokenWindowError(raw)
		}
		tokens = whole * multiplier
	}
	if tokens <= 0 || tokens > maxContextWindow {
		return 0, invalidTokenWindowError(raw)
	}
	return tokens, nil
}

func splitTokenMultiplier(cleaned string) (string, int64) {
	if trimmed, ok := strings.CutSuffix(cleaned, "k"); ok {
		return trimmed, 1000
	}
	if trimmed, ok := strings.CutSuffix(cleaned, "m"); ok {
		return trimmed, 1_000_000
	}
	return cleaned, 1
}

func parseFractionalTokenWindow(wholeText, fracText string, multiplier int64) (int64, bool) {
	if multiplier == 1 || wholeText == "" || fracText == "" {
		return 0, false
	}
	whole, err := strconv.ParseInt(wholeText, 10, 64)
	if err != nil || whole < 0 {
		return 0, false
	}
	frac, err := strconv.ParseInt(fracText, 10, 64)
	if err != nil || frac < 0 {
		return 0, false
	}
	scale := int64(1)
	for range len(fracText) {
		scale *= 10
	}
	if scale > multiplier {
		return 0, false
	}
	return whole*multiplier + frac*(multiplier/scale), true
}

func invalidTokenWindowError(raw string) error {
	return fmt.Errorf("expected a positive token count such as 100k, 250000, or 1m, not %s", raw)
}

// ReadCompactAt reports the window the session compacts against, in the
// daemon's words.
func ReadCompactAt(ctx context.Context, conn *Connection, session Session) (CompactAtResult, error) {
	snapshot, err := GetContextSnapshot(ctx, conn, session.ID)
	return snapshot.Window, err
}

// SelectCompactAt sets or clears the session's context window override.
func SelectCompactAt(ctx context.Context, conn *Connection, session Session, raw string) (CompactAtResult, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	var window *int64
	if trimmed != "default" && trimmed != "reset" && trimmed != "off" {
		parsed, err := ParseTokenWindow(raw)
		if err != nil {
			return CompactAtResult{}, err
		}
		window = &parsed
	}
	result, err := SetContextWindow(ctx, conn, session.ID, session.ETag, window)
	if err != nil {
		return CompactAtResult{}, err
	}
	if window != nil {
		return CompactAtResult{ContextWindow: result.Value.ContextWindow, Message: fmt.Sprintf("Context window for this session set to %d tokens.", *window), ETag: result.ETag}, nil
	}
	return CompactAtResult{ContextWindow: nil, Message: "Restored the model's default context window for this session.", ETag: result.ETag}, nil
}

// ResolveSessionModel keeps a manual ID in the observed session profile, or
// selects an explicitly named configured profile. The daemon validates the ID
// and computes the available reasoning efforts.
func ResolveSessionModel(profiles config.Profiles, requested string) (string, string, error) {
	if strings.TrimSpace(requested) == "" {
		return "", "", errors.New("enter a model ID")
	}
	for _, name := range profiles.ChatNames() {
		if model, explicit := strings.CutPrefix(requested, name+"/"); explicit {
			if model == "" {
				return "", "", fmt.Errorf("enter a model ID after %s/", name)
			}
			return name, model, nil
		}
	}
	if _, configured := profiles.Providers[profiles.Active]; !configured {
		return "", "", errors.New("the session's provider is not configured; run /accounts")
	}
	return profiles.Active, requested, nil
}

// The rotation modes a service's accounts take. A profile stores one of
// them beside its account_ids.
const (
	RotationFailover = "failover"
	RotationSpread   = "spread"
	RotationFirst    = "first"
)

// ServiceRotation is how a service's sign-in accounts are used, read from
// its profiles the way every client reads it: the lead profile is the
// default when it runs this extension, else the first by name with an
// account list, else the first by name. The order is the lead's list (ids
// that still exist) followed by the service's other accounts in the order
// given; the mode is the lead's rotation when it has a list. A lead with one
// account, pinned or automatic, never switches, which reads as first.
func ServiceRotation(extension string, profiles config.Profiles, accounts []string) (order []string, mode string) {
	lead, ok := leadProfile(extension, profiles)
	mode = RotationFailover
	if ok {
		for _, id := range lead.AccountIDs {
			if slices.Contains(accounts, id) && !slices.Contains(order, id) {
				order = append(order, id)
			}
		}
		switch {
		case len(lead.AccountIDs) > 0:
			mode = cmp.Or(lead.Rotation, RotationFailover)
		case len(accounts) > 1:
			mode = RotationFirst
		}
	}
	for _, id := range accounts {
		if !slices.Contains(order, id) {
			order = append(order, id)
		}
	}
	return order, mode
}

func leadProfile(extension string, profiles config.Profiles) (config.Settings, bool) {
	if s, ok := profiles.Providers[profiles.Active]; ok && profileExtension(s) == extension {
		return s, true
	}
	names := slices.Sorted(maps.Keys(profiles.Providers))
	var first *config.Settings
	for _, name := range names {
		s := profiles.Providers[name]
		if profileExtension(s) != extension {
			continue
		}
		if len(s.AccountIDs) > 0 {
			return s, true
		}
		if first == nil {
			first = &s
		}
	}
	if first == nil {
		return config.Settings{}, false
	}
	return *first, true
}

func profileExtension(s config.Settings) string { return cmp.Or(s.Extension, "openai") }

// RotationTargets are the profiles a service's rotation is written to: every
// profile of the extension except those pinned to one account, an override
// kept under advanced setups, and those holding a key of their own, which
// do not sign in.
func RotationTargets(extension string, profiles config.Profiles) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(profiles.Providers)) {
		s := profiles.Providers[name]
		if profileExtension(s) == extension && s.AccountID == nil && !s.HasKey {
			names = append(names, name)
		}
	}
	return names
}

// RotationPatch is the providers settings patch that gives a service the
// order and mode: every target profile takes the list and the mode, and
// drops any pin. It is nil when no profile would change.
func RotationPatch(extension string, profiles config.Profiles, order []string, mode string) *protocol.ProviderSettingsPatch {
	targets := RotationTargets(extension, profiles)
	if len(targets) == 0 {
		return nil
	}
	patch := map[string]*protocol.ProviderProfilePatch{}
	for _, name := range targets {
		patch[name] = &protocol.ProviderProfilePatch{AccountIDs: protocol.SetNullablePatch(slices.Clone(order)), Rotation: protocol.SetPatch(mode), AccountID: protocol.ClearPatch[string]()}
	}
	return &protocol.ProviderSettingsPatch{Profiles: protocol.SetPatch(patch)}
}

// SaveServiceRotation writes a service's order and mode in one patch. It
// reports false when no profile runs the service, so nothing was written.
func SaveServiceRotation(ctx context.Context, conn *Connection, extension string, profiles config.Profiles, order []string, mode string) (bool, error) {
	body := RotationPatch(extension, profiles, order, mode)
	if body == nil {
		return false, nil
	}
	_, err := patchSettings[protocol.ProviderSettingsChange](ctx, conn, "providers", profiles.ETag, body)
	return true, err
}

// ProxyCatalog is the model list advertised by the proxy extension.
type ProxyCatalog struct {
	Data []struct {
		ID       string `json:"id"`
		Provider string `json:"owned_by"`
	} `json:"data"`
	Errors []struct {
		Profile string `json:"profile"`
		Message string `json:"message"`
	} `json:"errors"`
}

func ListProxyModels(ctx context.Context, conn *Connection) (ProxyCatalog, error) {
	return requestJSON[ProxyCatalog](ctx, conn, operation{Name: "list proxy models", Method: http.MethodGet, Path: "/extensions/proxy/v1/models", Policy: readRecovery})
}

// AgentEnquiry is how far the daemon got asking a profile's agent what it
// offers. State is asking, signing_in, answered, failed or cancelled.
type AgentEnquiry protocol.AgentEnquiry

// AgentModel is a model an agent offers, under the name the agent gives it.
type AgentModel = protocol.AgentEnquiryModel

// Running reports an enquiry the agent has not answered yet.
func (e AgentEnquiry) Running() bool { return e.State == "asking" || e.State == "signing_in" }

// BeginAgentEnquiry asks the agent a profile named name would run with agent
// saved, without saving it. An enquiry already running for that agent is
// joined. The agent may open a browser on the daemon's machine to sign in.
func BeginAgentEnquiry(ctx context.Context, conn *Connection, name, extension string, agent config.Agent) (AgentEnquiry, error) {
	patch := agentPatch(agent)
	return requestAgentEnquiry(ctx, conn, name, operation{Name: "ask agent", BuildRequest: protocol.NewBeginAgentEnquiryRequest(name), Body: protocol.AgentEnquiryRequest{Extension: &extension, Agent: &patch}, Policy: noRecovery})
}

// ReadAgentEnquiry reads how far the enquiry of the profile named name is.
func ReadAgentEnquiry(ctx context.Context, conn *Connection, name string) (AgentEnquiry, error) {
	return requestAgentEnquiry(ctx, conn, name, operation{Name: "read agent enquiry", BuildRequest: protocol.NewGetAgentEnquiryRequest(name), Policy: readRecovery})
}

// CancelAgentEnquiry gives a running enquiry up, which ends its agent and a
// sign-in the agent waits for. One that finished stays as it is.
func CancelAgentEnquiry(ctx context.Context, conn *Connection, name string) error {
	return requestDone(ctx, conn, operation{Capability: "agent_enquiries", Name: "cancel agent enquiry", BuildRequest: protocol.NewCancelAgentEnquiryRequest(name), Policy: noRecovery})
}

func requestAgentEnquiry(ctx context.Context, conn *Connection, name string, op operation) (AgentEnquiry, error) {
	op.Capability = "agent_enquiries"
	enquiry, err := requestJSON(ctx, conn, op, expect("enquiry profile", func(wire protocol.AgentEnquiry) bool { return wire.Profile == name }))
	return AgentEnquiry(enquiry), err
}
