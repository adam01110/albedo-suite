package accounts

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/platform/config"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/terminalclient/widgets"
	"albedo/cli/internal/terminalui"
	"albedo/cli/internal/tui/screens/screenstate"
	"albedo/cli/internal/tui/screens/settings/forms"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type customProvider struct {
	// Agent makes the row an external agent's: the form starts from it and
	// asks for no endpoint or key, since the agent signs in by itself.
	Agent *config.Agent
	// AgentSignIn is what a person does to sign in to the agent by hand.
	AgentSignIn   string
	ID            string
	Label         string
	Detail        string
	Extension     string
	DefaultName   string
	DefaultURL    string
	FixedProtocol string
	// FixedAPI selects an extension-owned API without changing replay protocol.
	FixedAPI string
	// DefaultProtocol preselects a protocol the person can still change, for
	// a row that shares its extension with the generic OpenAI-compatible one.
	DefaultProtocol string
	// FixedEndpoint skips the base url: the extension knows where it sends.
	FixedEndpoint bool
	// Scoped asks for a cloud project and location instead of a base url and
	// api key: the extension signs in with credentials the daemon host holds.
	Scoped bool
	// Optional lets the base url and api key stay blank, so the extension
	// falls back to the daemon host's own environment.
	Optional bool
	// NoChat saves a profile that only scores lines or embeds text. It never
	// becomes the default, needs no protocol, and may have no key.
	NoChat bool
}

var customProviders = []customProvider{
	{
		ID:            albedoRow,
		Label:         "albedo",
		Detail:        "another albedo's models",
		Extension:     albedoProvider,
		DefaultName:   "albedo",
		FixedProtocol: "responses",
	},
	{
		ID:            "add-anthropic-api",
		Label:         "Anthropic-compatible",
		Detail:        "your own base URL and bearer token",
		Extension:     "anthropic-api",
		DefaultName:   "anthropic-api",
		DefaultURL:    "https://api.anthropic.com/v1",
		FixedProtocol: "chat_completions",
	},
	{
		ID:              "add-alibaba",
		Label:           "Alibaba",
		Detail:          "Qwen, DeepSeek, GLM",
		Extension:       "openai",
		DefaultName:     "alibaba",
		DefaultURL:      "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1",
		DefaultProtocol: "chat_completions",
	},
	{
		ID:            "add-opencode-go",
		Label:         "OpenCode Go",
		Detail:        "Qwen, GLM, Kimi, DeepSeek, MiMo",
		Extension:     "opencode-go",
		DefaultName:   "opencode-go",
		DefaultURL:    "https://opencode.ai/inference/go/v1",
		FixedProtocol: "chat_completions",
	},
	{
		ID:            "add-opencode-zen",
		Label:         "OpenCode Zen",
		Detail:        "free models need no key",
		Extension:     "opencode-zen",
		DefaultName:   "opencode-zen",
		DefaultURL:    "https://opencode.ai/zen/v1",
		FixedProtocol: "chat_completions",
		Optional:      true,
	},
	{
		ID:            "add-nexus",
		Label:         "Fireworks",
		Detail:        "router models with ultrafast, spot and flex tiers",
		Extension:     "nexus",
		DefaultName:   "nexus",
		DefaultURL:    "https://api.fireworks.ai/inference/v1",
		FixedProtocol: "responses",
	},
	{
		ID:            "add-perplexity",
		Label:         "Perplexity",
		Detail:        "agent API and web search",
		Extension:     "perplexity",
		DefaultName:   "perplexity",
		DefaultURL:    "https://api.perplexity.ai/v1",
		FixedProtocol: "responses",
	},
	{
		ID:            "add-mistral",
		Label:         "Mistral",
		Detail:        "Mistral, Devstral, Magistral",
		Extension:     "mistral",
		DefaultName:   "mistral",
		DefaultURL:    "https://api.mistral.ai/v1",
		FixedProtocol: "chat_completions",
	},
	{
		ID:            "add-github-copilot",
		Label:         "GitHub Copilot",
		Detail:        "gpt, claude, gemini, grok",
		Extension:     "github-copilot",
		DefaultName:   "github-copilot",
		DefaultURL:    "https://api.githubcopilot.com",
		FixedProtocol: "chat_completions",
		Optional:      true,
	},
	{
		ID:            "add-anthropic",
		Label:         "Anthropic API",
		Detail:        "API key · Claude models",
		Extension:     "claude",
		DefaultName:   "anthropic",
		FixedProtocol: "chat_completions",
		FixedEndpoint: true,
	},
	{
		ID:            "add-stencil",
		Label:         "Stencil",
		Detail:        "picks the lines that answer a question; no chat",
		Extension:     "stencil",
		DefaultName:   "stencil",
		DefaultURL:    "https://cloud.stencil.so/v1",
		FixedProtocol: "chat_completions",
		NoChat:        true,
	},
	{
		ID:            "add-bedrock",
		Label:         "Amazon Bedrock",
		Detail:        "AWS credentials · Claude models",
		Extension:     "bedrock",
		DefaultName:   "bedrock",
		FixedProtocol: "chat_completions",
		Optional:      true,
	},
	{
		ID:            "add-bedrock-converse",
		Label:         "Amazon Bedrock Converse",
		Detail:        "AWS credentials · Converse API",
		Extension:     "bedrock",
		DefaultName:   "bedrock-converse",
		FixedProtocol: "chat_completions",
		FixedAPI:      "converse",
		Optional:      true,
	},
	{
		ID:            "add-google-ai-studio",
		Label:         "Google AI Studio",
		Detail:        "API key · Gemini models",
		Extension:     "google-ai-studio",
		DefaultName:   "google-ai-studio",
		DefaultURL:    "https://generativelanguage.googleapis.com/v1beta",
		FixedProtocol: "chat_completions",
		Optional:      true,
	},
	{
		ID:            "add-vertex",
		Label:         "Google Vertex AI",
		Detail:        "application default credentials",
		Extension:     "vertex",
		DefaultName:   "vertex",
		FixedProtocol: "chat_completions",
		Scoped:        true,
	},
	{
		ID:              "add-ollama",
		Label:           "Ollama Cloud",
		Detail:          "ollama.com cloud models",
		Extension:       "openai",
		DefaultName:     "ollama-cloud",
		DefaultURL:      "https://ollama.com/v1",
		DefaultProtocol: "chat_completions",
	},
	{
		ID:              "add-openrouter",
		Label:           "OpenRouter",
		Detail:          "models from many providers",
		Extension:       "openai",
		DefaultName:     "openrouter",
		DefaultURL:      "https://openrouter.ai/api/v1",
		DefaultProtocol: "chat_completions",
	},
	{
		ID:         "add-openai",
		Label:      "OpenAI-compatible",
		Detail:     "your own base URL and api key",
		Extension:  "openai",
		DefaultURL: "https://api.openai.com/v1",
	},
	{
		ID:            "add-embeddings",
		Label:         "Embedding server",
		Detail:        "an OpenAI-compatible endpoint that only embeds",
		Extension:     "openai",
		DefaultName:   "embeddings",
		FixedProtocol: "chat_completions",
		NoChat:        true,
	},
	{
		ID:            "add-agy",
		Label:         "Antigravity",
		Detail:        "Gemini and Claude models",
		Extension:     "acp",
		DefaultName:   "agy",
		FixedProtocol: "responses",
		Agent:         &config.Agent{Command: []string{"agy", "acp"}, Flavor: config.AgentAntigravity},
		AgentSignIn:   "run `agy login`",
	},
	{
		ID:            "add-omp",
		Label:         "omp",
		Detail:        "the oh-my-pi coding agent",
		Extension:     "acp",
		DefaultName:   "omp",
		FixedProtocol: "responses",
		Agent:         &config.Agent{Command: []string{"omp", "acp"}, Flavor: config.AgentOhMyPi},
		AgentSignIn:   "run `omp` and use `/login`",
	},
	{
		ID:            otherAgentRow,
		Label:         "Other ACP agent",
		Detail:        "any CLI that speaks the Agent Client Protocol",
		Extension:     "acp",
		DefaultName:   "agent",
		FixedProtocol: "responses",
		Agent:         &config.Agent{},
	},
}

// facts are what an add row's pane says: which extension it configures, where
// it sends by default, and what it will ask for.
func (p customProvider) facts() []loginFact {
	facts := []loginFact{{"extension", p.Extension}}
	if p.Agent != nil {
		if len(p.Agent.Command) > 0 {
			facts = append(facts, loginFact{"command", strings.Join(p.Agent.Command, " ")})
		}
		return append(facts, loginFact{"auth", "the agent's own sign-in"}, loginFact{"asks for", "its command, then a model it lists"})
	}
	switch {
	case p.DefaultURL != "":
		facts = append(facts, loginFact{"endpoint", p.DefaultURL})
	case p.FixedEndpoint:
		facts = append(facts, loginFact{"endpoint", "fixed"})
	}
	if p.FixedAPI != "" {
		facts = append(facts, loginFact{"api", p.FixedAPI})
	}
	if p.FixedProtocol != "" {
		facts = append(facts, loginFact{"protocol", p.FixedProtocol})
	}
	switch {
	case p.Scoped:
		facts = append(facts, loginFact{"auth", "application default credentials"}, loginFact{"asks for", "project and location"})
	case p.Extension == "anthropic-api":
		facts = append(facts, loginFact{"auth", "bearer token"})
	case p.Optional:
		facts = append(facts, loginFact{"auth", "api key, or none"})
	default:
		facts = append(facts, loginFact{"auth", "api key"})
	}
	return facts
}

// draft is a new profile as this row starts it: its extension, API, default
// endpoint and protocol.
func (p customProvider) draft() config.Settings {
	draft := config.Settings{Extension: p.Extension, API: p.FixedAPI, BaseURL: p.DefaultURL, Protocol: cmp.Or(p.FixedProtocol, p.DefaultProtocol, "responses"), NoChat: p.NoChat}
	if p.Agent != nil {
		agent := *p.Agent
		draft.Agent = &agent
	}
	return draft
}

func customProviderByID(id string) (customProvider, bool) {
	for _, p := range customProviders {
		if p.ID == id {
			return p, true
		}
	}
	return customProvider{}, false
}

// knownAgents are the rows of the agents the daemon starts in a way of their
// own, one for each flavor.
func knownAgents() []customProvider {
	var known []customProvider
	for _, p := range customProviders {
		if p.Agent != nil && p.Agent.Flavor != "" {
			known = append(known, p)
		}
	}
	return known
}

// agentLabel is what the clients call an agent of flavor, or "other" for one
// with none.
func agentLabel(flavor string) string {
	for _, p := range knownAgents() {
		if p.Agent.Flavor == flavor {
			return p.Label
		}
	}
	return cmp.Or(flavor, "other")
}

// customFor finds the api-key provider row for an extension, the first row
// with it. Rows that share an extension must agree on the flags read through
// here.
func customFor(extension string) (customProvider, bool) {
	i := slices.IndexFunc(customProviders, func(p customProvider) bool { return p.Extension == extension })
	if i < 0 {
		return customProvider{}, false
	}
	return customProviders[i], true
}

// custom is the row for the draft's extension, since a draft does not
// remember which row began it.
func (m *Model) custom() (customProvider, bool) {
	return customFor(m.Draft.Extension)
}

func (m *Model) optionalKey() bool {
	p, _ := m.custom()
	return p.Optional || m.Draft.NoChat
}

func (m *Model) isFixedProtocol() bool {
	p, ok := m.custom()
	return ok && p.FixedProtocol != "" || m.Draft.NoChat
}

// askEndpoint asks for the base url, or straight for the api key when the
// extension has a fixed endpoint.
func (m *Model) askEndpoint() tea.Cmd {
	if m.Draft.Agent != nil {
		return m.askAgent()
	}
	p, _ := m.custom()
	switch {
	case p.Scoped:
		return m.askProject()
	case p.FixedEndpoint:
		return m.askAPIKey()
	}
	m.Step = StepBaseURL
	m.TextInput.Placeholder = ""
	if p.Optional && !m.keyAccounts() {
		m.TextInput.Placeholder = "blank: your AWS region"
	}
	return m.promptInput(m.Draft.BaseURL, false)
}

func (m *Model) askAPIKey() tea.Cmd {
	m.Step = StepAPIKey
	m.TextInput.Placeholder = ""
	if p, _ := m.custom(); p.Optional {
		m.TextInput.Placeholder = "blank: use automatic credentials"
	}
	return m.promptInput("", true)
}

func (m *Model) askProject() tea.Cmd {
	m.Step = StepProject
	m.TextInput.Placeholder = "blank: GOOGLE_VERTEX_PROJECT"
	return m.promptInput(chrome.Text(m.Draft.Project), false)
}

func (m *Model) askLocation() tea.Cmd {
	m.Step = StepLocation
	m.TextInput.Placeholder = "blank: GOOGLE_VERTEX_LOCATION"
	return m.promptInput(chrome.Text(m.Draft.Location), false)
}

// optionalText is the pointer a profile stores for a field left blank or set.
func optionalText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func (m *Model) advanceToModels() tea.Cmd {
	m.Catalog = nil
	m.CatalogNote = ""
	m.Step = StepModels
	m.Generation = screenstate.NextGeneration()
	return m.fetchCatalogCmd(m.Draft.Extension, m.Draft.BaseURL, m.Generation)
}

func (m *Model) startCustomProvider(p customProvider) tea.Cmd {
	m.Name = p.DefaultName
	m.Draft = p.draft()
	m.Step = StepName
	m.TextInput.Placeholder = p.DefaultName
	return m.promptInput("", false)
}

// useProfile re-selects a saved profile. Browser-only providers must replace
// legacy keys, but a signed-in profile can be selected without authorizing
// another account.
func (m *Model) useProfile(name string, settings config.Settings) tea.Cmd {
	if !settings.IsEnabled() {
		m.Status = "provider is disabled; press ctrl+t to enable it"
		return nil
	}
	if login, ok := m.signInFor(settings.Extension); ok && ((daemon.SignInOnly(settings.Extension) && hasKey(settings)) || (!hasKey(settings) && m.signedOut(settings.Extension))) {
		m.Name, m.Draft = name, settings
		return m.startSignIn(login)
	}
	m.Step = StepSaving
	return m.saveProviderCmd(name, settings)
}

// applyHint routes a name given to `/login <name>`: a saved profile is chosen as
// it stands, a sign-in provider starts its sign-in, anything else is a new
// openai-compatible provider.
func (m *Model) applyHint() tea.Cmd {
	hint := m.Hint
	m.Hint = ""
	name, err := config.ValidateProviderName(hint)
	if err != nil {
		m.Error = err.Error()
		m.Step = StepChoose
		return m.ChoosePicker.Init()
	}
	m.Name = name
	if saved, ok := m.Profiles.Providers[name]; ok {
		m.Draft = saved
		return m.useProfile(name, saved)
	}
	if _, ok := m.signInFor(name); ok {
		// Signing in runs on the accounts list, which the daemon joins
		// the new account to; no setup question is asked.
		m.Name = ""
		return m.signInInline(name, "")
	}
	m.useNamedGoProvider(name)
	return m.askEndpoint()
}

func (m *Model) buildProtocolPicker() {
	items := []loginItem{
		{ID: "responses", Label: "responses", Detail: "OpenAI Responses API", note: "the newer API; the endpoint has to support it"},
		{ID: "chat_completions", Label: "chat completions", Detail: "widely supported by compatible endpoints", note: "the safe choice for a compatible endpoint"},
	}
	m.ProtocolPicker = newLoginPick("api protocol", items, m.Draft.Protocol, m.Width, m.Height)
}

func (m *Model) buildModelPicker() {
	items := make([]loginItem, 0, len(m.Catalog)+1)
	for _, name := range m.Catalog {
		item := loginItem{ID: "model:" + name, Label: name}
		if called := m.CatalogNames[name]; called != name {
			item.Detail = called
		}
		items = append(items, item)
	}
	items = append(items, loginItem{ID: "manual", Label: "enter a model ID manually", note: "type a model ID yourself"})
	m.ModelPicker = newLoginPick("model", items, "model:"+m.Draft.Model, m.Width, m.Height)
}

// hasKey reports a profile with an api key, entered now or held by the daemon.
func hasKey(settings config.Settings) bool {
	return settings.APIKey != "" || settings.HasKey
}

func (m *Model) fetchCatalogCmd(ext, endpoint string, gen int) tea.Cmd {
	conn, ctx := m.Conn, m.readCtx
	return func() tea.Msg {
		note := ""
		models, err := daemon.ListModels(ctx, conn, ext, endpoint)
		names := make([]string, len(models))
		for i, model := range models {
			names[i] = model.ID
		}
		if err != nil {
			return loginModelsLoadedMsg{Err: err, Note: "Could not load the models.dev catalog. Enter a model ID manually.", Gen: gen}
		}
		if len(names) == 0 {
			note = "No matching models in models.dev. Enter a model ID manually."
		}
		return loginModelsLoadedMsg{Models: names, Note: note, Gen: gen}
	}
}

// saveProviderCmd saves the profile and optional key through the daemon and
// makes it the default. Editing one, or adding one that cannot chat, saves it
// and lists again.
func (m *Model) saveProviderCmd(name string, settings config.Settings) tea.Cmd {
	conn, stale, previous, gen := m.Conn, m.profilesStale, m.Profiles.ETag, m.Generation
	editing := m.Editing
	save := func(ctx context.Context) (config.Settings, error) {
		etag := previous
		if stale {
			profiles, err := daemon.ProviderProfiles(ctx, conn)
			if err != nil {
				return settings, err
			}
			etag = profiles.ETag
		}
		var validated config.Settings
		var err error
		if editing {
			validated, err = settings.Validate()
		} else {
			validated, err = withKeyAccount(ctx, conn, name, settings)
		}
		if err != nil {
			return validated, err
		}
		return validated, daemon.SaveProvider(ctx, conn, name, validated, etag, !editing && !settings.NoChat)
	}
	if editing || settings.NoChat {
		return m.reloadCmd(func(ctx context.Context) error {
			_, err := save(ctx)
			return err
		})
	}
	return func() tea.Msg {
		validated, err := save(context.Background())
		return providerSavedMsg{Gen: gen, Name: name, Settings: validated, Err: err}
	}
}

// withKeyAccount validates settings and moves a new key into an account when
// the extension keeps its keys there.
func withKeyAccount(ctx context.Context, conn *daemon.Connection, name string, settings config.Settings) (config.Settings, error) {
	validated, err := settings.Validate()
	if err != nil {
		return settings, err
	}
	if validated.APIKey != "" && keyAccountExtensions[validated.Extension] {
		account, err := daemon.PutKeyAccount(ctx, conn, validated.Extension, validated.BaseURL, validated.APIKey, name)
		if err != nil {
			return validated, err
		}
		validated.AccountID = &account.ID
		validated.APIKey = ""
	}
	return validated, nil
}

// agentForm sets up how a profile starts the external agent that runs its
// turns, on one screen. Nothing is saved until the form is: a new profile's
// agent is asked for its models next, and an edited one is saved as it stands.
type agentForm struct {
	forms.Form

	// saved are the variables the profile holds, so one the form no longer
	// names is removed when the profile is saved.
	saved map[string]*config.AgentValue
	// Mode and Models are what the profile holds written by hand in
	// config.json. No field edits them, and saving keeps them.
	Mode   string
	Models []string
	// Name is the profile; Editing says it is saved already.
	Name string
	// Flavor is a known agent's, or empty for any other agent.
	Flavor string
	// Fallback is the profile chosen from Fallbacks, or empty for none.
	Fallback  string
	Fallbacks []string
	// problem is why the agent could not be asked for its models, shown
	// under the fields until the form is submitted again.
	problem string
	Editing bool
}

// unasked shows why the agent could not be asked and puts the cursor back
// on the command, which is usually what needs changing.
func (f *agentForm) unasked(why string) {
	f.problem = why
	f.Focus = 0
	f.FocusField(agentCommand)
}

const (
	agentCommand  = "command"
	agentKind     = "agent"
	agentEnv      = "environment"
	agentFallback = "fallback"
)

var agentFields = []string{agentCommand, agentKind, agentEnv, agentFallback}

// agentSignIn says where an agent's credentials come from, since no step
// of the form asks for any.
const agentSignIn = "The agent keeps its own sign-in, and albedo keeps no key or account for it. Saving asks the agent which models it has. One that is not signed in may open its sign-in in a browser on the daemon's machine. " + agentSecrets

// agentEditing is agentSignIn for a saved setup, whose form saves without
// asking the agent anything.
const agentEditing = "The agent keeps its own sign-in, and albedo keeps no key or account for it. The setup keeps its model, and the model picker lists what the agent has. " + agentSecrets

const agentSecrets = "Write a secret the agent needs as KEY=$VAR, which the daemon reads from its own environment."

// newAgentForm starts from agent, offering fallbacks as the profiles that
// can send the session's own requests.
func newAgentForm(name string, editing bool, agent config.Agent, fallbacks []string) *agentForm {
	f := &agentForm{
		Name: name, Editing: editing, Flavor: agent.Flavor, Fallback: agent.Fallback, Fallbacks: fallbacks, saved: agent.Env,
		Mode: agent.Mode, Models: agent.Models,
		Form: forms.New([]string{agentCommand, agentEnv}),
	}
	if agent.Fallback != "" && !slices.Contains(fallbacks, agent.Fallback) {
		f.Fallbacks = append(slices.Clone(fallbacks), agent.Fallback)
	}
	if len(agent.Command) > 0 {
		f.Inputs[agentCommand].SetValue(forms.JoinCommand(agent.Command[0], agent.Command[1:]))
	}
	f.Inputs[agentCommand].Placeholder = "agy acp"
	f.Inputs[agentEnv].SetValue(agentEnvText(agent.Env))
	f.Inputs[agentEnv].Placeholder = "KEY=value KEY=$VAR (optional)"
	f.FocusField(f.current())
	return f
}

// agentEnvText writes variables the way the form reads them, in name order.
func agentEnvText(env map[string]*config.AgentValue) string {
	var entries []string
	for _, name := range slices.Sorted(maps.Keys(env)) {
		switch value := env[name]; {
		case value == nil:
		case value.FromEnv:
			entries = append(entries, name+"=$"+value.Value)
		default:
			entries = append(entries, forms.QuoteArg(name+"="+value.Value))
		}
	}
	return strings.Join(entries, " ")
}

func (f *agentForm) current() string { return agentFields[min(f.Focus, len(agentFields)-1)] }

// update handles one key or paste; submit reports that the form is complete.
func (f *agentForm) update(msg tea.Msg) (submit bool, cmd tea.Cmd) {
	if submit, handled := f.Key(msg, agentFields, 0); handled {
		return submit, nil
	}
	switch f.current() {
	case agentKind:
		f.Flavor = cycled(msg, agentFlavors(), f.Flavor)
		return false, nil
	case agentFallback:
		f.Fallback = cycled(msg, append([]string{""}, f.Fallbacks...), f.Fallback)
		return false, nil
	}
	input := f.Inputs[f.current()]
	next, cmd := input.Update(msg)
	*input = next
	return false, cmd
}

// agentFlavors are the kinds of agent the form offers, the empty one last.
func agentFlavors() []string {
	var flavors []string
	for _, p := range knownAgents() {
		flavors = append(flavors, p.Agent.Flavor)
	}
	return append(flavors, "")
}

// cycled is the choice a key moves to from current: the next one for right
// and space, the previous for left, and current for any other key.
func cycled(msg tea.Msg, choices []string, current string) string {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return current
	}
	step := map[string]int{"left": -1, "right": 1, "space": 1}[key.String()]
	if step == 0 {
		return current
	}
	at := max(0, slices.Index(choices, current))
	return choices[(at+step+len(choices))%len(choices)]
}

// kinds lists the kinds of agent with the chosen one marked, or that one
// alone when they do not fit width.
func (f *agentForm) kinds(width int) string {
	chosen := "‹" + agentLabel(f.Flavor) + "›"
	var labels []string
	for _, flavor := range agentFlavors() {
		if flavor == f.Flavor {
			labels = append(labels, chosen)
		} else {
			labels = append(labels, agentLabel(flavor))
		}
	}
	if all := strings.Join(labels, "  "); ansi.StringWidth(all) <= width {
		return all
	}
	return chosen
}

// agent is the form as a profile's agent, or what is wrong with an answer.
func (f *agentForm) agent() (config.Agent, error) {
	// Reading the form again is a new attempt: an earlier problem goes.
	f.problem = ""
	command, err := forms.SplitCommand(f.Inputs[agentCommand].Value())
	if err != nil || len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return config.Agent{}, errors.New("enter the command that starts the agent, such as agy acp")
	}
	entries, err := forms.SplitCommand(f.Inputs[agentEnv].Value())
	if err != nil {
		return config.Agent{}, errors.New("check the environment: " + err.Error())
	}
	var env map[string]*config.AgentValue
	if len(entries) > 0 || len(f.saved) > 0 {
		env = map[string]*config.AgentValue{}
	}
	for name := range f.saved {
		env[name] = nil
	}
	for _, entry := range entries {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !forms.EnvNamePattern.MatchString(name) {
			return config.Agent{}, errors.New("enter the environment as KEY=value or KEY=$VAR, separated by spaces")
		}
		if reference, found := strings.CutPrefix(value, "$"); found && forms.EnvNamePattern.MatchString(reference) {
			env[name] = &config.AgentValue{Value: reference, FromEnv: true}
		} else {
			env[name] = &config.AgentValue{Value: value}
		}
	}
	return config.Agent{Command: command, Env: env, Mode: f.Mode, Flavor: f.Flavor, Models: f.Models, Fallback: f.Fallback}, nil
}

// view is the form's rows and, beneath them, where the agent signs in.
func (f *agentForm) view(width int, pick *terminalui.RowPick) []string {
	const pad = 13
	f.Fit(width - 16)
	title := "add agent setup"
	if f.Editing {
		title = "edit " + f.Name
	}
	rows := []string{chrome.DefaultStyles.Bold.Render(title)}
	for i, key := range agentFields {
		var value string
		switch key {
		case agentKind:
			value = f.kinds(width - pad - 2)
		case agentFallback:
			value = "‹" + cmp.Or(f.Fallback, "none") + "›"
			if len(f.Fallbacks) == 0 {
				value = chrome.DefaultStyles.Faint.Render("none · no other profile yet")
			}
		default:
			value = f.Inputs[key].View()
		}
		pick.Row(len(rows), i, f.Focus)
		rows = append(rows, forms.Row(i == f.Focus, key, pad, value, width))
	}
	rows = append(rows, "")
	if f.problem != "" {
		for _, line := range widgets.WrapText(f.problem, max(1, width-2), 8) {
			rows = append(rows, chrome.DefaultStyles.Error.Render(line))
		}
		return rows
	}
	note := agentSignIn
	if f.Editing {
		note = agentEditing
	}
	return append(rows, widgets.PaneNote(note, max(1, width-2))...)
}

// footer explains the focused field and lists the form's keys.
func (f *agentForm) footer(render chrome.FooterRenderer, width int) string {
	var own []chrome.Hint
	note := ""
	switch f.current() {
	case agentCommand:
		note = "the program and its arguments"
	case agentKind:
		own = []chrome.Hint{{Key: chrome.HorizontalKeys, Does: "choose"}}
		note = "albedo's python replaces its own tools"
		if f.Flavor == "" {
			note = "any other agent keeps its own tools"
		}
	case agentEnv:
		note = "optional · KEY=$VAR reads the daemon's VAR"
	case agentFallback:
		own = []chrome.Hint{{Key: chrome.HorizontalKeys, Does: "choose"}}
		note = "writes titles, which the agent cannot"
	}
	return forms.Footer(render, note, width, own...)
}

// agentFallbacks are the saved profiles an agent profile can fall back to:
// every one but itself and other agents'.
func (m *Model) agentFallbacks() []string {
	var names []string
	for name, profile := range m.Profiles.Providers {
		if name != m.Name && profile.Agent == nil {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// askAgent opens the agent form on the draft's agent.
func (m *Model) askAgent() tea.Cmd {
	m.Step = StepAgent
	m.Error = ""
	m.Agent = newAgentForm(m.Name, m.Editing, *m.Draft.Agent, m.agentFallbacks())
	return nil
}

// agentKey routes a key to the open agent form. Esc leaves it for the list
// without saving, and a complete form moves on.
func (m *Model) agentKey(msg tea.KeyPressMsg) tea.Cmd {
	if msg.String() == "esc" {
		m.Agent, m.Error = nil, ""
		return m.backToChoose()
	}
	submit, cmd := m.Agent.update(msg)
	if !submit {
		return cmd
	}
	agent, err := m.Agent.agent()
	if err != nil {
		m.Error = err.Error()
		return nil
	}
	m.Error = ""
	m.Draft.Agent = &agent
	if m.Editing {
		m.Step = StepSaving
		return m.saveProviderCmd(m.Name, m.Draft)
	}
	return m.askAgentModel()
}

// askAgentModel asks which model a new agent profile starts on. The daemon
// asks the agent for its models, signing the person in through the agent
// when it wants that, and the list is shown once the agent answered.
func (m *Model) askAgentModel() tea.Cmd {
	m.Generation = screenstate.NextGeneration()
	m.Catalog, m.CatalogNote, m.CatalogNames, m.AgentWaiting = nil, "", nil, ""
	m.agentAsking = true
	m.Step = StepModels
	conn, ctx, name, extension, agent, gen := m.Conn, m.readCtx, m.Name, m.Draft.Extension, *m.Draft.Agent, m.Generation
	return func() tea.Msg {
		enquiry, err := daemon.BeginAgentEnquiry(ctx, conn, name, extension, agent)
		return agentEnquiryMsg{Gen: gen, Enquiry: enquiry, Err: err}
	}
}

// agentEnquiryMsg is how far the daemon got asking a new profile's agent.
type agentEnquiryMsg struct {
	Err     error
	Enquiry daemon.AgentEnquiry
	Gen     int
}

// agentEnquiryPollMsg says it is time to read the enquiry again.
type agentEnquiryPollMsg struct{ Gen int }

// handleAgentEnquiry follows the enquiry askAgentModel began: it waits while
// the agent is asked or signed in to, lists the models it answered, and goes
// back to the form with the reason when it could not be asked.
func (m *Model) handleAgentEnquiry(msg agentEnquiryMsg) (Model, tea.Cmd) {
	if msg.Gen != m.Generation || m.Step != StepModels || m.Draft.Agent == nil {
		return *m, nil
	}
	enquiry := msg.Enquiry
	m.agentAsking = msg.Err == nil && enquiry.Running()
	switch {
	case msg.Err != nil:
		return m.agentUnasked(msg.Err.Error())
	case enquiry.Running():
		m.AgentWaiting = chrome.Text(enquiry.Message)
		gen := msg.Gen
		return *m, tea.Tick(signInPollInterval, func(time.Time) tea.Msg { return agentEnquiryPollMsg{Gen: gen} })
	case enquiry.State != "answered":
		return m.agentUnasked(cmp.Or(chrome.Text(enquiry.Message), "the agent was not asked"))
	}
	ids := make([]string, len(enquiry.Models))
	m.CatalogNames = make(map[string]string, len(enquiry.Models))
	for i, model := range enquiry.Models {
		ids[i] = model.ID
		m.CatalogNames[model.ID] = model.Name
	}
	note := ""
	if len(ids) == 0 {
		// Not every agent has a model setting: its model is then typed.
		note = "The agent named no models. Enter a model ID manually."
	}
	return m.handleModelsLoaded(loginModelsLoadedMsg{Models: ids, Note: note, Gen: msg.Gen})
}

// handleAgentAsked routes what asking a new profile's agent sends back: an
// answer from the daemon, or the tick to read the enquiry again.
func (m *Model) handleAgentAsked(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case agentEnquiryPollMsg:
		return m.pollAgentEnquiry(msg)
	case agentEnquiryMsg:
		return m.handleAgentEnquiry(msg)
	}
	return *m, nil
}

// pollAgentEnquiry reads the enquiry again when its tick is still wanted.
func (m *Model) pollAgentEnquiry(msg agentEnquiryPollMsg) (Model, tea.Cmd) {
	if msg.Gen != m.Generation || m.Step != StepModels {
		return *m, nil
	}
	conn, ctx, name, gen := m.Conn, m.readCtx, m.Name, msg.Gen
	return *m, func() tea.Msg {
		enquiry, err := daemon.ReadAgentEnquiry(ctx, conn, name)
		return agentEnquiryMsg{Gen: gen, Enquiry: enquiry, Err: err}
	}
}

// agentUnasked goes back to the form, which says why the agent could not
// be asked and what to do about it.
func (m *Model) agentUnasked(why string) (Model, tea.Cmd) {
	m.Step = StepAgent
	m.Agent.unasked(why)
	return *m, nil
}

// cancelAgentEnquiryCmd gives up the enquiry of the profile being set up
// when its agent has not answered, which ends a sign-in the agent waits for.
func (m *Model) cancelAgentEnquiryCmd() tea.Cmd {
	if !m.agentAsking {
		return nil
	}
	m.agentAsking = false
	conn, name := m.Conn, m.Name
	return func() tea.Msg {
		// Nothing waits for the answer: the daemon ends the enquiry by itself
		// when this did not reach it.
		_ = daemon.CancelAgentEnquiry(context.Background(), conn, name)
		return nil
	}
}

// agentAskingRows is what the list's place says while the agent is asked: that
// it is, and where to finish a sign-in the agent waits for.
func (m *Model) agentAskingRows(width int) []string {
	command := m.Draft.Agent.Command
	rows := []string{chrome.DefaultStyles.Faint.Render("asking " + forms.JoinCommand(command[0], command[1:]) + " which models it has…")}
	if m.AgentWaiting == "" {
		return rows
	}
	rows = append(rows, "")
	return append(rows, widgets.WrapText(m.AgentWaiting, max(1, width-2), 8)...)
}

// agentList is the open form in the list's place, clipped to its rows.
func (m *Model) agentList(width, height int, pick *terminalui.RowPick) []string {
	rows := widgets.Inset(m.Agent.view(width-1, pick))
	return rows[:min(len(rows), height)]
}

// agentFooter is the form's keys under an error it could not save with.
func (m *Model) agentFooter(render chrome.FooterRenderer, width int) string {
	keys := m.Agent.footer(render, width)
	if m.Error == "" {
		return keys
	}
	return " " + chrome.DefaultStyles.Error.Render(m.Error) + "\n" + keys
}

// agentFacts are what an agent profile's pane says in place of a key or an
// account.
func agentFacts(agent config.Agent) []loginFact {
	facts := []loginFact{{"agent", forms.JoinCommand(agent.Command[0], agent.Command[1:])}, {"signs in", "by itself"}}
	if agent.Flavor != "" {
		facts = append(facts, loginFact{"kind", agentLabel(agent.Flavor)})
	}
	if agent.Mode != "" {
		facts = append(facts, loginFact{"mode", agent.Mode})
	}
	if len(agent.Env) > 0 {
		facts = append(facts, loginFact{"environment", strings.Join(slices.Sorted(maps.Keys(agent.Env)), ", ")})
	}
	return append(facts, loginFact{"fallback", cmp.Or(agent.Fallback, "none")})
}
