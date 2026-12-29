// Package config defines CLI settings and validates values before they are
// submitted to the daemon. The daemon owns persistence and credentials.
package config

import (
	"errors"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

var providerNameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// HomeDir returns the albedo configuration directory.
func HomeDir() string {
	if env := os.Getenv("ALBEDO_HOME"); env != "" {
		abs, err := filepath.Abs(env)
		if err == nil {
			return abs
		}
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".albedo"
	}
	return filepath.Join(home, ".albedo")
}

// Settings represents a provider configuration. Its api key lives in the
// daemon's credential store. APIKey carries a newly entered draft value;
// HasKey is presence metadata returned by the daemon.
type Settings struct {
	// Agent is set on a profile whose turns an external agent runs.
	Agent       *Agent  `json:"agent,omitempty"`
	ProfileName string  `json:"-"`
	Enabled     *bool   `json:"enabled,omitempty"`
	Effort      *string `json:"effort,omitempty"`
	ImageEdge   *int    `json:"image_edge,omitempty"`
	AccountID   *string `json:"account_id,omitempty"`
	Project     *string `json:"project,omitempty"`
	Location    *string `json:"location,omitempty"`
	// Rotation is how AccountIDs is used: failover, spread or first. Empty
	// is the daemon's default, failover.
	Rotation   string   `json:"rotation,omitempty"`
	Extension  string   `json:"extension,omitempty"`
	API        string   `json:"api,omitempty"`
	BaseURL    string   `json:"baseUrl,omitempty"`
	APIKey     string   `json:"apiKey,omitempty"`
	Model      string   `json:"model"`
	Protocol   string   `json:"protocol"`
	AccountIDs []string `json:"account_ids,omitempty"`
	HasKey     bool     `json:"hasKey,omitempty"`
	// NoChat marks a profile that only scores lines or embeds text, so it is
	// never offered as a model or a default.
	NoChat bool `json:"-"`
}

func (s Settings) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// Agent is how a profile starts the external agent that runs its turns: a
// program that speaks the Agent Client Protocol over its stdio. The agent
// signs in by itself, so the profile has no key or account.
type Agent struct {
	// Env adds variables to the agent's environment. A nil value removes
	// the saved variable when the profile is saved.
	Env map[string]*AgentValue `json:"env,omitempty"`
	// Mode is the agent's mode option. Empty keeps the agent's own.
	Mode string `json:"mode,omitempty"`
	// Flavor names an agent the daemon starts in a way of its own, and is
	// empty for any other agent.
	Flavor string `json:"flavor,omitempty"`
	// Fallback names the profile that sends the session's own requests, such
	// as titles.
	Fallback string `json:"fallback,omitempty"`
	// Command is the program, then its arguments.
	Command []string `json:"command"`
	// Models are the ids offered before the agent has reported its own.
	Models []string `json:"models,omitempty"`
}

// AgentValue is one variable of an agent's environment: a literal, or with
// FromEnv the name of a variable the daemon reads from its own environment.
type AgentValue struct {
	Value   string `json:"value"`
	FromEnv bool   `json:"fromEnv,omitempty"`
}

// The flavors a saved agent can have: Google's `agy acp` and `omp acp`.
const (
	AgentAntigravity = "antigravity"
	AgentOhMyPi      = "omp"
)

var agentVariableRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,255}$`)

// validate checks what the daemon would refuse without saying why.
func (a Agent) validate() error {
	if len(a.Command) == 0 || strings.TrimSpace(a.Command[0]) == "" {
		return errors.New("the agent needs a command to start it")
	}
	for name, value := range a.Env {
		if !agentVariableRegex.MatchString(name) {
			return errors.New("environment variable names use letters, digits and underscores: " + name)
		}
		if value != nil && value.FromEnv && !agentVariableRegex.MatchString(value.Value) {
			return errors.New(name + " must name a variable of the daemon's environment after $")
		}
	}
	return nil
}

func validateModel(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || len(trimmed) > 512 || strings.ContainsFunc(trimmed, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", errors.New("model ID must be 1–512 characters and contain no control characters")
	}
	return trimmed, nil
}

func validateAPIKey(key string) error {
	if strings.ContainsFunc(key, func(r rune) bool { return unicode.IsSpace(r) || r < 0x20 || r == 0x7f }) {
		return errors.New("API key must not contain spaces or control characters")
	}
	return nil
}

func validateProviderEndpoint(extension, api, baseURL string) (string, error) {
	if extension == "bedrock" && api != "" && api != "messages" && api != "converse" {
		return "", errors.New("the Bedrock API must be messages or converse")
	}
	var endpoint string
	if baseURL != "" {
		var err error
		endpoint, err = ValidateEndpoint(baseURL)
		if err != nil {
			return "", err
		}
	}
	if (extension == "openai" || extension == "anthropic-api") && endpoint == "" {
		return "", errors.New("provider needs an API base URL")
	}
	return endpoint, nil
}

// Validate checks whether the Settings instance is valid.
func (s Settings) Validate() (Settings, error) {
	if s.Protocol != "responses" && s.Protocol != "chat_completions" {
		return s, errors.New("protocol must be responses or chat_completions")
	}

	model, err := validateModel(s.Model)
	if err != nil {
		return s, err
	}

	extension := s.Extension
	if extension == "" {
		extension = "openai"
	}

	endpoint, err := validateProviderEndpoint(extension, s.API, s.BaseURL)
	if err != nil {
		return s, err
	}

	if err := validateAPIKey(s.APIKey); err != nil {
		return s, err
	}
	if s.Agent != nil {
		if err := s.Agent.validate(); err != nil {
			return s, err
		}
	}

	return Settings{
		ProfileName: s.ProfileName, Enabled: s.Enabled, Effort: s.Effort, ImageEdge: s.ImageEdge, AccountID: s.AccountID, AccountIDs: s.AccountIDs, Rotation: s.Rotation, Project: s.Project, Location: s.Location,
		Extension: extension,
		API:       s.API,
		BaseURL:   endpoint,
		APIKey:    s.APIKey,
		HasKey:    s.HasKey,
		NoChat:    s.NoChat,
		Model:     model,
		Protocol:  s.Protocol,
		Agent:     s.Agent,
	}, nil
}

// ValidateProviderName validates a profile name.
func ValidateProviderName(value string) (string, error) {
	name := strings.TrimSpace(value)
	if !providerNameRegex.MatchString(name) {
		return "", errors.New("provider name must start with a letter or number and use only letters, numbers, dots, underscores, or hyphens (1–64 characters)")
	}
	return name, nil
}

// ValidateEndpoint parses and validates an HTTP/HTTPS API endpoint without query, credentials, or fragment.
func ValidateEndpoint(value string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("enter an HTTP or HTTPS API base URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("enter an HTTP or HTTPS API base URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("use an HTTP or HTTPS API base URL without credentials, a query, or a fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// Profiles represents the stored provider configuration.
type Profiles struct {
	ETag      string              `json:"-"`
	Providers map[string]Settings `json:"providers"`
	Active    string              `json:"active,omitempty"`
}

// ChatNames lists the profiles that can run a session, by name with the
// active one first.
func (p Profiles) ChatNames() []string {
	names := slices.DeleteFunc(slices.Sorted(maps.Keys(p.Providers)), func(name string) bool { return p.Providers[name].NoChat })
	if i := slices.Index(names, p.Active); i > 0 {
		names = append([]string{p.Active}, slices.Delete(names, i, i+1)...)
	}
	return names
}
