package accounts

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/terminalclient/widgets"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/platform/config"
	"albedo/cli/internal/terminalui"
	"albedo/cli/internal/tui/screens/settings/forms"

	"albedo/cli/internal/terminalclient/chrome"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// accountService is a sign-in service as /accounts names it: what it is
// called, the models it brings, and the subscriptions that sign in to it.
type accountService struct{ Extension, Label, Blurb, Plans string }

// accountServices are the sign-in services /accounts lists first, in this
// order. Keep the names and model lists here so they are easy to update;
// other sign-in services keep the daemon's own label and detail.
var accountServices = []accountService{
	{Extension: "claude", Label: "Claude", Blurb: "Opus, Sonnet, Haiku", Plans: "Pro or Max"},
	{Extension: "codex", Label: "ChatGPT", Blurb: "Astra, Sol, Terra, Luna", Plans: "Plus or Pro"},
	{Extension: "nexus", Label: "Fireworks Nexus", Blurb: "router models with fast and spot tiers", Plans: "nexus CLI"},
}

const nexusKeyNote = "Signing in replaces the nexus CLI's key. Browser keys last 7 days."

const nexusRenewNote = "Sign in as the same user to keep your place in the rotation. A different user joins it."

// keyBlurb is what the API key group can reach.
const keyBlurb = "OpenRouter, Mistral, Bedrock…"

const (
	// otherAgentRow sets up a program that speaks ACP and is none of
	// knownAgents.
	otherAgentRow = "add-acp"
	// geminiMark stands in for Gemini's four-pointed star.
	geminiMark = "✦"
)

// Another albedo has its row beside the sign-in services: its address and key
// are all it takes.
const (
	albedoRow      = "add-albedo-proxy"
	albedoProvider = "albedo-proxy"
)

// rotationModes are how a service's accounts take turns, in the order tab
// cycles them.
var rotationModes = []struct{ ID, Label, Detail string }{
	{daemon.RotationFailover, "one at a time", "Use #1; move down the list when it's limited."},
	{daemon.RotationSpread, "spread evenly", "Each new session or agent starts on the next account and stays there."},
	{daemon.RotationFirst, "only #1", "Never switch; wait when it's limited."},
}

func rotationMode(id string) (label, detail string) {
	for _, mode := range rotationModes {
		if mode.ID == id {
			return mode.Label, mode.Detail
		}
	}
	return rotationModes[0].Label, rotationModes[0].Detail
}

// nextRotation is the mode after id in the cycle.
func nextRotation(id string) string {
	i := slices.IndexFunc(rotationModes, func(mode struct{ ID, Label, Detail string }) bool { return mode.ID == id })
	return rotationModes[(i+1)%len(rotationModes)].ID
}

// The sections and rows of /accounts that are not a service's own.
const (
	sectionKeys     = "API keys"
	sectionACP      = "ACP agents"
	sectionMCP      = "MCP servers"
	sectionTools    = string(ToolSignIns)
	sectionMore     = "sign in to more"
	sectionAdvanced = "advanced"

	rowAccount  = "acct:"
	rowAdd      = "add:"
	rowMore     = "more:"
	rowTool     = "tool:"
	rowKeys     = "keys"
	rowAgent    = "agent:"
	rowNewAgent = "new-agent:"
	rowNewKey   = "new-key:"
	rowMCP      = "mcp"
	rowAdvanced = "advanced"
	rowPending  = "pending"
)

// serviceGroup is one sign-in service with the accounts it holds, in the
// order its rotation uses them.
type serviceGroup struct {
	Extension, Label, Blurb, Mode string
	Accounts                      []daemon.Account
	HasLogin                      bool
}

// rotates reports a service whose accounts take turns, so they are numbered
// and tab and alt+↑↓ change how.
func (g serviceGroup) rotates() bool { return len(g.Accounts) > 1 }

func modelAccount(a daemon.Account) bool { return a.Kind != "key" && a.Kind != "service" }

// serviceName is a sign-in service's label and model list.
func (m *Model) serviceName(extension string) (label, blurb string) {
	if i := slices.IndexFunc(accountServices, func(s accountService) bool { return s.Extension == extension }); i >= 0 {
		return accountServices[i].Label, accountServices[i].Blurb
	}
	if login, ok := m.signInFor(extension); ok {
		return ProviderName(extension, login.Label), login.Detail
	}
	return ProviderName(extension, ""), ""
}

// offeredModelServices puts the familiar subscriptions first and keeps the
// daemon's label and detail for extensions that contribute other sign-ins.
func (m *Model) offeredModelServices() []accountService {
	var services []accountService
	seen := map[string]bool{}
	for _, service := range accountServices {
		if login, ok := m.signInFor(service.Extension); ok && login.Kind != "service" && len(login.Flows) > 0 {
			services = append(services, service)
			seen[service.Extension] = true
		}
	}
	start := len(services)
	for _, login := range m.SignIns {
		if seen[login.ID] || login.Kind == "service" || len(login.Flows) == 0 {
			continue
		}
		services = append(services, accountService{Extension: login.ID, Label: ProviderName(login.ID, login.Label), Blurb: login.Detail})
		seen[login.ID] = true
	}
	slices.SortStableFunc(services[start:], func(a, b accountService) int {
		return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label))
	})
	return services
}

// serviceGroups includes both offered sign-ins and providers that still hold
// saved accounts after their sign-in goes away.
func (m *Model) serviceGroups() []serviceGroup {
	var extensions []string
	for _, service := range m.offeredModelServices() {
		extensions = append(extensions, service.Extension)
	}
	offered := len(extensions)
	for _, a := range m.Accounts {
		if modelAccount(a) && !slices.Contains(extensions, a.Provider) {
			extensions = append(extensions, a.Provider)
		}
	}
	groups := make([]serviceGroup, 0, len(extensions))
	for i, extension := range extensions {
		var ids []string
		byID := map[string]daemon.Account{}
		for _, a := range m.Accounts {
			if a.Provider == extension && modelAccount(a) {
				ids = append(ids, a.ID)
				byID[a.ID] = a
			}
		}
		order, mode := daemon.ServiceRotation(extension, m.Profiles, ids)
		g := serviceGroup{Extension: extension, Mode: mode, HasLogin: i < offered}
		g.Label, g.Blurb = m.serviceName(extension)
		for _, id := range order {
			g.Accounts = append(g.Accounts, byID[id])
		}
		groups = append(groups, g)
	}
	return groups
}

// groupOf is the service an account belongs to.
func (m *Model) groupOf(account daemon.Account) (serviceGroup, bool) {
	for _, g := range m.serviceGroups() {
		if g.Extension == account.Provider && modelAccount(account) {
			return g, true
		}
	}
	return serviceGroup{}, false
}

// accountByID finds an account the daemon listed.
func (m *Model) accountByID(id string) (daemon.Account, bool) {
	i := slices.IndexFunc(m.Accounts, func(a daemon.Account) bool { return a.ID == id })
	if i < 0 {
		return daemon.Account{}, false
	}
	return m.Accounts[i], true
}

// limitedUntil is when an account's limit ends, if it is limited at now.
func limitedUntil(a daemon.Account, now time.Time) (time.Time, bool) {
	until, err := time.Parse(time.RFC3339, chrome.Text(a.LimitedUntil))
	if err != nil || !until.After(now) {
		return time.Time{}, false
	}
	return until, true
}

func keyExpiry(a daemon.Account) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339, chrome.Text(a.ExpiresAt))
	return at, err == nil
}

func keyExpired(a daemon.Account, now time.Time) bool {
	at, ok := keyExpiry(a)
	return ok && !at.After(now)
}

func needsSignIn(a daemon.Account, now time.Time) bool {
	return a.NeedsSignIn || keyExpired(a, now)
}

func timeLeft(d time.Duration) string {
	count, unit := int(d/time.Minute), "minute"
	switch {
	case d < time.Minute:
		return "under a minute"
	case d >= 24*time.Hour:
		count, unit = int(d/(24*time.Hour)), "day"
	case d >= time.Hour:
		count, unit = int(d/time.Hour), "hour"
	}
	if count != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", count, unit)
}

func clock(t time.Time) string { return t.Local().Format("15:04") }

// allLimited reports a service none of whose accounts can run now, at least
// one of them only until a limit ends, and when the first comes back.
func (g serviceGroup) allLimited(now time.Time) (time.Time, bool) {
	var first time.Time
	for _, a := range g.Accounts {
		if disabled(a) {
			continue
		}
		until, limited := limitedUntil(a, now)
		switch {
		case needsSignIn(a, now), !limited:
			return time.Time{}, false
		case first.IsZero() || until.Before(first):
			first = until
		}
	}
	return first, !first.IsZero()
}

// keyName is what a key account reaches: the key provider whose endpoint
// it sends to, else the endpoint's host, else its extension.
func keyName(a daemon.Account) string {
	if a.Endpoint != nil {
		for _, p := range customProviders {
			if p.DefaultURL != "" && p.DefaultURL == *a.Endpoint {
				return p.Label
			}
		}
	}
	if p, ok := customFor(a.Provider); ok && p.Extension != "openai" {
		return p.Label
	}
	return cmp.Or(a.Detail, a.Provider)
}

// sameKeyTarget reports two key accounts that reach the same models.
func sameKeyTarget(a, b daemon.Account) bool {
	return a.Provider == b.Provider && chrome.Text(a.Endpoint) == chrome.Text(b.Endpoint)
}

// signOutConsequence says what keeps working, or stops, once the account
// is signed out.
func (m *Model) signOutConsequence(a daemon.Account) string {
	switch a.Kind {
	case "key":
		name := keyName(a)
		var rest []string
		for _, other := range m.Accounts {
			if other.ID != a.ID && other.Kind == "key" && !disabled(other) && sameKeyTarget(a, other) {
				rest = append(rest, other.Label)
			}
		}
		if len(rest) > 0 {
			return fmt.Sprintf("%s keeps running on %s.", name, strings.Join(rest, ", "))
		}
		return fmt.Sprintf("Models from %s stop until you add another %s key.", name, name)
	case "service":
		return "Tools that use it stop until you sign in again."
	}
	label, _ := m.serviceName(a.Provider)
	var rest []string
	if g, ok := m.groupOf(a); ok {
		for _, other := range g.Accounts {
			if other.ID != a.ID && !disabled(other) {
				rest = append(rest, other.Label)
			}
		}
	}
	if len(rest) > 0 {
		return fmt.Sprintf("%s keeps running on %s.", label, strings.Join(rest, ", "))
	}
	consequence := label + " models stop working and its setup is removed. Sessions keep their history."
	if a.Provider == "nexus" {
		consequence += " The nexus CLI keeps its own key."
	}
	return consequence
}

// lastOfService reports that signing out leaves its service nothing to run.
func (m *Model) lastOfService(a daemon.Account) bool {
	return !strings.Contains(m.signOutConsequence(a), "keeps running")
}

// pendingIn reports the inline sign-in in flight for a provider, and which
// account it signs in again, if any.
func (m *Model) pendingIn(provider string) (accountID string, ok bool) {
	if !m.signingInline() || m.Provider != provider {
		return "", false
	}
	return m.reSignIn, true
}

// signingInline reports a sign-in started from the accounts list, which
// stays on screen while it runs.
func (m *Model) signingInline() bool {
	return m.inline && (m.Step == StepOAuth)
}

// accountsEmpty reports the first run: nothing signed in, no key and no
// setup, so the screen offers the sign-ins up front instead of a list.
func (m *Model) accountsEmpty() bool {
	if m.destination == ToolSignIns || !m.loaded || len(m.Profiles.Providers) > 0 || m.signingInline() {
		return false
	}
	return !slices.ContainsFunc(m.Accounts, func(a daemon.Account) bool { return a.Kind != "service" })
}

// accountColumns are the widths of an account row's label, plan and status
// in width cells after its lead.
func accountColumns(width int) (label, plan, status int) {
	label, plan, status = 22, 11, 15
	if spare := width - (3 + label + 1 + plan + status + 3); spare < 0 {
		label = max(8, label+spare)
	}
	return label, plan, status
}

// buildChoosePicker lists what the screen shows: the accounts, or the
// advanced setups when they are open.
func (m *Model) buildChoosePicker() {
	if m.advanced {
		m.buildAdvancedPicker()
		return
	}
	m.buildAccountsPicker()
}

// buildAccountsPicker lists the accounts one section per service, each
// closed by a row that adds another, then API keys, tool sign-ins, the
// services not yet signed in to, and the advanced setups. The cursor stays
// on its row across a rebuild.
func (m *Model) buildAccountsPicker() {
	keep := m.focus
	m.focus = ""
	if keep == "" {
		if row, ok := m.ChoosePicker.HighlightedListRow(); ok {
			keep = row.Key
		}
	}
	var rows []widgets.ListRow
	titles := map[string]func(width int) string{}
	if m.destination == ToolSignIns {
		rows = m.toolRows()
	} else {
		rows = m.modelAccountRows(titles)
	}

	if !slices.ContainsFunc(rows, func(r widgets.ListRow) bool { return r.Key == keep }) {
		keep = ""
		if i := slices.IndexFunc(rows, func(r widgets.ListRow) bool { return strings.HasPrefix(r.Key, rowAccount) }); i >= 0 {
			keep = rows[i].Key
		}
	}
	if m.signingInline() {
		keep = rowPending
	}
	if !m.loaded {
		// Nothing is known until the daemon answers, not even what to add.
		rows = nil
	}
	empty := "loading accounts…"
	if m.destination == ToolSignIns && m.loaded {
		empty = "no tool sign-ins available"
	}
	if !m.loaded && m.Error != "" {
		empty = "could not load accounts"
	}
	items := make([]loginItem, len(rows))
	for i, r := range rows {
		items[i] = loginItem{ID: r.Key, Label: r.Name}
	}
	p := loginPick{ListView: widgets.NewListView("find an account"), empty: empty, items: items}
	p.SetListSize(m.Width, m.Height)
	p.SectionTitle = func(section string, width int) string {
		if title, ok := titles[section]; ok {
			return title(width)
		}
		return chrome.SectionRule(section, 0, width)
	}
	p.selectInitial(rows, keep)
	m.ChoosePicker = p
}

func (m *Model) pendingRow(section string) widgets.ListRow {
	return widgets.ListRow{Key: rowPending, Section: section, Name: "signing in…", Draw: func(int, []int) string {
		return chrome.DefaultStyles.Agent.Render(chrome.Icon.StatusWaiting) + "  " + chrome.DefaultStyles.Agent.Render("signing in… finish in your browser")
	}, Detail: m.pendingPane}
}

// ProviderName shows the built-in service names when older daemons send action phrases.
func ProviderName(id, declared string) string {
	for _, service := range accountServices {
		if service.Extension == id {
			return service.Label
		}
	}
	for _, provider := range customProviders {
		if provider.Extension == id && provider.ID == "add-"+id {
			return provider.Label
		}
	}
	switch id {
	case "honcho":
		return "Honcho"
	case "colab":
		return "Google Colab"
	default:
		return cmp.Or(declared, id)
	}
}

func (m *Model) toolRows() []widgets.ListRow {
	var rows []widgets.ListRow
	connected := map[string]bool{}
	section := sectionTools
	if m.destination == ToolSignIns {
		section = ""
	}
	for _, a := range m.Accounts {
		if a.Kind != "service" || (m.toolOwner != "" && a.Provider != m.toolOwner) {
			continue
		}
		connected[a.Provider] = true
		service, detail := m.serviceName(a.Provider)
		status := "connected"
		if a.NeedsSignIn {
			status = "needs sign-in"
		}
		row := widgets.ListRow{
			Key: rowAccount + a.ID, Section: section, Name: service, Desc: a.Label,
			Tag: chrome.DefaultStyles.Muted.Render(status), Search: []string{a.Provider, chrome.Text(a.Email), detail},
			Detail: func(width int) []string {
				lines := widgets.PaneTitle(service, detail, width)
				lines = append(lines, widgets.FactRows("account", a.Label, width)...)
				return append(lines, widgets.FactRows("status", status, width)...)
			},
		}
		rows = append(rows, row)
	}
	for _, login := range m.SignIns {
		if login.Kind != "service" || (m.toolOwner != "" && login.ID != m.toolOwner) {
			continue
		}
		if _, pending := m.pendingIn(login.ID); pending {
			rows = append(rows, m.pendingRow(section))
		} else if !connected[login.ID] {
			rows = append(rows, widgets.ListRow{
				Key: rowTool + login.ID, Section: section, Name: ProviderName(login.ID, login.Label),
				Tag: chrome.DefaultStyles.Muted.Render("signed out"), Search: []string{login.ID, login.Detail},
				Detail: func(width int) []string {
					return widgets.PaneTitle(ProviderName(login.ID, login.Label), login.Detail, width)
				},
			})
		}
	}
	return rows
}

func (m *Model) modelAccountRows(titles map[string]func(int) string) []widgets.ListRow {
	rows, more := m.serviceGroupRows(titles)
	agentRows, moreAgents := m.agentRows(titles)
	rows = append(rows, agentRows...)
	keyRows, moreKeys := m.keyAccountRows(titles)
	rows = append(rows, keyRows...)
	rows = append(rows, m.mcpRows(titles)...)
	more = append(append(more, moreAgents...), moreKeys...)
	if m.destination == "" {
		rows = append(rows, m.toolRows()...)
	}
	titles[sectionMore] = func(width int) string { return accountsRule(sectionMore, -1, "", width) }
	rows = append(rows, more...)
	titles[sectionAdvanced] = func(width int) string { return accountsRule(sectionAdvanced, -1, "", width) }
	return append(rows, m.advancedSetupRow())
}

func (m *Model) serviceGroupRows(titles map[string]func(int) string) ([]widgets.ListRow, []widgets.ListRow) {
	var rows, more []widgets.ListRow
	for _, group := range m.serviceGroups() {
		reSign, pending := m.pendingIn(group.Extension)
		if len(group.Accounts) == 0 && !pending {
			if group.HasLogin {
				more = append(more, m.moreRow(rowMore+group.Extension, group.Label, group.Blurb, m.servicePane(group)))
			}
			continue
		}
		section := group.Label
		titles[section] = m.groupTitle(group)
		for i, account := range group.Accounts {
			if pending && reSign == account.ID {
				rows = append(rows, m.pendingRow(section))
				continue
			}
			rows = append(rows, m.accountRow(account, section, group, i))
		}
		switch {
		case pending && reSign == "":
			rows = append(rows, m.pendingRow(section))
		case group.HasLogin:
			rows = append(rows, m.addRow(rowAdd+group.Extension, section, "add a "+group.Label+" account", m.servicePane(group)))
		}
	}
	return rows, more
}

func (m *Model) keyAccountRows(titles map[string]func(int) string) ([]widgets.ListRow, []widgets.ListRow) {
	var keys []daemon.Account
	for _, account := range m.Accounts {
		if account.Kind == "key" {
			keys = append(keys, account)
		}
	}
	var more []widgets.ListRow
	if !slices.ContainsFunc(keys, func(a daemon.Account) bool { return a.Provider == albedoProvider }) {
		p, _ := customProviderByID(albedoRow)
		more = append(more, m.moreRow(rowNewKey+albedoRow, p.Label, p.Detail, newKeyPane(p)))
	}
	if len(keys) == 0 {
		return nil, append(more, m.moreRow(rowKeys, "API key or endpoint", keyBlurb, m.keysPane()))
	}
	titles[sectionKeys] = func(width int) string { return accountsRule(sectionKeys, len(keys), "", width) }
	rows := make([]widgets.ListRow, 0, len(keys)+1)
	for _, account := range keys {
		rows = append(rows, m.accountRow(account, sectionKeys, serviceGroup{}, 0))
	}
	rows = append(rows, m.addRow(rowKeys, sectionKeys, "add a key", m.keysPane()))
	return rows, more
}

// newKeyPane names a key provider and what its setup starts from.
func newKeyPane(p customProvider) func(int) []string {
	return func(width int) []string {
		lines := widgets.PaneTitle(p.Label, p.Detail, width)
		for _, fact := range p.facts() {
			lines = append(lines, widgets.FactRows(fact.label, fact.value, width)...)
		}
		return lines
	}
}

// agentNames are the saved setups an external agent runs, by name.
func (m *Model) agentNames() []string {
	var names []string
	for name, settings := range m.Profiles.Providers {
		if settings.Agent != nil && len(settings.Agent.Command) > 0 {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// agentTitle is what the list calls an agent setup: a known agent's label
// under the name its row suggests, else the setup's name.
func agentTitle(name string, agent config.Agent) string {
	for _, p := range knownAgents() {
		if p.DefaultName == name && p.Agent.Flavor == agent.Flavor {
			return p.Label
		}
	}
	return name
}

// agentRows lists the agent setups and what adds one. With none saved, the
// agents wait under "sign in to more" instead.
func (m *Model) agentRows(titles map[string]func(int) string) ([]widgets.ListRow, []widgets.ListRow) {
	names := m.agentNames()
	other, _ := customProviderByID(otherAgentRow)
	if len(names) == 0 {
		var more []widgets.ListRow
		for _, p := range append(knownAgents(), other) {
			more = append(more, m.moreRow(rowNewAgent+p.ID, p.Label, p.Detail, newAgentPane(p)))
		}
		return nil, more
	}
	titles[sectionACP] = func(width int) string { return accountsRule(sectionACP, len(names), "", width) }
	known := knownAgents()
	rows := make([]widgets.ListRow, 0, len(names)+len(known)+1)
	saved := map[string]bool{}
	for _, name := range names {
		settings := m.Profiles.Providers[name]
		saved[settings.Agent.Flavor] = true
		rows = append(rows, m.agentRow(name, settings))
	}
	for _, p := range known {
		if !saved[p.Agent.Flavor] {
			rows = append(rows, m.addRow(rowNewAgent+p.ID, sectionACP, "add "+p.Label, newAgentPane(p)))
		}
	}
	return append(rows, m.addRow(rowNewAgent+other.ID, sectionACP, "add another ACP agent", newAgentPane(other))), nil
}

// agentRow is one agent setup: its mark, name, model and command.
func (m *Model) agentRow(name string, settings config.Settings) widgets.ListRow {
	agent := *settings.Agent
	title := agentTitle(name, agent)
	command := forms.JoinCommand(agent.Command[0], agent.Command[1:])
	mark := chrome.DefaultStyles.Muted.Render("›")
	if agent.Flavor == config.AgentAntigravity {
		mark = chrome.DefaultStyles.Agent.Render(geminiMark)
	}
	return widgets.ListRow{
		Key: rowAgent + name, Section: sectionACP, Name: title, Desc: settings.Model, Search: []string{name, command},
		Draw: func(width int, hits []int) string {
			lw, pw, _ := accountColumns(width)
			line := mark + "  " + widgets.MarkedCell(title, hits, lw, lipgloss.NewStyle()) + " " +
				chrome.DefaultStyles.Muted.Render(chrome.Cell(settings.Model, pw+8, false))
			if room := width - lw - pw - 12; room > 3 {
				line += " " + chrome.DefaultStyles.Faint.Render(ansi.Truncate(command, room, "…"))
			}
			if name == m.Profiles.Active {
				line += " " + chrome.DefaultStyles.Faint.Render("· default")
			}
			return line
		},
		Detail: func(width int) []string {
			lines := widgets.PaneTitle(title, "ACP agent", width)
			lines = append(lines, widgets.FactRows("model", settings.Model, width)...)
			for _, fact := range agentFacts(agent) {
				lines = append(lines, widgets.FactRows(fact.label, fact.value, width)...)
			}
			lines = append(lines, "")
			return append(lines, widgets.PaneNote("enter changes how it starts. Saving asks the agent nothing.", width)...)
		},
	}
}

// newAgentPane says what choosing the agent row p sets up.
func newAgentPane(p customProvider) func(int) []string {
	return func(width int) []string {
		lines := widgets.PaneTitle(p.Label, p.Detail, width)
		note := "enter names the setup, then asks for the command that starts the agent."
		if command := p.Agent.Command; len(command) > 0 {
			note = "enter names the setup and starts it from `" + strings.Join(command, " ") + "`. " +
				p.Label + " keeps its own sign-in: " + p.AgentSignIn + " once if it asks."
		}
		return append(lines, widgets.PaneNote(note, width)...)
	}
}

// mcpRows lists the configured MCP servers and a row that opens their page,
// once the servers have been read.
func (m *Model) mcpRows(titles map[string]func(int) string) []widgets.ListRow {
	if m.MCPServers == nil {
		return nil
	}
	names := slices.Sorted(maps.Keys(m.MCPServers))
	count, add := len(names), "add or edit MCP servers"
	if count == 0 {
		count, add = -1, "add an MCP server"
	}
	titles[sectionMCP] = func(width int) string { return accountsRule(sectionMCP, count, "", width) }
	rows := make([]widgets.ListRow, 0, len(names)+1)
	for _, name := range names {
		server := m.MCPServers[name]
		address := mcpAddress(server)
		state := chrome.DefaultStyles.Success.Render("●")
		if server.Enabled != nil && !*server.Enabled {
			state = chrome.DefaultStyles.Faint.Render("○")
		}
		rows = append(rows, widgets.ListRow{
			Key: rowMCP + ":" + name, Section: sectionMCP, Name: name, Desc: address, Search: []string{address},
			Draw: func(width int, hits []int) string {
				lw, _, _ := accountColumns(width)
				return state + "  " + widgets.MarkedCell(name, hits, lw, lipgloss.NewStyle()) + " " +
					chrome.DefaultStyles.Faint.Render(ansi.Truncate(server.Type+" · "+address, max(1, width-lw-4), "…"))
			},
			Detail: m.mcpPane,
		})
	}
	return append(rows, m.addRow(rowMCP, sectionMCP, add, m.mcpPane))
}

// mcpAddress is where a server is reached: its URL, command or socket.
func mcpAddress(server config.MCPServer) string {
	switch server.Type {
	case "stdio":
		return forms.JoinCommand(server.Command, server.Args)
	case "socket":
		return server.Socket
	}
	return server.URL
}

func (m *Model) mcpPane(width int) []string {
	lines := widgets.PaneTitle("MCP servers", "tool servers every session can reach", width)
	return append(lines, widgets.PaneNote("enter opens the MCP servers page, where you add, edit, sign in to and turn off servers.", width)...)
}

func (m *Model) advancedSetupRow() widgets.ListRow {
	return widgets.ListRow{
		Key: rowAdvanced, Section: sectionAdvanced, Name: "setups", Desc: "models, endpoints, protocols, pins",
		Search: []string{"profiles", "advanced"},
		Draw: func(width int, hits []int) string {
			lw, _, _ := accountColumns(width)
			return chrome.DefaultStyles.Muted.Render("⋯") + "  " + widgets.MarkedCell("setups", hits, lw, lipgloss.NewStyle()) + " " +
				chrome.DefaultStyles.Faint.Render(ansi.Truncate("models, endpoints, protocols, pins", max(1, width-lw-4), "…"))
		},
		Detail: m.advancedPane,
	}
}

// accountsRule heads a section: " ─ Claude 2 · one at a time ───". A
// negative count shows none.
func accountsRule(label string, count int, extra string, width int) string {
	head := " " + label + " "
	tail := ""
	if count >= 0 {
		tail = fmt.Sprintf("%d ", count)
	}
	used := 2 + ansi.StringWidth(head+tail) + ansi.StringWidth(extra)
	if extra != "" {
		used++
	}
	out := chrome.DefaultStyles.Decor.Render(" ─") + chrome.DefaultStyles.Muted.Bold(true).Render(head) + chrome.DefaultStyles.Decor.Render(tail)
	if extra != "" {
		out += extra + " "
	}
	return out + chrome.DefaultStyles.Decor.Render(strings.Repeat("─", max(2, width-used)))
}

// groupTitle is a service's rule: its name, how many accounts it has, and
// how they take turns, or when the first is back if every one is limited.
func (m *Model) groupTitle(g serviceGroup) func(width int) string {
	extra := ""
	if back, all := g.allLimited(m.now()); all {
		extra = chrome.DefaultStyles.Faint.Render("· ") + chrome.DefaultStyles.Warning.Render("all limited · back "+clock(back))
	} else if g.rotates() {
		label, _ := rotationMode(g.Mode)
		extra = chrome.DefaultStyles.Faint.Render("· " + label)
	}
	return func(width int) string { return accountsRule(g.Label, len(g.Accounts), extra, width) }
}

// accountState is an account's dot, its short status for the row, and its
// longer one for the pane, each in its colour.
func accountState(a daemon.Account, now time.Time) (dot, short, long string) {
	if disabled(a) {
		return chrome.DefaultStyles.Faint.Render(chrome.Icon.StatusOff), chrome.DefaultStyles.Faint.Render("disabled"), chrome.DefaultStyles.Faint.Render("disabled")
	}
	if a.NeedsSignIn {
		return chrome.DefaultStyles.Error.Render(chrome.Icon.StatusFailed), chrome.DefaultStyles.Error.Render("sign in again"), chrome.DefaultStyles.Error.Render("needs sign-in")
	}
	if keyExpired(a, now) {
		return chrome.DefaultStyles.Error.Render(chrome.Icon.StatusFailed), chrome.DefaultStyles.Error.Render("key expired"), chrome.DefaultStyles.Error.Render("key expired · sign in again")
	}
	if until, limited := limitedUntil(a, now); limited {
		return chrome.DefaultStyles.Warning.Render(chrome.Icon.StatusLimited), chrome.DefaultStyles.Warning.Render("back " + clock(until)), chrome.DefaultStyles.Warning.Render("limited until " + clock(until))
	}
	if a.Source == "env" {
		return chrome.DefaultStyles.Success.Render(chrome.Icon.StatusReady), chrome.DefaultStyles.Faint.Render("environment"), chrome.DefaultStyles.Success.Render("ready")
	}
	return chrome.DefaultStyles.Success.Render(chrome.Icon.StatusReady), chrome.DefaultStyles.Muted.Render("ready"), chrome.DefaultStyles.Success.Render("ready")
}

// accountPlan is the small tag after an account's label: its plan, or for a
// key what it reaches.
func accountPlan(a daemon.Account) string {
	if a.Kind == "key" {
		return keyName(a)
	}
	return chrome.Text(a.Plan)
}

// accountRow is one account: its state, label, plan, status, and its place
// in the rotation when the service has several.
func (m *Model) accountRow(a daemon.Account, section string, g serviceGroup, index int) widgets.ListRow {
	place := ""
	if g.rotates() {
		place = fmt.Sprintf("#%d", index+1)
	}
	plan := accountPlan(a)
	return widgets.ListRow{
		Key: rowAccount + a.ID, Section: section, Name: a.Label, Desc: plan, Search: []string{chrome.Text(a.Email)},
		Draw: func(width int, hits []int) string {
			lw, pw, sw := accountColumns(width)
			dot, short, _ := accountState(a, m.now())
			status := short + strings.Repeat(" ", max(1, sw-ansi.StringWidth(short)))
			return dot + "  " + widgets.MarkedCell(a.Label, hits, lw, lipgloss.NewStyle()) + " " +
				chrome.DefaultStyles.Muted.Render(chrome.Cell(plan, pw-1, false)) + " " + status + chrome.DefaultStyles.Faint.Render(place)
		},
		Detail: func(width int) []string { return m.accountPane(a, width) },
	}
}

// addRow closes a section with what adds to it.
func (m *Model) addRow(key, section, label string, pane func(int) []string) widgets.ListRow {
	return widgets.ListRow{Key: key, Section: section, Name: label, Draw: func(width int, hits []int) string {
		return chrome.DefaultStyles.Muted.Render("+") + "  " + widgets.MarkedCell(label, hits, max(1, width-3), chrome.DefaultStyles.Muted)
	}, Detail: pane}
}

// moreRow is a service not signed in to yet, with what it brings.
func (m *Model) moreRow(key, label, blurb string, pane func(int) []string) widgets.ListRow {
	return widgets.ListRow{Key: key, Section: sectionMore, Name: label, Desc: blurb, Draw: func(width int, hits []int) string {
		lw, _, _ := accountColumns(width)
		line := chrome.DefaultStyles.Muted.Render("+") + "  " + widgets.MarkedCell(label, hits, lw, lipgloss.NewStyle())
		if room := width - lw - 4; room > 3 && blurb != "" {
			line += " " + chrome.DefaultStyles.Muted.Render(ansi.Truncate(blurb, room, "…"))
		}
		return line
	}, Detail: pane}
}

// accountPane is what an account's detail says: its status, models and
// place, then what enter or ctrl+x does with it.
func (m *Model) accountPane(a daemon.Account, width int) []string {
	service, blurb := m.serviceName(a.Provider)
	switch a.Kind {
	case "key":
		service, blurb = "API keys", "from "+keyName(a)
	case "service":
		service, blurb = "tool sign-in", ""
	}
	subtitle := service
	if plan := accountPlan(a); plan != "" {
		subtitle += " · " + plan
	}
	lines := widgets.PaneTitle(a.Label, subtitle, width)
	_, _, long := accountState(a, m.now())
	lines = append(lines, widgets.FactRows("status", long, width)...)
	if blurb != "" {
		lines = append(lines, widgets.FactRows("models", blurb, width)...)
	}
	lines = append(lines, keyExpiryRows(a, m.now(), width)...)
	g, grouped := m.groupOf(a)
	if grouped && g.rotates() {
		place := slices.IndexFunc(g.Accounts, func(o daemon.Account) bool { return o.ID == a.ID }) + 1
		mode, _ := rotationMode(g.Mode)
		lines = append(lines, widgets.FactRows("rotation", fmt.Sprintf("#%d of %d · %s", place, len(g.Accounts), mode), width)...)
	}
	if email := chrome.Text(a.Email); email != "" && email != a.Label {
		lines = append(lines, widgets.FactRows("email", email, width)...)
	}
	if a.Source == "env" {
		lines = append(lines, widgets.FactRows("source", "the daemon's environment", width)...)
	}
	lines = append(lines, "")
	lines = append(lines, limitNote(a, m.now(), service, width)...)
	return append(lines, m.accountNote(a, service, width)...)
}

// accountNote is what the pane says can be done with an account
// (albedo-suite: split from accountPane, which disabled accounts made too
// branchy).
func (m *Model) accountNote(a daemon.Account, service string, width int) []string {
	g, grouped := m.groupOf(a)
	back, all := g.allLimited(m.now())
	var lines []string
	switch {
	case a.Source == "env":
		lines = append(lines, widgets.PaneNote("This account comes from the daemon's environment. Change or remove it there.", width)...)
	case disabled(a):
		lines = append(lines, widgets.PaneNote("Disabled: it stays signed in, but rotation and pinned setups skip it. ctrl+t enables it again.", width)...)
	case needsSignIn(a, m.now()):
		lines = append(lines, signInAgainNote(a, service, width)...)
	case grouped && all:
		lines = append(lines, widgets.PaneNote(fmt.Sprintf("Every %s account is limited. Sessions on %s wait until %s.", service, service, clock(back)), width)...)
		if other := m.readyServiceBesides(a.Provider); other != "" {
			// A sentence of its own, so the wrap never breaks after the slash.
			lines = append(lines, widgets.PaneNote("/model can switch them to "+other+".", width)...)
		}
	default:
		lines = append(lines, widgets.PaneNote("ctrl+d signs out this account. "+m.signOutConsequence(a), width)...)
		if toggleable(a) {
			lines = append(lines, widgets.PaneNote("ctrl+t disables it without signing out; other accounts keep running.", width)...)
		}
	}
	return lines
}

func keyExpiryRows(a daemon.Account, now time.Time, width int) []string {
	at, ok := keyExpiry(a)
	if !ok || !at.After(now) {
		return nil
	}
	return widgets.FactRows("key", "expires in "+timeLeft(at.Sub(now))+" · "+at.Local().Format("Jan 2 15:04"), width)
}

func signInAgainNote(a daemon.Account, service string, width int) []string {
	if a.NeedsSignIn {
		return widgets.PaneNote(service+" ended this sign-in. Press enter to sign in again and keep this account's place in the rotation. Rotation skips the account until then.", width)
	}
	return widgets.PaneNote("This key expired. Press enter to sign in again and keep this account's place in the rotation.", width)
}

// limitNote offers to clear a limited account's limit, which the provider
// may have lifted before the time it named.
func limitNote(a daemon.Account, now time.Time, service string, width int) []string {
	if _, limited := limitedUntil(a, now); !limited || needsSignIn(a, now) {
		return nil
	}
	return widgets.PaneNote("ctrl+l clears the limit if "+service+" lifted it early.", width)
}

// readyServiceBesides names another service with an account that can run
// now, for sessions to move to.
func (m *Model) readyServiceBesides(extension string) string {
	for _, g := range m.serviceGroups() {
		if g.Extension == extension {
			continue
		}
		for _, a := range g.Accounts {
			if _, limited := limitedUntil(a, m.now()); !limited && !needsSignIn(a, m.now()) && !disabled(a) {
				return g.Label
			}
		}
	}
	return ""
}

func (g serviceGroup) joinNote(subject string) string {
	if g.Extension == "nexus" {
		return nexusRenewNote
	}
	return fmt.Sprintf("%s joins the rotation as #%d.", subject, len(g.Accounts)+1)
}

// servicePane is what adding an account to a service says.
func (m *Model) servicePane(g serviceGroup) func(int) []string {
	return func(width int) []string {
		lines := widgets.PaneTitle(g.Label, g.Blurb, width)
		note := "enter opens the " + g.Label + " sign-in page in your browser. Nothing else to answer."
		if len(g.Accounts) > 0 {
			note = fmt.Sprintf("enter opens the %s sign-in page in your browser. %s", g.Label, g.joinNote("The new account"))
		}
		lines = append(lines, widgets.PaneNote(note, width)...)
		if g.Extension == "nexus" {
			lines = append(lines, "")
			lines = append(lines, widgets.PaneNote(nexusKeyNote, width)...)
		}
		return lines
	}
}

func (m *Model) keysPane() func(int) []string {
	return func(width int) []string {
		lines := widgets.PaneTitle("API key or endpoint", keyBlurb, width)
		return append(lines, widgets.PaneNote("enter lists the key providers: OpenRouter, Mistral, Bedrock, Vertex, any OpenAI- or Anthropic-compatible endpoint.", width)...)
	}
}

func (m *Model) advancedPane(width int) []string {
	lines := widgets.PaneTitle("Setups", "advanced", width)
	return append(lines, widgets.PaneNote("Press enter to view your named setups. View starting models, endpoints, protocols, keys, and accounts pinned to a setup.", width)...)
}

// pendingPane is the sign-in in flight: the link to finish it on another
// machine, and where the account will go.
func (m *Model) pendingPane(width int) []string {
	label, _ := m.serviceName(m.Provider)
	lines := widgets.PaneTitle("signing in to "+label, "", width)
	if !m.acceptsSignInInput() {
		lines = append(lines, m.deviceInstructions(width)...)
		return lines
	}
	if m.SignInURL == "" {
		lines = append(lines, chrome.DefaultStyles.Muted.Render(cmp.Or(m.Status, "starting sign-in…")))
	} else {
		lead := "Open this page to sign in, or on another machine:"
		if m.openBrowser != nil {
			lead = "Your browser opened the sign-in page. If it didn't, or you're on another machine:"
		}
		lines = append(lines, widgets.PaneNote(lead, width)...)
		lines = append(lines, "")
		lines = append(lines, chrome.LinkRows(m.SignInURL, width)...)
	}
	if m.LoginInstructions != "" {
		lines = append(lines, "")
		lines = append(lines, widgets.PaneNote(m.LoginInstructions, width)...)
	}
	lines = append(lines, "")
	note := "then paste the whole address the page ends on above."
	if m.LoginFlow == "manual" {
		note = "then paste the code above."
	}
	g := serviceGroup{}
	for _, group := range m.serviceGroups() {
		if group.Extension == m.Provider {
			g = group
		}
	}
	switch {
	case m.reSignIn != "":
		note += " It keeps its place in the rotation."
	case len(g.Accounts) > 0:
		note += " " + g.joinNote("It")
	}
	return append(lines, widgets.PaneNote(note, width)...)
}

// accountsHints are the keys for the highlighted row of the accounts list.
func (m *Model) accountsHints() []chrome.Hint {
	if m.signingInline() {
		return m.inlineSignInHints()
	}
	row, ok := m.ChoosePicker.HighlightedListRow()
	if !ok {
		return []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "esc", Does: "back"}}
	}
	id, isAccount := strings.CutPrefix(row.Key, rowAccount)
	if !isAccount {
		verb := "sign in"
		switch {
		case row.Key == rowKeys:
			verb = "choose"
		case row.Key == rowAdvanced, strings.HasPrefix(row.Key, rowMCP):
			verb = "open"
		case strings.HasPrefix(row.Key, rowAgent):
			return []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "enter", Does: "edit"}, {Key: "ctrl+x", Does: "remove"}, {Key: "esc", Does: "back"}}
		case strings.HasPrefix(row.Key, rowNewAgent), strings.HasPrefix(row.Key, rowNewKey):
			verb = "set up"
		}
		return []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "enter", Does: verb}, {Key: "esc", Does: "back"}}
	}
	account, _ := m.accountByID(id)
	return m.accountRowHints(account)
}

func (m *Model) inlineSignInHints() []chrome.Hint {
	if m.signInOver() {
		return []chrome.Hint{{Key: "enter", Does: "try again"}, {Key: "esc", Does: "back"}}
	}
	var hints []chrome.Hint
	if m.acceptsSignInInput() {
		hints = append(hints, m.submitHint())
	}
	if m.openBrowser != nil && m.SignInURL != "" {
		hints = append(hints, chrome.Hint{Key: "ctrl+o", Does: "open browser"})
	}
	return append(hints, chrome.Hint{Key: "esc", Does: "cancel sign-in"})
}

func (m *Model) accountRowHints(account daemon.Account) []chrome.Hint {
	var lift []chrome.Hint
	if _, limited := limitedUntil(account, m.now()); limited {
		lift = []chrome.Hint{{Key: "ctrl+l", Does: "clear limit"}}
	}
	if account.Source == "env" {
		return slices.Concat([]chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}}, lift, []chrome.Hint{{Key: "esc", Does: "back"}})
	}
	if needsSignIn(account, m.now()) && !disabled(account) {
		return []chrome.Hint{{Key: "enter", Does: "sign in again"}, {Key: chrome.VerticalKeys, Does: "select"}, {Key: "ctrl+t", Does: "disable"}, {Key: "ctrl+d", Does: "sign out"}, {Key: "esc", Does: "back"}}
	}
	hints := []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}}
	if m.destination == ToolSignIns {
		hints = append(hints, chrome.Hint{Key: "enter", Does: "sign out"})
	}
	if toggleable(account) {
		hints = append(hints, chrome.Hint{Key: "ctrl+t", Does: toggleVerb(account)})
	}
	if group, ok := m.groupOf(account); ok && group.rotates() {
		hints = append(hints, chrome.Hint{Key: "tab", Does: "rotation"}, chrome.Hint{Key: chrome.AltVerticalKeys, Does: "order"})
	}
	hints = append(hints, lift...)
	hints = append(hints, chrome.Hint{Key: "ctrl+r", Does: "rename"})
	if m.destination != ToolSignIns {
		hints = append(hints, chrome.Hint{Key: "ctrl+d", Does: "sign out"})
	}
	return append(hints, chrome.Hint{Key: "esc", Does: "back"})
}

// accountsFooter is the list's keys with the status or error beside them,
// or the sign-out question.
func (m *Model) accountsFooter(render chrome.FooterRenderer, width int) string {
	if m.Step == StepRemove {
		return m.signOutFooter(render, width)
	}
	if m.Step == StepSaving {
		return chrome.StatusRows(width, chrome.DefaultStyles.Faint.Render(cmp.Or(m.listBusy, "saving…")))
	}
	if m.accountsEmpty() {
		hints := []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}, {Key: "enter", Does: "choose"}, {Key: "esc", Does: "later"}}
		if m.Error != "" {
			return render(width, hints, chrome.DefaultStyles.Error.Render(m.Error), true)
		}
		return render(width, hints, "", false)
	}
	hints := m.accountsHints()
	if m.Error != "" {
		return render(width, hints, chrome.DefaultStyles.Error.Render(m.Error), true)
	}
	status := m.Status
	if m.signingInline() {
		status = ""
	}
	if status != "" {
		return render(width, hints, chrome.DefaultStyles.Faint.Render(status), true)
	}
	return render(width, hints, "", false)
}

// signOutFooter asks before signing out, saying what keeps running or
// stops: the question and its consequence on one row when they fit.
func (m *Model) signOutFooter(render chrome.FooterRenderer, width int) string {
	if m.Removing.Kind != "account" {
		return m.confirm.RenderFooter(render, width, m.Error)
	}
	question := " Sign out " + chrome.SingleLine(m.Removing.Label) + "? "
	consequence := chrome.PlainText(m.confirm.Prompt)
	style := chrome.DefaultStyles.Muted
	if a, ok := m.accountByID(m.Removing.ID); ok && m.lastOfService(a) {
		style = chrome.DefaultStyles.Warning
	}
	var rows []string
	if !strings.Contains(consequence, "\n") && ansi.StringWidth(question+consequence) < width {
		rows = append(rows, chrome.DefaultStyles.Bold.Render(question)+style.Render(consequence))
	} else {
		rows = append(rows, chrome.DefaultStyles.Bold.Render(ansi.Truncate(question, max(1, width-1), "…")))
		for line := range strings.SplitSeq(ansi.Wrap(consequence, max(1, width-2), " "), "\n") {
			rows = append(rows, " "+style.Render(line))
		}
	}
	verb := "sign out"
	if m.Error != "" {
		rows = append(rows, " "+chrome.DefaultStyles.Error.Render(ansi.Truncate(chrome.SingleLine(m.Error), max(1, width-1), "…")))
		verb = "retry"
	}
	return strings.Join(append(rows, render(width, []chrome.Hint{{Key: "enter", Does: verb}, {Key: "esc", Does: "cancel"}}, "", false)), "\n")
}

// accountsKey handles the accounts list's own keys and reports whether it
// took the key; the rest move and filter the list.
func (m *Model) accountsKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	key := msg.String()
	row, ok := m.ChoosePicker.HighlightedListRow()
	if !ok {
		return false, nil
	}
	switch key {
	case "tab", "alt+up", "alt+down", "ctrl+r", "ctrl+t", "ctrl+x", "ctrl+d", "ctrl+l":
	default:
		return false, nil
	}
	if name, isAgent := strings.CutPrefix(row.Key, rowAgent); isAgent {
		if key == "ctrl+x" || key == "ctrl+d" {
			return true, m.confirmRemoval(removal{Kind: "provider", ID: name, Label: name})
		}
		return true, nil
	}
	id, isAccount := strings.CutPrefix(row.Key, rowAccount)
	account, known := m.accountByID(id)
	if !isAccount || !known {
		return true, nil
	}
	if key == "ctrl+l" {
		return true, m.clearLimit(account)
	}
	if account.Source == "env" {
		m.Error = ""
		m.Status = "These accounts come from the daemon's environment. Change them there."
		return true, nil
	}
	switch key {
	case "ctrl+r":
		return true, m.askAccountRename(account)
	case "ctrl+t":
		if !toggleable(account) {
			m.Error = ""
			m.Status = "tool sign-ins have no switch; ctrl+d signs out"
			return true, nil
		}
		return true, m.toggleAccount(account)
	case "ctrl+x", "ctrl+d":
		return true, m.confirmRemoval(removal{Kind: "account", Provider: account.Provider, ID: account.ID, Label: account.Label})
	default:
		return true, m.rotateAccountKey(key, account)
	}
}

// clearLimit forgets a limited account's limit, for when the provider
// lifted it before the time it named, then re-reads the accounts.
func (m *Model) clearLimit(account daemon.Account) tea.Cmd {
	if _, limited := limitedUntil(account, m.now()); !limited {
		return nil
	}
	m.Error = ""
	m.Step = StepSaving
	m.focus = rowAccount + account.ID
	m.listBusy = "clearing " + account.Label + "'s limit…"
	m.buildChoosePicker()
	conn, id := m.Conn, account.ID
	return m.reloadCmd(func(ctx context.Context) error { _, err := daemon.ClearAccountLimit(ctx, conn, id); return err })
}

func (m *Model) rotateAccountKey(key string, account daemon.Account) tea.Cmd {
	group, grouped := m.groupOf(account)
	if !grouped || !group.rotates() {
		return nil
	}
	order := make([]string, len(group.Accounts))
	for i, item := range group.Accounts {
		order[i] = item.ID
	}
	mode := group.Mode
	switch key {
	case "tab":
		mode = nextRotation(group.Mode)
	case "alt+up", "alt+down":
		at := slices.Index(order, account.ID)
		to := at - 1
		if key == "alt+down" {
			to = at + 1
		}
		if to < 0 || to >= len(order) {
			return nil
		}
		order[at], order[to] = order[to], order[at]
	}
	return m.saveRotation(group, order, mode)
}

// saveRotation shows a service's new order and mode at once and writes it
// to every profile of the service, then re-reads what the daemon holds.
func (m *Model) saveRotation(g serviceGroup, order []string, mode string) tea.Cmd {
	before := m.Profiles
	targets := daemon.RotationTargets(g.Extension, before)
	if len(targets) == 0 {
		m.Error = ""
		m.Status = "No account can run " + g.Label + " yet. Sign in again or add a setup under advanced."
		return nil
	}
	providers := maps.Clone(before.Providers)
	for _, name := range targets {
		s := providers[name]
		s.AccountIDs, s.Rotation, s.AccountID = slices.Clone(order), mode, nil
		providers[name] = s
	}
	m.Profiles.Providers = providers
	m.Error, m.Status = "", ""
	label, detail := rotationMode(mode)
	m.rotationNote = g.Label + ": " + label + ". " + detail
	m.listBusy = "saving the " + g.Label + " rotation…"
	m.buildChoosePicker()
	m.Step = StepSaving
	conn, extension := m.Conn, g.Extension
	return m.reloadCmd(func(ctx context.Context) error {
		_, err := daemon.SaveServiceRotation(ctx, conn, extension, before, order, mode)
		return err
	})
}

// chooseAccountsRow runs enter on a row of the accounts list.
func (m *Model) chooseAccountsRow(id string) tea.Cmd {
	m.Error = ""
	switch {
	case id == rowAdvanced:
		m.advanced = true
		m.Status = ""
		return m.backToChoose()
	case id == rowKeys:
		return m.chooseKeyProvider()
	case strings.HasPrefix(id, rowMCP):
		return func() tea.Msg { return OpenMCPMsg{} }
	case strings.HasPrefix(id, rowAgent):
		return m.editCredential(strings.TrimPrefix(id, rowAgent))
	case strings.HasPrefix(id, rowNewAgent), strings.HasPrefix(id, rowNewKey):
		if p, ok := customProviderByID(id[strings.IndexByte(id, ':')+1:]); ok {
			return m.startCustomProvider(p)
		}
	case strings.HasPrefix(id, rowAdd), strings.HasPrefix(id, rowMore), strings.HasPrefix(id, rowTool):
		provider := id[strings.IndexByte(id, ':')+1:]
		return m.signInInline(provider, "")
	case strings.HasPrefix(id, rowAccount):
		if a, ok := m.accountByID(strings.TrimPrefix(id, rowAccount)); ok {
			if needsSignIn(a, m.now()) {
				return m.signInInline(a.Provider, a.ID)
			}
			if m.destination == ToolSignIns && a.Source != "env" {
				return m.confirmRemoval(removal{Kind: "account", Provider: a.Provider, ID: a.ID, Label: a.Label})
			}
		}
	}
	return nil
}

// signInInline starts a sign-in that runs on the accounts list: the row
// waits in its section and the search line takes the code. accountID names
// the account it signs in again, or is empty for a new one.
func (m *Model) signInInline(provider, accountID string) tea.Cmd {
	login, ok := m.signInFor(provider)
	if !ok {
		label, _ := m.serviceName(provider)
		m.Error = label + " sign-in isn't available right now"
		return nil
	}
	m.inline, m.reSignIn = true, accountID
	m.Status = ""
	return m.startSignIn(login)
}

// endInline leaves an inline sign-in for the list, keeping the account it
// was about highlighted.
func (m *Model) endInline() tea.Cmd {
	if m.reSignIn != "" {
		m.focus = rowAccount + m.reSignIn
	} else if login, ok := m.signInFor(m.Provider); ok && login.Kind == "service" {
		m.focus = rowTool + m.Provider
	} else {
		m.focus = rowAdd + m.Provider
	}
	m.inline, m.reSignIn = false, ""
	return m.backToChoose()
}

// signedIn returns to the list after an inline sign-in brought an account
// back, highlighting it and saying where it went, and re-reads the list so
// the setups the daemon updated show.
func (m *Model) signedIn(account daemon.Account) tea.Cmd {
	again := m.reSignIn != ""
	m.inline, m.reSignIn = false, ""
	m.focus = rowAccount + account.ID
	m.Error = ""
	label, _ := m.serviceName(account.Provider)
	m.Status = "Signed in to " + label + " as " + account.Label + "."
	if g, ok := m.groupOf(account); ok && g.rotates() {
		place := slices.IndexFunc(g.Accounts, func(a daemon.Account) bool { return a.ID == account.ID }) + 1
		if again {
			m.Status = fmt.Sprintf("Signed in again as %s; it keeps its place as #%d.", account.Label, place)
		} else {
			m.Status = fmt.Sprintf("Signed in as %s. It joins %s as #%d.", account.Label, label, place)
		}
	}
	back := m.backToChoose()
	conn, ctx, gen := m.Conn, m.readCtx, m.Generation
	return tea.Batch(back, func() tea.Msg { return listSignIns(ctx, conn, gen) })
}

// chooseKeyProvider lists the providers an API key or endpoint can be set
// up for.
func (m *Model) chooseKeyProvider() tea.Cmd {
	items := make([]loginItem, 0, len(customProviders))
	for _, p := range customProviders {
		if p.Agent == nil {
			items = append(items, loginItem{ID: p.ID, Label: p.Label, Detail: p.Detail, facts: p.facts(), note: "enter names the setup, then asks for its endpoint and key"})
		}
	}
	m.Step = StepAddKey
	m.ChoosePicker = newLoginPick("API key or endpoint", items, "", m.Width, m.Height)
	return m.ChoosePicker.Init()
}

// firstRunRows are the first run's choices: the sign-in services the daemon
// offers, then everything else.
func (m *Model) firstRunRows() []loginItem {
	var rows []loginItem
	for _, service := range m.offeredModelServices() {
		rows = append(rows, loginItem{ID: rowMore + service.Extension, Label: service.Label, Detail: joinDetail(service.Plans, service.Blurb)})
	}
	albedo, _ := customProviderByID(albedoRow)
	rows = append(rows,
		loginItem{ID: rowNewKey + albedoRow, Label: albedo.Label, Detail: albedo.Detail},
		loginItem{ID: rowKeys, Label: "API key or endpoint", Detail: keyBlurb},
	)
	other, _ := customProviderByID(otherAgentRow)
	for _, p := range append(knownAgents(), other) {
		rows = append(rows, loginItem{ID: rowNewAgent + p.ID, Label: p.Label, Detail: p.Detail})
	}
	rows = append(rows, loginItem{ID: rowMCP, Label: "MCP servers", Detail: "tool servers every session can reach"})
	if m.destination == "" && (slices.ContainsFunc(m.SignIns, func(s daemon.SignIn) bool { return s.Kind == "service" }) || slices.ContainsFunc(m.Accounts, func(a daemon.Account) bool { return a.Kind == "service" })) {
		rows = append(rows, loginItem{ID: sectionTools, Label: sectionTools, Detail: "accounts used by extensions"})
	}
	return rows
}

// firstRunKey moves through and picks from the first run's choices.
func (m *Model) firstRunKey(msg tea.KeyPressMsg) tea.Cmd {
	rows := m.firstRunRows()
	m.firstCursor = min(m.firstCursor, len(rows)-1)
	switch msg.String() {
	case "up", "ctrl+p":
		m.firstCursor = max(0, m.firstCursor-1)
	case "down", "ctrl+n":
		m.firstCursor = min(len(rows)-1, m.firstCursor+1)
	case "enter":
		row := rows[m.firstCursor]
		if row.ID == sectionTools {
			m.firstRunTools = true
			m.destination = ToolSignIns
			return m.backToChoose()
		}
		return m.chooseAccountsRow(row.ID)
	case "esc", "ctrl+c":
		return func() tea.Msg { return CancelMsg{} }
	}
	return nil
}

// firstRunList keeps the active connection choice visible on short terminals.
func (m *Model) firstRunList(width, height int, pick *terminalui.RowPick) []string {
	width = max(1, width-1)
	lines := []string{"", "  " + chrome.DefaultStyles.Bold.Render("connect a provider"), ""}
	rows := m.firstRunRows()
	cursor := min(m.firstCursor, len(rows)-1)
	selected := len(lines) + cursor
	nameWidth := 0
	for _, row := range rows {
		nameWidth = max(nameWidth, ansi.StringWidth(row.Label))
	}
	nameWidth = min(nameWidth+2, max(1, width/2))
	for i, row := range rows {
		label := chrome.Cell(row.Label, nameWidth, false)
		detail := chrome.DefaultStyles.Muted.Render(ansi.Truncate(row.Detail, max(1, width-nameWidth-4), "…"))
		if i == cursor {
			line := chrome.SelectBar() + " " + chrome.PromptLead() + chrome.DefaultStyles.Bold.Render(label) + detail
			lines = append(lines, chrome.SelectedLine(line, width))
			continue
		}
		lines = append(lines, "    "+label+detail)
	}
	return widgets.Inset(widgets.DrawWindow(len(lines), func(i int) string {
		if i >= 3 {
			pick.Row(i-widgets.WindowStart(len(lines), selected, height), i-3, cursor)
		}
		return lines[i]
	}, selected, width, height))
}
