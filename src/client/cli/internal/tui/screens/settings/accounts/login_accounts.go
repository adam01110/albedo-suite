package accounts

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"albedo/cli/internal/tui/screens/terms"

	"albedo/cli/internal/tui/screens/screenstate"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/platform/config"

	"albedo/cli/internal/terminalclient/chrome"

	tea "charm.land/bubbletea/v2"
)

// signInFor finds the daemon sign-in a profile extension or provider name uses.
func (m *Model) signInFor(provider string) (daemon.SignIn, bool) {
	i := slices.IndexFunc(m.SignIns, func(login daemon.SignIn) bool { return login.Provider == provider })
	if i < 0 {
		return daemon.SignIn{}, false
	}
	return m.SignIns[i], true
}

// signedOut reports a sign-in provider with no stored account, which cannot run
// until the user signs in again.
func (m *Model) signedOut(provider string) bool {
	if _, known := m.signInFor(provider); !known {
		return false
	}
	return len(m.accountsFor(provider)) == 0
}

// accountsFor lists the accounts signed in to a provider.
func (m *Model) accountsFor(provider string) []daemon.Account {
	return slices.DeleteFunc(slices.Clone(m.Accounts), func(account daemon.Account) bool { return account.Provider != provider })
}

// accountAt resolves a chooser row back to the account it lists.
func (m *Model) accountAt(id string) (daemon.Account, bool) {
	index, err := strconv.Atoi(strings.TrimPrefix(id, "account:"))
	if err != nil || index < 0 || index >= len(m.Accounts) {
		return daemon.Account{}, false
	}
	return m.Accounts[index], true
}

// The rules the advanced setups list groups its rows under.
const (
	sectionProviders = "setups"
	sectionAccounts  = "accounts"
	sectionNew       = "new setup"
	sectionAgents    = "ACP agents"
	sectionSignIn    = "sign in"
)

// profileItem is a saved profile's row (albedo-suite: split from
// buildAdvancedPicker, which the disabled state made too branchy).
func (m *Model) profileItem(name string) loginItem {
	settings := m.Profiles.Providers[name]
	extension := cmp.Or(settings.Extension, "openai")
	item := loginItem{
		ID:      "use:" + name,
		Label:   name,
		Detail:  m.profileDetail(settings, extension),
		section: sectionProviders,
		facts:   m.profileFacts(settings, extension),
		note:    "enter makes this the one new sessions use",
	}
	if name == m.Profiles.Active {
		item.tag = chrome.DefaultStyles.Muted.Render("active")
		item.note = "this is the one new sessions use"
	}
	if !settings.IsEnabled() {
		item.tag = chrome.DefaultStyles.Faint.Render("disabled")
		item.note = "hidden from model discovery; ctrl+t enables without signing in again"
	}
	return item
}

// buildAdvancedPicker lists the setups behind the accounts: the profiles new
// sessions can use, the accounts the daemon holds (to pin one to a setup),
// the kinds of setup it can make, whether they sign in or take a key, and
// the service sign-ins tools use. The rules say which is which, so enter
// can mean one thing per section.
func (m *Model) buildAdvancedPicker() {
	var items []loginItem
	for _, name := range slices.Sorted(maps.Keys(m.Profiles.Providers)) {
		items = append(items, m.profileItem(name))
	}
	for index, account := range m.Accounts {
		note := "enter picks the profile this account signs in for"
		if account.Kind == "key" {
			note = "enter chooses a profile to use this key"
		}
		if account.Kind == "service" {
			note = "service account for tools"
		}
		items = append(items, loginItem{
			ID:      "account:" + strconv.Itoa(index),
			Label:   account.Label,
			Detail:  accountDetail(account),
			section: sectionAccounts,
			lead:    accountLead(account, m.now()),
			tag:     accountTag(account, m.now()),
			facts:   m.accountFacts(account),
			note:    note,
		})
	}
	var services []loginItem
	for _, login := range m.SignIns {
		accounts := m.accountsFor(login.Provider)
		if login.Kind == "service" {
			detail := login.Detail
			if len(accounts) > 0 {
				detail = joinDetail(detail, "signed in")
			}
			services = append(services, loginItem{
				ID: "signin:" + login.Provider, Label: ProviderName(login.Provider, login.Label), Detail: detail, section: sectionSignIn,
				facts: signInFacts(login, accounts),
				note:  "service sign-in for tools",
			})
			continue
		}
		detail := cmp.Or(login.Detail, "sign in")
		items = append(items, loginItem{
			ID: "signin:" + login.Provider, Label: ProviderName(login.Provider, login.Label), Detail: detail, section: sectionNew,
			lead:  chrome.DefaultStyles.Muted.Render("+"),
			facts: append(signInFacts(login, accounts), loginFact{"auth", "one signed-in account, or a rotation of them"}),
			note:  "enter names a new setup, then picks the account it signs in with",
		})
	}
	var agents []loginItem
	for _, p := range customProviders {
		item := loginItem{
			ID: p.ID, Label: p.Label, Detail: p.Detail, section: sectionKeys,
			lead:  chrome.DefaultStyles.Muted.Render("+"),
			facts: p.facts(),
			note:  "enter names a new setup, or updates the one you name",
		}
		if p.Agent != nil {
			item.section = sectionAgents
			agents = append(agents, item)
			continue
		}
		items = append(items, item)
	}
	items = append(items, agents...)
	items = append(items, services...)
	initial := "use:" + m.Profiles.Active
	if row, ok := m.ChoosePicker.HighlightedListRow(); ok && slices.ContainsFunc(items, func(item loginItem) bool { return item.ID == row.Key }) {
		initial = row.Key
	}
	m.ChoosePicker = newLoginPick("", items, initial, m.Width, m.Height)
}

// profileDetail is a profile's one-line summary: what it runs and how it
// authenticates. A browser-only provider has no api-key form, so a key it still
// carries is reported as unused rather than as its credential.
func (m *Model) profileDetail(settings config.Settings, extension string) string {
	detail := cmp.Or(settings.Model, "no model yet") + " · " + extension
	if settings.Agent != nil && len(settings.Agent.Command) > 0 {
		return detail + " · " + settings.Agent.Command[0]
	}
	if browserOnly(extension) && hasKey(settings) {
		return detail + " · stored key unused"
	}
	if _, signIn := m.signInFor(extension); signIn && hasKey(settings) {
		return detail + " · API key"
	}
	if m.signedOut(extension) {
		return detail + " · signed out"
	}
	return detail
}

// profileFacts are what a profile's pane says: what it sends, with what, and
// where its credentials stand.
func (m *Model) profileFacts(settings config.Settings, extension string) []loginFact {
	if settings.Agent != nil && len(settings.Agent.Command) > 0 {
		return agentFacts(*settings.Agent)
	}
	return m.credentialFacts(settings, extension)
}

// credentialFacts are the facts of a profile that sends its own requests.
func (m *Model) credentialFacts(settings config.Settings, extension string) []loginFact {
	var facts []loginFact
	_, signIn := m.signInFor(extension)
	switch {
	case len(settings.AccountIDs) > 0:
		labels := make([]string, 0, len(settings.AccountIDs))
		for _, id := range settings.AccountIDs {
			labels = append(labels, m.accountLabel(id))
		}
		facts = append(facts, loginFact{"rotates", strings.Join(labels, ", ")})
	case settings.AccountID != nil:
		facts = append(facts, loginFact{"account", m.accountLabel(*settings.AccountID)})
	case hasKey(settings):
		facts = append(facts, loginFact{"key", keyFact(extension)})
	case signIn:
		accounts := m.accountsFor(extension)
		label := "none saved"
		if len(accounts) > 0 {
			label = accounts[0].Label
		}
		facts = append(facts, loginFact{"account", "one account " + label})
	default:
		label := "not saved"
		for _, a := range m.accountsFor(extension) {
			if a.Source == "env" && a.Endpoint != nil && *a.Endpoint == settings.BaseURL {
				label = a.Label
				break
			}
		}
		facts = append(facts, loginFact{"key", label})
	}
	facts = append(facts, loginFact{"protocol", cmp.Or(settings.Protocol, "not set")})
	if settings.Project != nil {
		facts = append(facts, loginFact{"project", *settings.Project})
	}
	if settings.Location != nil {
		facts = append(facts, loginFact{"location", *settings.Location})
	}
	if settings.BaseURL != "" {
		facts = append(facts, loginFact{"endpoint", settings.BaseURL})
	}
	return facts
}

// accountLabel names the account an id belongs to, or reports it is gone.
func (m *Model) accountLabel(id string) string {
	if i := slices.IndexFunc(m.Accounts, func(account daemon.Account) bool { return account.ID == id }); i >= 0 {
		return m.Accounts[i].Label
	}
	return "removed"
}

// accountDetail is an account's one-line summary: its provider, whether it is
// for tools rather than sessions, and whatever the daemon says about it.
func accountDetail(account daemon.Account) string {
	parts := []string{account.Provider}
	switch account.Kind {
	case "key":
		host := account.Detail
		parts = []string{"key"}
		if host != "" {
			parts = append(parts, host)
		}
	case "service":
		parts = append(parts, "service")
	}
	if account.Source == "env" {
		parts = append(parts, "env")
	}
	if account.Detail != "" && account.Kind != "key" {
		parts = append(parts, account.Detail)
	}
	return strings.Join(parts, " · ")
}

// accountFacts are what an account's pane says: the provider holding it, the
// profiles using it, and, when two accounts share a label, its id.
func (m *Model) accountFacts(account daemon.Account) []loginFact {
	facts := []loginFact{
		{"provider", account.Provider},
		{"used by", chrome.JoinOr(account.SelectedByProfiles, ", ", "no profile yet")},
	}
	if account.Source == "env" {
		facts = append([]loginFact{{"source", "daemon environment · read-only"}}, facts...)
	}
	if len(account.RotatedByProfiles) > 0 {
		facts = append(facts, loginFact{"rotates in", strings.Join(account.RotatedByProfiles, ", ")})
	}
	if m.sharedAccountLabel(account) {
		facts = append(facts, loginFact{"id", accountIDPrefix(account.ID)})
	}
	return facts
}

// sharedAccountLabel reports whether another account of the same provider
// carries this one's label, so the two rows are told apart by id.
func (m *Model) sharedAccountLabel(account daemon.Account) bool {
	return slices.ContainsFunc(m.Accounts, func(other daemon.Account) bool {
		return other.ID != account.ID && other.Provider == account.Provider && other.Label == account.Label
	})
}

// accountIDPrefix is the first 8 characters of an account id: enough to match
// a row against creds.json, short enough to read.
func accountIDPrefix(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// signInFacts are what a sign-in's pane says: which accounts it already holds.
func signInFacts(login daemon.SignIn, accounts []daemon.Account) []loginFact {
	labels := make([]string, len(accounts))
	for i, account := range accounts {
		labels[i] = account.Label
	}
	return []loginFact{
		{"provider", ProviderName(login.Provider, login.Label)},
		{"accounts", chrome.JoinOr(labels, ", ", "none yet")},
	}
}

// joinDetail adds a word to a description that may be empty.
func joinDetail(detail, word string) string {
	if detail == "" {
		return word
	}
	return detail + " · " + word
}

// removalFor maps a chooser row to what removing it would delete.
func (m *Model) removalFor(id string) (removal, bool) {
	if name, ok := strings.CutPrefix(id, "use:"); ok {
		if _, saved := m.Profiles.Providers[name]; saved {
			return removal{Kind: "provider", ID: name, Label: name}, true
		}
	}
	if account, ok := m.accountAt(id); ok {
		return removal{Kind: "account", Provider: account.Provider, ID: account.ID, Label: account.Label}, true
	}
	return removal{}, false
}

// confirmRemoval asks before signing an account out, saying what keeps
// running or stops, or before removing a setup under advanced.
func (m *Model) confirmRemoval(target removal) tea.Cmd {
	m.Removing = target
	m.Step = StepRemove
	m.Error = ""
	if target.Kind == "account" {
		consequence := ""
		if account, ok := m.accountByID(target.ID); ok {
			consequence = m.signOutConsequence(account)
		}
		m.confirm.Ask("sign out", target.ID, "sign out", consequence)
		return nil
	}
	m.confirm.Ask("remove", target.ID, "remove", "This removes the setup and its saved key. Accounts stay signed in. Remove setup "+target.Label+"?")
	return nil
}

// confirmKey settles a key on the removal question: enter removes, esc keeps
// what is there, and any other key is ignored.
func (m *Model) confirmKey(msg tea.KeyPressMsg) tea.Cmd {
	if m.confirm.Key(msg) {
		m.confirm.Dismiss()
		m.Step = StepSaving
		return m.removeCmd(m.Removing)
	}
	if m.confirm.Asking() {
		return nil
	}
	return m.backToChoose()
}

// reloadCmd changes the daemon's accounts or the saved profiles, then re-reads
// what /login can choose from, also after a refused change, so the rows show
// what the daemon holds. A refusal is the error it reports.
func (m *Model) reloadCmd(change func(context.Context) error) tea.Cmd {
	conn, ctx, gen := m.Conn, m.readCtx, m.Generation
	return func() tea.Msg {
		changeErr := change(context.WithoutCancel(ctx))
		result := listSignIns(ctx, conn, gen)
		result.Mutation = true
		if changeErr != nil {
			result.Err = changeErr
		}
		return result
	}
}

func (m *Model) removeCmd(target removal) tea.Cmd {
	conn, profiles := m.Conn, m.Profiles
	profiles.Providers = maps.Clone(profiles.Providers)
	return m.reloadCmd(func(ctx context.Context) error {
		if target.Kind == "account" {
			return daemon.RemoveAccount(ctx, conn, target.ID)
		}
		return daemon.DeleteProvider(ctx, conn, target.ID, profiles)
	})
}

func (m *Model) selectAccountCmd(account daemon.Account) tea.Cmd {
	conn, name, profiles := m.Conn, m.Name, m.Profiles
	profiles.Providers = maps.Clone(profiles.Providers)
	// A browser-only profile's only credential is an account, so choosing one
	// also clears a key left from the removed manual-token path.
	clearKey := browserOnly(profiles.Providers[name].Extension)
	return m.reloadCmd(func(ctx context.Context) error {
		return daemon.SelectProfileAccount(ctx, conn, name, account, profiles, clearKey)
	})
}

// chooseAccount asks which profile an account signs in for: one of its
// provider's profiles, or a new one. With none to choose from it goes
// straight to naming the new one.
func (m *Model) chooseAccount(account daemon.Account) tea.Cmd {
	if account.Kind == "service" {
		m.Status = account.Label + " is ready for use with tools; ctrl+x removes it"
		return nil
	}
	m.SelectedAccount = &account
	names := m.profilesOf(account.Provider)
	if len(names) == 0 {
		return m.askProfileName(account.Provider)
	}
	m.Step = StepAccountProfile
	items := make([]loginItem, 0, len(names)+1)
	initial := newProfileRow
	for _, name := range names {
		settings := m.Profiles.Providers[name]
		item := loginItem{
			ID:     "profile:" + name,
			Label:  name,
			Detail: m.profileDetail(settings, account.Provider),
			facts:  m.profileFacts(settings, account.Provider),
			note:   "enter signs " + account.Label + " in for this profile",
		}
		switch {
		case settings.AccountID != nil && *settings.AccountID == account.ID:
			item.tag = chrome.DefaultStyles.Muted.Render("uses it")
		case name == m.Profiles.Active:
			item.tag = chrome.DefaultStyles.Muted.Render("active")
		}
		if initial == newProfileRow {
			initial = item.ID
		}
		items = append(items, item)
	}
	items = append(items, loginItem{
		ID:     newProfileRow,
		Label:  "new profile",
		Detail: "a new " + account.Provider + " profile",
		lead:   chrome.DefaultStyles.Muted.Render("+"),
		facts:  []loginFact{{"account", account.Label}},
		note:   "enter names a new profile that signs in as " + account.Label,
	})
	m.ChoosePicker = newLoginPick("profile for "+account.Label, items, initial, m.Width, m.Height)
	return m.ChoosePicker.Init()
}

func providerProtocol(provider string) string {
	if provider == "anthropic-api" || provider == "claude" || provider == "opencode-go" || provider == "opencode-zen" || provider == "mistral" {
		return "chat_completions"
	}
	return "responses"
}

// backToChoose returns to the list the screen started from: the accounts,
// or the setups under advanced.
func (m *Model) backToChoose() tea.Cmd {
	m.Step = StepChoose
	if m.advanced {
		m.Step = StepAdvanced
	}
	m.listBusy = ""
	m.RenameAccountID = ""
	m.CredentialTicks = nil
	m.Editing = false
	m.SelectedAccount = nil
	m.buildChoosePicker()
	return m.ChoosePicker.Init()
}

// flowDetail is what a sign-in flow asks of you.
func flowDetail(flow string) string {
	switch flow {
	case "browser":
		return "opens the provider's page; nothing to paste back"
	case "manual":
		return "paste the callback URL or code yourself"
	}
	return ""
}

// flowNote says what starting this flow does.
func flowNote(flow string) string {
	if flow == "manual" {
		return "enter starts the sign-in and waits for the code"
	}
	return "enter starts the sign-in and opens the provider's page"
}

// startSignIn hands the provider to the daemon, which owns the PKCE pair, the
// callback listener, and the token exchange. The account it brings back goes
// to the profile Name, drafted in Draft. A provider whose terms forbid this
// sign-in outside its own apps says so first.
func (m *Model) startSignIn(login daemon.SignIn) tea.Cmd {
	if login.Terms != nil {
		m.terms, m.termsLogin = terms.SignIn(*login.Terms), login
		return nil
	}
	return m.beginSignIn(login)
}

// termsKey answers the terms box: enter starts the sign-in it held, esc
// leaves the screen as it was.
func (m *Model) termsKey(msg tea.KeyPressMsg) tea.Cmd {
	proceed, closed := m.terms.Key(msg)
	if !closed {
		return nil
	}
	login := m.termsLogin
	m.terms, m.termsLogin = nil, daemon.SignIn{}
	if proceed {
		return m.beginSignIn(login)
	}
	m.inline, m.reSignIn = false, ""
	return nil
}

func (m *Model) beginSignIn(login daemon.SignIn) tea.Cmd {
	m.Provider = login.Provider
	m.Draft = signedInDraft(m.Draft, cmp.Or(m.Draft.Extension, login.Provider))
	m.Generation = screenstate.NextGeneration()
	m.LoginFields = slices.Clone(login.Fields)
	m.LoginValues = map[string]json.RawMessage{}
	m.LoginFieldIndex = 0
	m.LoginFlow = ""
	m.LoginInstructions = ""
	m.LoginID = ""
	m.LoginETag = ""
	m.SignInURL = ""
	m.Error = ""
	if len(login.Flows) > 1 && m.inline {
		// An inline sign-in asks nothing: the browser flow also takes the
		// pasted address its page ended on, so it serves another machine too.
		m.LoginFlow = login.Flows[0]
		if slices.Contains(login.Flows, "browser") {
			m.LoginFlow = "browser"
		}
		return m.nextLoginField()
	}
	if len(login.Flows) > 1 {
		m.Step = StepOAuthFlow
		items := make([]loginItem, 0, len(login.Flows))
		for _, flow := range login.Flows {
			items = append(items, loginItem{ID: flow, Label: flow, Detail: flowDetail(flow), note: flowNote(flow)})
		}
		m.ChoosePicker = newLoginPick("choose a sign-in flow", items, login.Flows[0], m.Width, m.Height)
		return m.ChoosePicker.Init()
	}
	if len(login.Flows) == 1 {
		m.LoginFlow = login.Flows[0]
	}
	return m.nextLoginField()
}

func (m *Model) nextLoginField() tea.Cmd {
	for m.LoginFieldIndex < len(m.LoginFields) {
		field := m.LoginFields[m.LoginFieldIndex]
		if field.Type == "hidden" {
			m.LoginValues[field.Name] = slices.Clone(field.Default)
			m.LoginFieldIndex++
			continue
		}
		m.Step = StepOAuthFields
		if field.Type == "choice" || field.Type == "boolean" {
			items := []loginItem{}
			if field.Type == "boolean" {
				items = []loginItem{{ID: "false", Label: "false"}, {ID: "true", Label: "true"}}
			} else {
				for _, choice := range field.Choices {
					items = append(items, loginItem{ID: choice.Label, Label: choice.Label})
				}
			}
			initial := ""
			if index := daemon.FormChoiceDefault(field); index < len(items) {
				initial = items[index].ID
			}
			m.ChoosePicker = newLoginPick(field.Label, items, initial, m.Width, m.Height)
			return m.ChoosePicker.Init()
		}
		initial := ""
		_ = json.Unmarshal(field.Default, &initial)
		// The question already stands on the input line, so the field asks for
		// nothing twice.
		m.TextInput.Placeholder = ""
		return m.promptInput(initial, field.Type == "secret")
	}
	return m.beginLoginCmd()
}

func (m *Model) beginLoginCmd() tea.Cmd {
	m.Step = StepOAuth
	m.Status = "starting sign-in…"
	m.TextInput.Placeholder = ""
	m.promptInput("", false)
	if m.inline {
		m.buildChoosePicker()
	}
	conn, provider, flow, gen, lifetime := m.Conn, m.Provider, m.LoginFlow, m.Generation, m.readCtx
	values := maps.Clone(m.LoginValues)
	m.LoginValues = nil
	m.LoginFields = nil
	return func() tea.Msg {
		bg := context.WithoutCancel(lifetime)
		started, err := daemon.StartProviderLogin(bg, conn, provider, flow, values)
		// Cleanup also runs if the program has already stopped receiving messages.
		if lifetime.Err() != nil && started.ID != "" {
			if cleanupErr := daemon.CancelSignIn(bg, conn, started.ID); cleanupErr == nil {
				return signInStartedMsg{Err: lifetime.Err(), Gen: gen}
			}
		}
		return signInStartedMsg{ID: started.ID, URL: started.URL, ETag: started.ETag, Err: err, Gen: gen}
	}
}

func (m *Model) acceptLoginField(text string) tea.Cmd {
	field := m.LoginFields[m.LoginFieldIndex]
	value, err := daemon.ParseActionField(field, text)
	if err != nil {
		m.Error = err.Error()
		return nil
	}
	if value != nil {
		m.LoginValues[field.Name] = value
	}
	m.LoginFieldIndex++
	m.Error = ""
	m.TextInput.SetValue("")
	return m.nextLoginField()
}

func (m *Model) pollSignInCmd(id string, gen int) tea.Cmd {
	ctx, conn := m.readCtx, m.Conn
	return func() tea.Msg {
		status, err := daemon.PollSignIn(ctx, conn, id)
		return signInStatusMsg{ID: id, State: status.State, Message: status.Message, ETag: status.ETag, Instructions: status.Instructions, Accounts: status.Accounts, URL: status.URL, Err: err, Gen: gen}
	}
}

func signInPollTickCmd(id string, gen int) tea.Cmd {
	return tea.Tick(signInPollInterval, func(time.Time) tea.Msg {
		return signInPollMsg{ID: id, Gen: gen}
	})
}

func (m *Model) inputSignInCmd(id, input string, gen int) tea.Cmd {
	conn, etag := m.Conn, m.LoginETag
	return func() tea.Msg {
		if err := daemon.SignInInput(context.Background(), conn, id, input, etag); err != nil {
			return signInStatusMsg{ID: id, Err: err, Gen: gen}
		}
		return signInPollMsg{ID: id, Gen: gen}
	}
}

// cancelSignInCmd drops a sign-in this client no longer waits for, closing the
// daemon's callback listener.
func (m *Model) cancelSignInCmd(id string) tea.Cmd {
	conn := m.Conn
	if id == "" || conn == nil {
		return nil
	}
	return func() tea.Msg {
		_ = daemon.CancelSignIn(context.Background(), conn, id)
		return nil
	}
}

// endSignIn forgets the sign-in in flight and returns the command cancelling it.
func (m *Model) endSignIn() tea.Cmd {
	id := m.LoginID
	m.LoginID = ""
	m.SignInURL = ""
	m.Status = ""
	return m.cancelSignInCmd(id)
}

// Close cancels a sign-in still in flight when the login screen goes away,
// and gives up asking an agent that has not answered.
func (m *Model) Close() tea.Cmd {
	if m.cancelReads != nil {
		m.cancelReads()
	}
	m.closed = true
	m.Generation = screenstate.NextGeneration()
	m.LoginValues = nil
	m.LoginFields = nil
	m.TextInput.SetValue("")
	m.Draft.APIKey = ""
	return tea.Batch(m.endSignIn(), m.cancelAgentEnquiryCmd())
}

// listSignIns reads what the daemon can sign in with, the accounts it holds,
// and which profiles it holds an api key for.
func listSignIns(ctx context.Context, conn *daemon.Connection, gen int) signInsLoadedMsg {
	listed, err := daemon.SignInList(ctx, conn)
	if err != nil {
		return signInsLoadedMsg{Err: err, Gen: gen}
	}
	settings, err := daemon.GetSettings(ctx, conn)
	if err != nil {
		return signInsLoadedMsg{Loaded: true, Listed: listed, Err: err, Gen: gen}
	}
	return signInsLoadedMsg{Loaded: true, Listed: listed, Profiles: &settings.Profiles, MCP: mcpServers(settings), Gen: gen}
}

// InitWithProfiles uses profiles from startup and loads the authentication choices.
func (m *Model) InitWithProfiles(profiles config.Profiles) tea.Cmd {
	conn, ctx, gen := m.Conn, m.readCtx, m.Generation
	profiles.Providers = maps.Clone(profiles.Providers)
	return func() tea.Msg {
		listed, err := daemon.SignInList(ctx, conn)
		return signInsLoadedMsg{Loaded: err == nil, Listed: listed, Profiles: &profiles, Err: err, Gen: gen}
	}
}

// mcpServers is the configured servers, never nil once read.
func mcpServers(settings daemon.Settings) map[string]config.MCPServer {
	if settings.MCP == nil {
		return map[string]config.MCPServer{}
	}
	return settings.MCP
}

func accountLead(a daemon.Account, now time.Time) string {
	if a.NeedsSignIn {
		return chrome.DefaultStyles.Error.Render(chrome.Icon.StatusFailed)
	}
	if _, limited := limitedUntil(a, now); limited {
		return chrome.DefaultStyles.Warning.Render("!")
	}
	return chrome.DefaultStyles.Success.Render(chrome.Icon.StatusReady)
}

func accountTag(a daemon.Account, now time.Time) string {
	if a.NeedsSignIn {
		return chrome.DefaultStyles.Error.Render("needs sign-in")
	}
	until, limited := limitedUntil(a, now)
	if !limited {
		return chrome.DefaultStyles.Warning.Render("")
	}
	return chrome.DefaultStyles.Warning.Render("limited until " + clock(until))
}
