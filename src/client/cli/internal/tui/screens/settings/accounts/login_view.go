package accounts

import (
	"cmp"
	"slices"
	"strings"

	"albedo/cli/internal/terminalclient/widgets"

	"albedo/cli/internal/platform/config"
	"albedo/cli/internal/terminalui"

	"albedo/cli/internal/terminalclient/chrome"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func (m *Model) openBrowserCmd(urlStr string) tea.Cmd {
	open := m.openBrowser
	return func() tea.Msg {
		if open != nil {
			open(urlStr)
		}
		return nil
	}
}

// inputWidth leaves the frame's margin and the field's label their room.
func (m *Model) inputWidth() int {
	return max(8, m.Width-10-ansi.StringWidth(m.fieldLabel()))
}

func (m *Model) acceptsSignInInput() bool {
	login, ok := m.signInFor(m.Provider)
	return !ok || m.LoginState == "confirming" || slices.Contains(login.Flows, "manual")
}

// Device grants supply the code in their instructions and complete in the browser.
func (m *Model) deviceInstructions(width int) []string {
	if m.SignInURL == "" {
		return widgets.PaneNote(cmp.Or(m.LoginInstructions, m.Status, "waiting for the sign-in page…"), width)
	}
	// The address goes below as a link, so a long one cannot push the code
	// the instructions ask for out of a short pane.
	note := strings.Replace(m.LoginInstructions, m.SignInURL, "the page below", 1)
	return append(widgets.PaneNote(note, width), chrome.LinkRows(m.SignInURL, width)...)
}

// signInOver reports a sign-in that failed, was cancelled or expired, so the
// step has nothing left to wait for.
func (m *Model) signInOver() bool {
	return m.Step == StepOAuth && m.LoginID == "" && m.Error != ""
}

// submitHint says what enter sends: a code only in a manual sign-in.
func (m *Model) submitHint() chrome.Hint {
	if m.LoginFlow == "manual" {
		return chrome.Hint{Key: "enter", Does: "submit code"}
	}
	return chrome.Hint{Key: "enter", Does: "submit URL"}
}

// fieldLabel is what the text input is asked for. Only a manual sign-in takes
// a code alone; a browser one takes the callback URL, which carries its state.
func (m *Model) fieldLabel() string {
	if m.Step == StepOAuth {
		if m.LoginState == "confirming" {
			return "account confirmation (type confirm)"
		}
		if m.LoginFlow == "manual" {
			return "code or callback URL"
		}
		return "callback URL"
	}
	label, _ := m.question()
	return label
}

// promptInput re-arms the text input for the next question and reports the
// blink command that shows its cursor. The placeholder is left as the
// previous step left it.
func (m *Model) promptInput(value string, secret bool) tea.Cmd {
	m.TextInput.SetWidth(m.inputWidth())
	return chrome.AskField(&m.TextInput, value, secret)
}

// fail shows an error on the current step and keeps waiting for input.
func (m *Model) fail(err string) (Model, tea.Cmd) {
	m.Error = err
	return *m, nil
}

func (m *Model) SetSize(width, height int) {
	m.Width, m.Height = width, height
	m.TextInput.SetWidth(m.inputWidth())
	m.TextInput.SetValue(m.TextInput.Value())
	for _, p := range []*loginPick{&m.ChoosePicker, &m.ProtocolPicker, &m.ModelPicker} {
		p.SetListSize(width, height)
	}
}

// Overlay places the sign-in warning over the account screen.
func (m *Model) Overlay(screen string) string {
	if m.terms != nil {
		width, height := cmp.Or(m.Width, 80), cmp.Or(m.Height, 24)
		return widgets.Overlay(screen, m.terms.View(width, height), width, height)
	}
	return screen
}

// Page shows the current choice or question and keeps errors and progress in the footer.
func (m *Model) Page() terminalui.Page {
	return m.PageWithFooter(chrome.FooterLine)
}

func (m *Model) PageWithFooter(render chrome.FooterRenderer) terminalui.Page {
	width := cmp.Or(m.Width, 80)
	title := chrome.Brand("albedo") + " " + chrome.DefaultStyles.Muted.Render(m.pagePath())
	if m.advanced {
		title += chrome.DefaultStyles.Faint.Render(" › ") + chrome.DefaultStyles.Muted.Render("advanced")
	}
	right := m.pageMeta()
	footer := m.footer(render, width)
	if m.Step == StepChoose && m.accountsEmpty() {
		pick := &terminalui.RowPick{}
		return terminalui.Page{Pick: pick, Title: title, Meta: right, List: func(w, h int) []string { return m.firstRunList(w, h, pick) }, Footer: footer}
	}
	if m.signingInline() {
		return m.inlineSignInFrame(title, right, footer)
	}
	if m.Step == StepSaving && m.listBusy != "" {
		return m.accountsFrame(title, right, footer)
	}
	// A removal question keeps the list it asks about on screen, the way every
	// other confirm does.
	if m.listing() || (m.Step == StepRemove || m.Step == StepRotationPrompt) {
		if !m.advanced && (m.Step == StepChoose || m.Step == StepRemove) {
			return m.accountsFrame(title, right, footer)
		}
		p := m.pickerFor()
		return p.ListFrame(title, right, footer, cmp.Or(p.empty, "nothing to choose"))
	}
	if m.Step == StepAgent {
		pick := &terminalui.RowPick{}
		return terminalui.Page{Pick: pick, Title: title, Meta: right, List: func(w, h int) []string { return m.agentList(w, h, pick) }, Footer: footer}
	}
	return terminalui.Page{
		Title:  title,
		Meta:   right,
		Filter: m.filterLine(),
		List:   m.bodyList,
		Footer: footer,
	}
}

func (m *Model) pagePath() string {
	path := "/accounts"
	if m.destination != "" {
		path = "/settings › " + string(m.destination)
	}
	if m.toolOwner != "" {
		label, _ := m.serviceName(m.toolOwner)
		path = "/settings › " + label + " › account"
	}
	if m.firstRunTools {
		path = "/accounts › tool sign-ins"
	}
	return path
}

func (m *Model) pageMeta() string {
	right := m.Name
	onList := m.Step == StepChoose || m.Step == StepAdvanced || m.Step == StepAddKey || m.Step == StepRemove || m.Step == StepRotationPrompt || m.signingInline() || (m.Step == StepSaving && m.listBusy != "")
	if onList {
		right = chrome.HomePath(config.HomeDir())
	}
	if m.Step == StepChoose && m.accountsEmpty() {
		right = "no accounts yet"
	}
	if right != "" {
		return chrome.DefaultStyles.Faint.Render(right)
	}
	return ""
}

func (m *Model) inlineSignInFrame(title, right, footer string) terminalui.Page {
	f := m.accountsFrame(title, right, footer)
	switch {
	case !m.signInOver() && !m.acceptsSignInInput():
		f.Filter = ""
		// Short terminals have no detail pane. Use the whole body for the device code.
		if m.Height < 16 {
			f.List = func(w, _ int) []string { return widgets.Inset(m.deviceInstructions(max(1, w-1))) }
			f.Detail = nil
		}
	case !m.signInOver():
		f.Filter = chrome.PromptLead() + chrome.DefaultStyles.Muted.Render(m.fieldLabel()+"  ") + m.TextInput.View()
	default:
		f.Filter = chrome.PromptLead() + chrome.DefaultStyles.Faint.Render("the sign-in did not finish")
	}
	return f
}

// accountsFrame is the accounts list in the frame, with a pane wide enough
// for an account's facts on one row each.
func (m *Model) accountsFrame(title, right, footer string) terminalui.Page {
	f := m.ChoosePicker.ListFrame(title, right, footer, m.ChoosePicker.empty)
	f.DetailWidth = func(width int) int { return min(max(width*38/100, 36), 48) }
	return f
}

// filterLine is the question's input line; a step that is only waiting on the
// daemon takes no input and shows none.
func (m *Model) filterLine() string {
	if m.Step == StepSaving || m.signInOver() || m.Step == StepOAuth && !m.acceptsSignInInput() {
		return ""
	}
	return chrome.PromptLead() + chrome.DefaultStyles.Muted.Render(m.fieldLabel()+"  ") + m.TextInput.View()
}

// bodyList is the body in the list's place, on the frame's gutter.
func (m *Model) bodyList(width, _ int) []string {
	return widgets.Inset(m.body(max(1, width-1)))
}

// body is the text above a question: what it asks, what it takes, and what
// a sign-in or save is doing.
func (m *Model) body(width int) []string {
	switch m.Step {
	case StepSaving:
		state := "saving provider…"
		switch {
		case m.Removing.Kind != "":
			state = "removing " + m.Removing.Kind + "…"
		case m.Editing:
			state = "saving " + m.Name + "…"
		}
		return []string{chrome.DefaultStyles.Faint.Render(state)}
	case StepOAuth:
		if m.signInOver() {
			return []string{chrome.DefaultStyles.Muted.Render("The sign-in did not finish.")}
		}
		if !m.acceptsSignInInput() {
			return m.deviceInstructions(width)
		}
		lines := []string{chrome.DefaultStyles.Muted.Render(cmp.Or(m.Status, "starting sign-in…"))}
		if m.LoginInstructions != "" {
			lines = append(lines, widgets.PaneNote(m.LoginInstructions, width)...)
		}
		if m.SignInURL != "" {
			lines = append(lines, "")
			lines = append(lines, chrome.LinkRows(m.SignInURL, width)...)
		}
		lines = append(lines, "")
		return append(lines, widgets.PaneNote(m.signInHint(), width)...)
	case StepModels, StepOAuthModels:
		if m.Step == StepModels && m.Draft.Agent != nil {
			return m.agentAskingRows(width)
		}
		return []string{chrome.DefaultStyles.Faint.Render("loading models…")}
	case StepChoose, StepName, StepBaseURL, StepAPIKey, StepProject, StepLocation,
		StepProtocol, StepModel, StepRemove, StepAccountProfile, StepOAuthFlow,
		StepOAuthFields, StepProfileName, StepRename, StepCredential,
		StepRotationPrompt, StepAdvanced, StepAddKey, StepAgent:
	}
	_, notes := m.question()
	var lines []string
	for _, note := range notes {
		lines = append(lines, widgets.PaneNote(note, width)...)
	}
	return lines
}

// question is the label a text step asks for, and what it says beside it.
func (m *Model) question() (string, []string) {
	switch m.Step {
	case StepProfileName:
		return m.profileNameQuestion()
	case StepRename:
		return m.renameQuestion()
	case StepName:
		return m.providerNameQuestion()
	case StepBaseURL:
		if m.optionalKey() {
			return "API base URL", []string{"blank uses your daemon's environment"}
		}
		return "API base URL", nil
	case StepAPIKey:
		if m.Draft.Extension == "anthropic-api" {
			return "bearer token", nil
		}
		return "API key", nil
	case StepProject:
		return "Google Cloud project ID", nil
	case StepLocation:
		return "Vertex location", nil
	case StepModel:
		if m.Draft.Agent != nil {
			return "model ID", []string{"the model the profile starts on; /model lists the agent's own models once it has run a turn"}
		}
		return "model ID", nil
	case StepOAuthFields:
		return m.oauthFieldQuestion()
	case StepChoose, StepProtocol, StepModels, StepOAuth, StepOAuthModels, StepRemove,
		StepSaving, StepAccountProfile, StepOAuthFlow, StepCredential,
		StepRotationPrompt, StepAdvanced, StepAddKey, StepAgent:
		return "", nil
	}
	return "", nil
}

func (m *Model) profileNameQuestion() (string, []string) {
	notes := []string{"a name for this " + m.Provider + " profile; blank takes " + m.TextInput.Placeholder}
	if m.SelectedAccount != nil {
		notes = append(notes, "it signs in as "+m.SelectedAccount.Label)
	}
	return "profile name", append(notes, "naming a "+m.Provider+" profile you have updates it")
}

func (m *Model) renameQuestion() (string, []string) {
	if m.RenameAccountID != "" {
		return "new label", []string{"changes only the label of " + m.Name}
	}
	return "new name", []string{"renames " + m.Name + "; the default and the sessions using it follow"}
}

func (m *Model) providerNameQuestion() (string, []string) {
	notes := []string{"a name for this provider profile"}
	if names := m.signInNames(); len(names) > 0 {
		notes = append(notes, "or name "+orList(names)+" to sign in instead of using an api key")
	}
	return "provider name", notes
}

func (m *Model) oauthFieldQuestion() (string, []string) {
	if m.LoginFieldIndex < len(m.LoginFields) {
		field := m.LoginFields[m.LoginFieldIndex]
		return field.Label, []string{field.Description}
	}
	return "", nil
}

// hints are the keys for the step, most important first.
func (m *Model) hints() []chrome.Hint {
	switch {
	case m.Step == StepSaving:
		return nil
	case (m.Step == StepModels || m.Step == StepOAuthModels) && !m.listing():
		return []chrome.Hint{{Key: "esc", Does: "back"}}
	case m.Step == StepCredential:
		return []chrome.Hint{{Key: "space", Does: "toggle"}, {Key: "enter", Does: m.enterVerb()}, {Key: chrome.VerticalKeys, Does: "select"}, {Key: "esc", Does: "back"}}
	case m.listing():
		return m.listingHints()
	default:
		return m.textStepHints()
	}
}

func (m *Model) listingHints() []chrome.Hint {
	hints := []chrome.Hint{{Key: chrome.VerticalKeys, Does: "select"}}
	if verb := m.enterVerb(); verb != "" {
		hints = append(hints, chrome.Hint{Key: "enter", Does: verb})
	}
	if item, ok := m.ChoosePicker.Highlighted(); ok && m.Step == StepAdvanced {
		hints = append(hints, m.advancedItemHints(item)...)
	}
	return append(hints, chrome.Hint{Key: "esc", Does: "back"})
}

func (m *Model) advancedItemHints(item loginItem) []chrome.Hint {
	var hints []chrome.Hint
	if name, ok := m.highlightedProfile(); ok {
		if m.editable(name) {
			hints = append(hints, chrome.Hint{Key: "ctrl+e", Does: "edit"})
		}
		verb := "disable"
		if !m.Profiles.Providers[name].IsEnabled() {
			verb = "enable"
		}
		hints = append(hints, chrome.Hint{Key: "ctrl+t", Does: verb})
		hints = append(hints, chrome.Hint{Key: "ctrl+r", Does: "rename"})
	}
	account, isAccount := m.accountAt(item.ID)
	external := isAccount && account.Source == "env"
	if isAccount && !external {
		hints = append(hints, chrome.Hint{Key: "ctrl+r", Does: "rename"})
	}
	if _, removable := m.removalFor(item.ID); removable && !external {
		verb := "remove"
		if isAccount {
			verb = "sign out"
		}
		hints = append(hints, chrome.Hint{Key: "ctrl+d", Does: verb})
	}
	return hints
}

func (m *Model) textStepHints() []chrome.Hint {
	switch {
	case m.signInOver():
		return []chrome.Hint{{Key: "enter", Does: "try again"}, {Key: "esc", Does: "cancel"}}
	case m.Step == StepOAuth && m.LoginState == "confirming":
		return []chrome.Hint{{Key: "enter", Does: "confirm account"}, {Key: "esc", Does: "cancel without saving"}}
	case m.Step == StepOAuth:
		if !m.acceptsSignInInput() {
			return []chrome.Hint{{Key: "esc", Does: "cancel"}}
		}
		return []chrome.Hint{m.submitHint(), {Key: "esc", Does: "cancel"}}
	case m.Step == StepAPIKey && m.Draft.APIKey != "":
		return []chrome.Hint{{Key: "enter", Does: "keep key"}, {Key: "esc", Does: "cancel"}}
	case m.Step == StepRename:
		return []chrome.Hint{{Key: "enter", Does: "rename"}, {Key: "esc", Does: "back"}}
	case m.Step == StepProfileName:
		return []chrome.Hint{{Key: "enter", Does: "continue"}, {Key: "esc", Does: "back"}}
	}
	return []chrome.Hint{{Key: "enter", Does: "continue"}, {Key: "esc", Does: "cancel"}}
}

// enterVerb says what enter does on the list the step shows, naming the
// highlighted row's own action where the rows differ.
func (m *Model) enterVerb() string {
	item, highlighted := m.pickerFor().Highlighted()
	if highlighted {
		if verb, known := m.rowVerb(item); known {
			return verb
		}
	}
	switch m.Step {
	case StepAccountProfile:
		if highlighted && item.ID == newProfileRow {
			return "create"
		}
		return "use"
	case StepCredential:
		return m.credentialEnterVerb(item, highlighted)
	case StepOAuthFlow:
		return "sign in"
	case StepModels, StepOAuthModels:
		return "use model"
	case StepChoose, StepName, StepBaseURL, StepAPIKey, StepProject, StepLocation,
		StepProtocol, StepModel, StepOAuth, StepRemove, StepSaving,
		StepOAuthFields, StepProfileName, StepRename, StepRotationPrompt,
		StepAdvanced, StepAddKey, StepAgent:
		return "choose"
	}
	return "choose"
}

func (m *Model) credentialEnterVerb(item loginItem, highlighted bool) string {
	if highlighted && item.ID == anotherAccount {
		if m.keyAccounts() {
			return "add key"
		}
		return "sign in"
	}
	if len(m.tickedCredentials()) >= 2 {
		return "save rotation"
	}
	return "pin"
}

// rowVerb is what enter does with one row of the accounts picker, and whether
// the row's kind decides it. A service account is ready as it stands, so its
// row has no action to name.
func (m *Model) rowVerb(item loginItem) (string, bool) {
	switch {
	case strings.HasPrefix(item.ID, "use:"):
		if !m.Profiles.Providers[strings.TrimPrefix(item.ID, "use:")].IsEnabled() {
			// The row's kind decides: a disabled profile has no enter action.
			return "", true
		}
		return "use", true
	case strings.HasPrefix(item.ID, "signin:"):
		if login, ok := m.signInFor(strings.TrimPrefix(item.ID, "signin:")); ok && login.Kind == "service" {
			return "sign in", true
		}
		return "set up", true
	case strings.HasPrefix(item.ID, "account:"):
		if account, ok := m.accountAt(item.ID); ok && account.Kind == "service" {
			return "", true
		}
		return "use", true
	}
	if _, ok := customProviderByID(item.ID); ok {
		return "set up", true
	}
	return "", false
}

// signInNames lists the providers a name at the first step can sign in with.
func (m *Model) signInNames() []string {
	names := make([]string, 0, len(m.SignIns))
	for _, login := range m.SignIns {
		names = append(names, login.ID)
	}
	return names
}

// orList joins names the way a sentence does: "a", "a or b", "a, b or c".
func orList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

// signInHint says how the sign-in in flight finishes.
func (m *Model) signInHint() string {
	if m.Provider == "zed" {
		if m.LoginState == "confirming" {
			return "Save only if the verified account above is yours. Esc cancels without saving."
		}
		return "Complete sign-in in the browser; account confirmation follows here."
	}
	if m.LoginFlow == "manual" {
		return "paste the callback URL or code from the provider's page"
	}
	return "browser sign-in finishes on its own; paste the whole callback URL if it stalls"
}

// footer is the keys, with an error or the catalog's note beside them.
func (m *Model) footer(render chrome.FooterRenderer, width int) string {
	if m.signingInline() && m.Provider == "zed" && !m.signInOver() {
		return m.zedSignInFooter(render, width)
	}
	if m.usesAccountsFooter() {
		return m.accountsFooter(render, width)
	}
	if m.Step == StepRemove && m.Removing.Kind == "account" {
		return m.signOutFooter(render, width)
	}
	if m.Step == StepRotationPrompt {
		return render(width, []chrome.Hint{{Key: chrome.VerticalKeys, Does: "choose"}, {Key: "enter", Does: "continue"}, {Key: "esc", Does: "no"}}, chrome.DefaultStyles.Warning.Render(m.confirm.Prompt), true)
	}
	if m.Step == StepRemove {
		return m.confirm.RenderFooter(render, width, m.Error)
	}
	if m.Step == StepAgent {
		return m.agentFooter(render, width)
	}
	if m.Error != "" {
		return render(width, m.hints(), chrome.DefaultStyles.Error.Render(m.Error), true)
	}
	status, urgent := m.footerStatus()
	return render(width, m.hints(), status, urgent)
}

func (m *Model) usesAccountsFooter() bool {
	if m.advanced {
		return false
	}
	return m.Step == StepChoose || m.signingInline() || (m.Step == StepSaving && m.listBusy != "") || (m.Step == StepRemove && m.Removing.Kind == "account")
}

func (m *Model) footerStatus() (string, bool) {
	if m.CatalogNote != "" && (m.Step == StepModels || m.Step == StepOAuthModels) {
		return chrome.DefaultStyles.Faint.Render(m.CatalogNote), false
	}
	if m.Status != "" && (m.Step == StepChoose || m.Step == StepAdvanced) {
		return chrome.DefaultStyles.Faint.Render(m.Status), true
	}
	return "", false
}

func (m *Model) Keys(width int, render chrome.FooterRenderer) string {
	if m.confirm.Asking() {
		return render(width, m.confirm.Hints(""), "", false)
	}

	if m.terms != nil {
		return render(width, m.terms.Hints(), "", false)
	}
	return m.footer(render, width)
}

func (m *Model) TermsOpen() bool { return m.terms != nil }

func (m *Model) TermsDialog(width, height int) ([]string, []chrome.Hint) {
	if m.terms == nil {
		return nil, nil
	}
	return m.terms.View(width, height), m.terms.Hints()
}
