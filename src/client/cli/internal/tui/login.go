package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"albedo/cli/internal/config"
	"albedo/cli/internal/daemon"

	"albedo/cli/internal/tui/chrome"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
)

type LoginStep int

const (
	StepChoose LoginStep = iota
	StepName
	StepBaseURL
	StepAPIKey
	StepProject
	StepLocation
	StepProtocol
	StepModels
	StepModel
	StepOAuth
	StepOAuthModels
	StepRemove
	StepSaving
	StepAccountProfile
	StepOAuthFlow
	StepOAuthFields
	StepProfileName
	StepRename
	StepCredential
	StepRotationPrompt
	// StepAdvanced lists the named setups (profiles) behind the accounts,
	// with today's edit, rename, pin and remove actions.
	StepAdvanced
	// StepAddKey lists the providers an API key or endpoint is set up for.
	StepAddKey
)

// signInPollInterval is how often the daemon is asked about a running sign-in.
const signInPollInterval = 300 * time.Millisecond

// removal names something /accounts can delete: an account in the daemon's
// credential store (signing it out), or a setup under advanced.
type removal struct {
	Kind     string // "provider" | "account"
	Provider string
	ID       string // provider name or daemon account id
	Label    string
}

type LoginModel struct {
	destination     settingsDestination
	toolOwner       string
	termsLogin      daemon.SignIn
	readCtx         context.Context
	cancelReads     context.CancelFunc
	Conn            *daemon.Connection
	openBrowser     func(url string)
	LoginValues     map[string]json.RawMessage
	SelectedAccount *daemon.Account
	CredentialTicks map[string]bool
	// terms warns before a sign-in in termsLogin starts.
	terms                        *termsBox
	Removing                     removal
	Profiles                     config.Profiles
	Hint                         string
	Name                         string
	Provider                     string // sign-in provider in flight, or just finished
	LoginETag                    string
	LoginState                   string
	LoginFlow, LoginInstructions string
	LoginID                      string // daemon id of the sign-in in flight
	SignInURL                    string
	Status                       string // daemon progress line while a sign-in runs
	CatalogNote                  string
	Error                        string
	RenameAccountID              string
	// reSignIn is the account an inline sign-in signs in again.
	reSignIn string
	// focus is the row the next rebuild of the accounts list highlights.
	focus string
	// listBusy is what the accounts list says while a change it made is
	// saved; rotationNote is what it says once that change is saved.
	listBusy, rotationNote string
	confirm                chrome.Confirm
	LoginFields            []daemon.FormField
	SignIns                []daemon.SignIn
	Accounts               []daemon.Account
	Catalog                []string
	TextInput              textinput.Model
	Draft                  config.Settings
	ChoosePicker           loginPick
	ProtocolPicker         loginPick
	ModelPicker            loginPick
	LoginFieldIndex        int
	Generation             int
	Width                  int
	Height                 int
	Step                   LoginStep
	firstCursor            int
	firstRunTools          bool
	// Editing changes the saved profile Name in place: it saves without
	// making Name the default and comes back to the list.
	Editing bool
	// loaded is set once the daemon's accounts were read.
	loaded bool
	// advanced shows the setups list instead of the accounts.
	advanced bool
	// inline is a sign-in started from the accounts list, which stays on
	// screen while it runs.
	inline bool
	closed bool
	// profilesStale is set once the daemon changed the profiles behind this
	// screen's copy: a model sign-in that completes joins its account to a
	// profile or creates the first one, and a refused save met a change made
	// elsewhere. The next save reads the version again; so does a reload.
	profilesStale bool
}

// NewLoginModel panics if conn is nil. A nil browser opener disables automatic
// browser launches.
func NewLoginModel(conn *daemon.Connection, nameHint string, openBrowser func(string)) LoginModel {
	if conn == nil {
		panic("tui.NewLoginModel requires a daemon connection")
	}
	profiles := config.Profiles{Providers: map[string]config.Settings{}}

	readCtx, cancelReads := context.WithCancel(context.Background())
	m := LoginModel{
		Generation:  nextPageGeneration(),
		readCtx:     readCtx,
		cancelReads: cancelReads,
		Conn:        conn,
		Step:        StepChoose,
		Profiles:    profiles,
		Hint:        strings.TrimSpace(nameHint),
		Draft:       config.Settings{Extension: "openai", BaseURL: "https://api.openai.com/v1", Protocol: "responses"},
		TextInput:   chrome.NewField(),
		openBrowser: openBrowser,
	}
	m.buildChoosePicker()
	return m
}

func (m *LoginModel) Init() tea.Cmd {
	conn, ctx, gen := m.Conn, m.readCtx, m.Generation
	return func() tea.Msg { return listSignIns(ctx, conn, gen) }
}

func (m *LoginModel) Update(msg tea.Msg) (LoginModel, tea.Cmd) {
	switch msg := msg.(type) {
	case providerAvailabilityMsg:
		if msg.Result.Gen != m.Generation || m.closed {
			return *m, nil
		}
		old := m.ChoosePicker
		next, cmd := m.Update(msg.Result)
		next.ChoosePicker.input = old.input
		next.ChoosePicker.refilter("use:" + msg.Name)
		focusLoginCredential(&next, "use:"+msg.Name)
		return next, cmd
	case signInsLoadedMsg:
		return m.handleSignInsLoaded(msg)
	case signInStartedMsg:
		return m.handleSignInStarted(msg)
	case signInPollMsg:
		return m.handleSignInPoll(msg)
	case signInStatusMsg:
		return m.handleSignInStatus(msg)
	case keyAccountSavedMsg:
		return m.handleKeyAccountSaved(msg)
	case loginModelsLoadedMsg:
		return m.handleModelsLoaded(msg)
	case providerSavedMsg:
		return m.handleProviderSaved(msg)
	case tea.KeyPressMsg:
		if next, cmd, handled := m.handleKeyPress(msg); handled {
			return next, cmd
		}
	case PickerSelectMsg:
		if next, cmd, handled := m.handlePickerSelect(msg); handled {
			return next, cmd
		}
	case PickerCancelMsg:
		if next, cmd, handled := m.handlePickerCancel(); handled {
			return next, cmd
		}
	}
	return m.handleFallback(msg)
}

func (m *LoginModel) handleSignInPoll(msg signInPollMsg) (LoginModel, tea.Cmd) {
	if msg.Gen != m.Generation || m.Step != StepOAuth || msg.ID != m.LoginID {
		if msg.ID == m.LoginID {
			return *m, nil
		}
		return *m, m.cancelSignInCmd(msg.ID)
	}
	return *m, m.pollSignInCmd(msg.ID, msg.Gen)
}

func (m *LoginModel) handleKeyAccountSaved(msg keyAccountSavedMsg) (LoginModel, tea.Cmd) {
	if msg.Gen != m.Generation || m.closed {
		return *m, nil
	}
	if msg.Err != nil {
		m.Step = StepAPIKey
		m.Error = msg.Err.Error()
		return *m, nil
	}
	m.Accounts = append(m.Accounts, msg.Account)
	return *m, m.addedCredential(msg.Account)
}

func (m *LoginModel) handleModelsLoaded(msg loginModelsLoadedMsg) (LoginModel, tea.Cmd) {
	if msg.Gen != m.Generation || (m.Step != StepModels && m.Step != StepOAuthModels) {
		return *m, nil
	}
	m.Catalog = msg.Models
	if m.Catalog == nil {
		m.Catalog = []string{}
	}
	m.CatalogNote = msg.Note
	m.buildModelPicker()
	return *m, m.ModelPicker.Init()
}

func (m *LoginModel) handleFallback(msg tea.Msg) (LoginModel, tea.Cmd) {
	// A picker step routes everything to its picker; the rest to the input.
	if m.Step == StepOAuthFields && m.LoginFieldIndex < len(m.LoginFields) {
		field := m.LoginFields[m.LoginFieldIndex]
		if field.Type == "choice" || field.Type == "boolean" {
			return *m, m.pickUpdate(msg)
		}
	}
	if m.routesToPicker() {
		return *m, m.pickUpdate(msg)
	}
	if m.Step == StepOAuth && !m.signInOver() && !m.acceptsSignInInput() {
		return *m, nil
	}
	if key, ok := msg.(tea.KeyPressMsg); ok && key.String() == "enter" {
		if next, cmd, handled := m.handleInputEnter(); handled {
			return next, cmd
		}
	}

	var cmd tea.Cmd
	m.TextInput, cmd = m.TextInput.Update(msg)
	return *m, cmd
}

func (m *LoginModel) handleSignInsLoaded(msg signInsLoadedMsg) (LoginModel, tea.Cmd) {
	if msg.Gen != m.Generation {
		return *m, nil
	}
	m.applySignInsLoaded(msg)
	if m.Step == StepSaving {
		return *m, m.finishSavingSignIns(msg.Err)
	}
	if msg.Err != nil && m.Error == "" {
		m.Error = msg.Err.Error()
	}
	if m.Step == StepChoose || m.Step == StepAdvanced || m.signingInline() {
		m.buildChoosePicker()
	}
	if m.Hint != "" {
		return *m, m.applyHint()
	}
	if m.Step != StepChoose && m.Step != StepAdvanced {
		return *m, nil
	}
	return *m, m.ChoosePicker.Init()
}

func (m *LoginModel) applySignInsLoaded(msg signInsLoadedMsg) {
	if msg.Loaded {
		if !m.loaded && m.focus == "" {
			// The rows before the first read are placeholders; the
			// cursor starts on the first account instead.
			m.ChoosePicker = loginPick{}
		}
		m.SignIns = msg.Listed.Logins
		m.Accounts = msg.Listed.Accounts
		m.loaded = true
	}
	if msg.Profiles != nil {
		m.Profiles = *msg.Profiles
		m.profilesStale = false
	}
}

func (m *LoginModel) finishSavingSignIns(err error) tea.Cmd {
	removed, note := m.Removing, m.rotationNote
	m.Removing, m.rotationNote = removal{}, ""
	m.Error, m.Status = "", ""
	switch {
	case err != nil:
		m.Error = err.Error()
	case removed.Kind == "account":
		m.Status = "Signed out " + removed.Label + "."
	case note != "":
		m.Status = note
	}
	return m.backToChoose()
}

func (m *LoginModel) handleSignInStarted(msg signInStartedMsg) (LoginModel, tea.Cmd) {
	if msg.Gen != m.Generation || m.Step != StepOAuth {
		// Stale start: cancel the sign-in this client no longer shows.
		if msg.ID == m.LoginID {
			return *m, nil
		}
		return *m, m.cancelSignInCmd(msg.ID)
	}
	m.LoginID = msg.ID
	m.LoginETag = msg.ETag
	if msg.Err != nil {
		m.Error = chrome.OperationError(msg.Err, "", "Sign-in may have started. Check your accounts before starting another.")
		if m.inline {
			m.buildChoosePicker()
		}
		if msg.ID == "" {
			return *m, nil
		}
		return *m, signInPollTickCmd(msg.ID, m.Generation)
	}
	m.SignInURL = msg.URL
	m.LoginState = "waiting"
	m.LoginInstructions = ""
	m.Status = ""
	if m.inline {
		m.buildChoosePicker()
	}

	cmds := []tea.Cmd{textinput.Blink}
	if msg.URL != "" {
		cmds = append(cmds, m.openBrowserCmd(msg.URL))
	}
	cmds = append(cmds, m.pollSignInCmd(msg.ID, m.Generation))
	return *m, tea.Batch(cmds...)
}

func (m *LoginModel) handleSignInStatus(msg signInStatusMsg) (LoginModel, tea.Cmd) {
	if !m.matchesActiveSignIn(msg.Gen, msg.ID) {
		// A stale result: cancel the sign-in this client no longer shows.
		if msg.ID == m.LoginID {
			return *m, nil
		}
		return *m, m.cancelSignInCmd(msg.ID)
	}
	if msg.Err != nil {
		return m.handleSignInStatusError(msg)
	}
	m.LoginETag = msg.ETag
	m.LoginInstructions = msg.Instructions
	if m.LoginState != msg.State {
		m.TextInput.SetValue("")
	}
	m.LoginState = msg.State
	var browser tea.Cmd
	if m.SignInURL == "" && msg.URL != "" {
		m.SignInURL = msg.URL
		browser = m.openBrowserCmd(msg.URL)
	}
	m.Status = msg.Message
	if m.inline {
		m.buildChoosePicker()
	}
	switch msg.State {
	case "complete":
		return m.completeSignIn(msg)
	case "failed", "cancelled", "expired":
		m.LoginID = ""
		m.Error = cmp.Or(msg.Message, "the sign-in "+msg.State)
		if m.inline {
			m.Status = ""
			return *m, m.endInline()
		}
		return *m, nil
	default:
		return *m, tea.Batch(browser, signInPollTickCmd(msg.ID, m.Generation))
	}
}

func (m *LoginModel) matchesActiveSignIn(gen int, id string) bool {
	return gen == m.Generation && m.Step == StepOAuth && id == m.LoginID
}

func (m *LoginModel) handleSignInStatusError(msg signInStatusMsg) (LoginModel, tea.Cmd) {
	m.Error = msg.Err.Error()
	if api, ok := errors.AsType[*daemon.APIError](msg.Err); ok && (api.StatusCode == http.StatusNotFound || api.StatusCode == http.StatusGone) {
		end := m.endSignIn()
		if m.inline {
			return *m, tea.Batch(end, m.endInline())
		}
		return *m, end
	}
	return *m, signInPollTickCmd(msg.ID, m.Generation)
}

func (m *LoginModel) completeSignIn(msg signInStatusMsg) (LoginModel, tea.Cmd) {
	m.LoginID = ""
	m.profilesStale = true
	for _, account := range msg.Accounts {
		if i := slices.IndexFunc(m.Accounts, func(a daemon.Account) bool { return a.ID == account.ID }); i >= 0 {
			m.Accounts[i] = account
		} else {
			m.Accounts = append(m.Accounts, account)
		}
	}
	if m.inline {
		if len(msg.Accounts) > 0 {
			return *m, m.signedIn(msg.Accounts[0])
		}
		m.Status = "Signed in."
		return *m, m.endInline()
	}
	if login, ok := m.signInFor(m.Provider); (ok && login.Kind == "service") || (len(msg.Accounts) > 0 && msg.Accounts[0].Kind == "service") {
		label := providerName(m.Provider, login.Label)
		m.Status = fmt.Sprintf("Signed in to %s!", label)
		m.Error = ""
		return *m, m.backToChoose()
	}
	if len(msg.Accounts) > 0 {
		return *m, m.addedCredential(msg.Accounts[0])
	}
	return *m, m.credentialChosen()
}

func (m *LoginModel) handleProviderSaved(msg providerSavedMsg) (LoginModel, tea.Cmd) {
	if msg.Gen != m.Generation || m.closed {
		return *m, nil
	}
	if msg.Err != nil {
		m.Error = msg.Err.Error()
		m.profilesStale = true
		if m.Name == msg.Name && m.Draft.Model != "" {
			m.Step = StepModel
			return *m, m.promptInput(m.Draft.Model, false)
		}
		return *m, m.backToChoose()
	}
	return *m, func() tea.Msg {
		return LoginDoneMsg{Gen: msg.Gen, Name: msg.Name, Settings: msg.Settings}
	}
}

func (m *LoginModel) handleKeyPress(msg tea.KeyPressMsg) (LoginModel, tea.Cmd, bool) {
	key := msg.String()
	if m.terms != nil {
		return *m, m.termsKey(msg), true
	}
	if m.Step == StepSaving && m.listBusy != "" {
		// The list waits for its change; only leaving is possible.
		if key != "esc" && key != "ctrl+c" {
			return *m, nil, true
		}
		return m.handleExitKey(key)
	}
	if next, cmd, handled := m.dispatchStepKey(msg, key); handled {
		return next, cmd, true
	}
	if isLoginExitKey(key) {
		return m.handleExitKey(key)
	}
	return *m, nil, false
}

func (m *LoginModel) dispatchStepKey(msg tea.KeyPressMsg, key string) (LoginModel, tea.Cmd, bool) {
	switch {
	case m.Step == StepChoose && m.accountsEmpty():
		return *m, m.firstRunKey(msg), true
	case m.Step == StepChoose:
		if took, cmd := m.accountsKey(msg); took {
			return *m, cmd, true
		}
		return *m, nil, false
	case m.signingInline():
		return m.handleInlineSignInKey(key)
	default:
		return m.handleStepKey(msg, key)
	}
}

func isLoginExitKey(key string) bool {
	return key == "esc" || key == "ctrl+c" || key == "ctrl+d"
}

func (m *LoginModel) handleStepKey(msg tea.KeyPressMsg, key string) (LoginModel, tea.Cmd, bool) {
	switch m.Step {
	case StepRotationPrompt:
		return m.handleRotationPromptKey(msg, key)
	case StepRemove:
		return *m, m.confirmKey(msg), true
	case StepCredential:
		if key == "space" {
			m.toggleCredentialTick()
			return *m, nil, true
		}
		if key == "enter" {
			return *m, m.saveCredentialSelection(), true
		}
	case StepAdvanced:
		switch key {
		case "ctrl+t":
			// Build the command first: it moves the screen to a new generation.
			cmd := m.toggleProvider()
			return *m, cmd, true
		case "ctrl+d", "ctrl+x", "ctrl+r", "ctrl+e":
			return m.handleAdvancedKey(key)
		}
	case StepRename, StepProfileName:
		if key == "esc" {
			// These questions start from the list, so esc goes back to it.
			m.Error = ""
			return *m, m.backToChoose(), true
		}
	case StepChoose, StepName, StepBaseURL, StepAPIKey, StepProject, StepLocation,
		StepProtocol, StepModels, StepModel, StepOAuth, StepOAuthModels, StepSaving,
		StepAccountProfile, StepOAuthFlow, StepOAuthFields, StepAddKey:
	}
	return *m, nil, false
}

func (m *LoginModel) handleInlineSignInKey(key string) (LoginModel, tea.Cmd, bool) {
	switch key {
	case "esc", "ctrl+c":
		cancel := m.endSignIn()
		m.Error, m.Status = "", "sign-in cancelled"
		return *m, tea.Batch(cancel, m.endInline()), true
	case "ctrl+o":
		if m.SignInURL != "" {
			return *m, m.openBrowserCmd(m.SignInURL), true
		}
		return *m, nil, true
	case "up", "down":
		return *m, nil, true
	}
	return *m, nil, false
}

func (m *LoginModel) handleRotationPromptKey(msg tea.KeyPressMsg, key string) (LoginModel, tea.Cmd, bool) {
	if key == "esc" || key == "ctrl+c" {
		return *m, m.rotationAnswer(false), true
	}
	if key == "enter" {
		item, _ := m.ChoosePicker.Highlighted()
		return *m, m.rotationAnswer(item.ID == "yes"), true
	}
	return *m, m.ChoosePicker.update(msg), true
}

func (m *LoginModel) handleAdvancedKey(key string) (LoginModel, tea.Cmd, bool) {
	if key == "ctrl+d" || key == "ctrl+x" {
		return *m, m.handleAdvancedRemoveKey(), true
	}
	if cmd, handled := m.handleAdvancedAccountKey(key); handled {
		return *m, cmd, true
	}
	return *m, m.handleAdvancedProfileKey(key), true
}

func (m *LoginModel) handleAdvancedRemoveKey() tea.Cmd {
	item, ok := m.ChoosePicker.Highlighted()
	if !ok {
		return nil
	}
	if account, accountOK := m.accountAt(item.ID); accountOK && account.Source == "env" {
		m.Status = "environment accounts are read-only and cannot be removed"
		return nil
	}
	if target, ok := m.removalFor(item.ID); ok {
		return m.confirmRemoval(target)
	}
	return nil
}

func (m *LoginModel) handleAdvancedAccountKey(key string) (tea.Cmd, bool) {
	item, ok := m.ChoosePicker.Highlighted()
	if !ok {
		return nil, false
	}
	account, accountOK := m.accountAt(item.ID)
	if !accountOK {
		return nil, false
	}
	if account.Source == "env" {
		m.Status = "environment accounts are read-only; rename it in the daemon environment"
		return nil, true
	}
	if key == "ctrl+r" {
		return m.askAccountRename(account), true
	}
	return nil, false
}

func (m *LoginModel) handleAdvancedProfileKey(key string) tea.Cmd {
	name, ok := m.highlightedProfile()
	if !ok {
		return nil
	}
	if key == "ctrl+r" {
		return m.askRename(name)
	}
	if m.editable(name) {
		return m.editCredential(name)
	}
	return nil
}

func (m *LoginModel) handleExitKey(key string) (LoginModel, tea.Cmd, bool) {
	pickerStep := m.routesToPicker()
	if key == "esc" && !pickerStep && m.Step != StepSaving {
		// A question goes back to the list it started from.
		cancel := m.endSignIn()
		m.LoginValues, m.LoginFields = nil, nil
		m.TextInput.SetValue("")
		m.Generation = nextPageGeneration()
		m.Error = ""
		m.inline, m.reSignIn = false, ""
		return *m, tea.Batch(cancel, m.backToChoose()), true
	}
	if !pickerStep || key == "ctrl+d" {
		cancel := m.Close()
		m.LoginValues = nil
		m.LoginFields = nil
		m.TextInput.SetValue("")
		m.Generation = nextPageGeneration()
		return *m, tea.Batch(cancel, func() tea.Msg { return LoginCancelMsg{} }), true
	}
	return *m, nil, false
}

func (m *LoginModel) handlePickerSelect(msg PickerSelectMsg) (LoginModel, tea.Cmd, bool) {
	switch m.Step {
	case StepOAuthFlow:
		m.LoginFlow = msg.ID
		return *m, m.nextLoginField(), true
	case StepOAuthFields:
		return *m, m.acceptLoginField(msg.ID), true
	case StepAccountProfile:
		cmd, handled := m.selectAccountProfile(msg.ID)
		return *m, cmd, handled
	case StepCredential:
		return *m, m.chooseCredentialRow(msg.ID), true
	case StepChoose:
		return *m, m.chooseAccountsRow(msg.ID), true
	case StepAddKey:
		if p, ok := customProviderByID(msg.ID); ok {
			return *m, m.startCustomProvider(p), true
		}
	case StepAdvanced:
		return m.handleAdvancedSelect(msg.ID)
	case StepProtocol:
		m.Draft.Protocol = msg.ID
		return *m, m.advanceToModels(), true
	case StepModels, StepOAuthModels:
		cmd, handled := m.selectModelOption(msg.ID)
		return *m, cmd, handled
	case StepName, StepBaseURL, StepAPIKey, StepProject, StepLocation, StepModel,
		StepOAuth, StepRemove, StepSaving, StepProfileName, StepRename, StepRotationPrompt:
	}
	return *m, nil, false
}

func (m *LoginModel) selectAccountProfile(id string) (tea.Cmd, bool) {
	if m.SelectedAccount == nil {
		return nil, false
	}
	if id == newProfileRow {
		return m.askProfileName(m.SelectedAccount.Provider), true
	}
	if name, ok := strings.CutPrefix(id, "profile:"); ok {
		m.Name = name
		m.Step = StepSaving
		return m.selectAccountCmd(*m.SelectedAccount), true
	}
	return nil, false
}

func (m *LoginModel) selectModelOption(id string) (tea.Cmd, bool) {
	if id == "manual" {
		m.Step = StepModel
		m.TextInput.Placeholder = ""
		return m.promptInput("", false), true
	}
	if modelName, ok := strings.CutPrefix(id, "model:"); ok {
		m.Draft.Model = modelName
		m.Step = StepSaving
		return m.saveProviderCmd(m.Name, m.Draft), true
	}
	return nil, false
}

func (m *LoginModel) handleAdvancedSelect(id string) (LoginModel, tea.Cmd, bool) {
	if p, ok := customProviderByID(id); ok {
		return *m, m.startCustomProvider(p), true
	}
	if provider, ok := strings.CutPrefix(id, "signin:"); ok {
		if login, ok := m.signInFor(provider); ok {
			if login.Kind == "service" {
				return *m, m.startSignIn(login), true
			}
			m.SelectedAccount = nil
			return *m, m.askProfileName(provider), true
		}
	}
	// Choosing an account selects it; d removes it.
	if account, ok := m.accountAt(id); ok {
		return *m, m.chooseAccount(account), true
	}
	if name, ok := strings.CutPrefix(id, "use:"); ok {
		if s, ok := m.Profiles.Providers[name]; ok {
			return *m, m.useProfile(name, s), true
		}
	}
	return *m, nil, false
}

func (m *LoginModel) handlePickerCancel() (LoginModel, tea.Cmd, bool) {
	switch m.Step {
	case StepOAuthFlow, StepOAuthFields, StepAccountProfile, StepCredential, StepAddKey:
		m.inline, m.reSignIn = false, ""
		return *m, m.backToChoose(), true
	case StepAdvanced:
		m.advanced = false
		m.focus = rowAdvanced
		return *m, m.backToChoose(), true
	case StepChoose, StepOAuthModels:
		if m.firstRunTools {
			m.firstRunTools = false
			m.destination = ""
			return *m, m.backToChoose(), true
		}
		return *m, func() tea.Msg { return LoginCancelMsg{} }, true
	case StepProtocol:
		m.Step = StepAPIKey
		return *m, m.promptInput("", true), true
	case StepModels:
		m.Generation = nextPageGeneration()
		if p, _ := m.custom(); p.Scoped {
			return *m, m.askLocation(), true
		}
		if m.isFixedProtocol() {
			m.Step = StepAPIKey
			return *m, m.promptInput(m.Draft.APIKey, true), true
		}
		m.Step = StepBaseURL
		return *m, m.promptInput(m.Draft.BaseURL, false), true
	case StepName, StepBaseURL, StepAPIKey, StepProject, StepLocation, StepModel,
		StepOAuth, StepRemove, StepSaving, StepProfileName, StepRename, StepRotationPrompt:
	}
	return *m, nil, false
}

func (m *LoginModel) routesToPicker() bool {
	switch m.Step {
	case StepChoose, StepAdvanced, StepAddKey, StepAccountProfile, StepCredential,
		StepOAuthFlow, StepProtocol, StepModels, StepOAuthModels:
		return true
	case StepName, StepBaseURL, StepAPIKey, StepProject, StepLocation, StepModel,
		StepOAuth, StepRemove, StepSaving, StepOAuthFields, StepProfileName,
		StepRename, StepRotationPrompt:
		return false
	}
	return false
}

func (m *LoginModel) handleInputEnter() (LoginModel, tea.Cmd, bool) {
	switch m.Step {
	case StepName:
		next, cmd := m.submitName()
		return next, cmd, true
	case StepProfileName:
		next, cmd := m.acceptProfileName()
		return next, cmd, true
	case StepRename:
		next, cmd := m.acceptRename()
		return next, cmd, true
	case StepBaseURL:
		next, cmd := m.submitBaseURL()
		return next, cmd, true
	case StepAPIKey:
		next, cmd := m.submitAPIKey()
		return next, cmd, true
	case StepProject:
		m.TextInput.SetCursor(0)
		m.Draft.Project = optionalText(strings.TrimSpace(m.TextInput.Value()))
		m.Error = ""
		return *m, m.askLocation(), true
	case StepLocation:
		m.TextInput.SetCursor(0)
		m.Draft.Location = optionalText(strings.TrimSpace(m.TextInput.Value()))
		m.Error = ""
		return *m, m.advanceToModels(), true
	case StepOAuthFields:
		return *m, m.acceptLoginField(m.TextInput.Value()), true
	case StepOAuth:
		cmd, handled := m.submitOAuthInput()
		return *m, cmd, handled
	case StepModel:
		next, cmd := m.submitModelID()
		return next, cmd, true
	case StepChoose, StepProtocol, StepModels, StepOAuthModels, StepRemove, StepSaving,
		StepAccountProfile, StepOAuthFlow, StepCredential, StepRotationPrompt,
		StepAdvanced, StepAddKey:
	}
	return *m, nil, false
}

func (m *LoginModel) submitOAuthInput() (tea.Cmd, bool) {
	if login, ok := m.signInFor(m.Provider); ok && m.signInOver() {
		return m.startSignIn(login), true
	}
	val := strings.TrimSpace(m.TextInput.Value())
	if m.LoginState == "confirming" && val != "confirm" {
		_, cmd := m.fail("Type confirm to save the displayed account, or press Esc to cancel.")
		return cmd, true
	}
	if val == "" || m.LoginID == "" {
		return nil, false
	}
	m.Status = "signing in…"
	if m.LoginState == "confirming" {
		m.Status = "saving confirmed account…"
	}
	m.Error = ""
	m.Generation = nextPageGeneration()
	m.TextInput.SetValue("")
	return m.inputSignInCmd(m.LoginID, val, m.Generation), true
}

func (m *LoginModel) submitModelID() (LoginModel, tea.Cmd) {
	m.TextInput.SetCursor(0)
	val := strings.TrimSpace(m.TextInput.Value())
	if err := validateModelID(val); err != nil {
		return m.fail(err.Error())
	}
	m.Draft.Model = val
	m.Error = ""
	m.Step = StepSaving
	return *m, m.saveProviderCmd(m.Name, m.Draft)
}

func (m *LoginModel) submitName() (LoginModel, tea.Cmd) {
	m.TextInput.SetCursor(0)
	name, err := config.ValidateProviderName(strings.TrimSpace(m.TextInput.Value()))
	if err != nil {
		return m.fail(err.Error())
	}
	m.Name = name
	m.Error = ""

	// A name that is a sign-in provider — or a saved profile for one —
	// signs in instead of asking for an api key, unless the profile
	// keeps a key or this is that extension's api-key flow. A
	// browser-only provider always signs in, key or no key.
	flow := m.Draft.Extension
	extension := name
	saved, known := m.Profiles.Providers[name]
	if known {
		extension = saved.Extension
		m.Draft = saved
	} else {
		m.useNamedGoProvider(name)
	}
	if login, ok := m.signInFor(extension); ok && (browserOnly(extension) || !hasKey(m.Draft)) && extension != flow {
		if !known {
			m.Draft = signInDraft(extension)
		}
		return *m, m.startSignIn(login)
	}
	return *m, m.askEndpoint()
}

func (m *LoginModel) submitBaseURL() (LoginModel, tea.Cmd) {
	m.TextInput.SetCursor(0)
	val := cmp.Or(strings.TrimSpace(m.TextInput.Value()), m.Draft.BaseURL)
	endpoint := ""
	if val != "" || m.keyAccounts() || !m.optionalKey() {
		var err error
		if endpoint, err = config.ValidateEndpoint(val); err != nil {
			return m.fail(err.Error())
		}
	}
	if endpoint != m.Draft.BaseURL {
		m.Draft.APIKey, m.Draft.HasKey = "", false
	}
	m.Draft.BaseURL = endpoint
	m.Error = ""
	if m.keyAccounts() && !m.Editing {
		m.Provider = m.Draft.Extension
		m.CredentialTicks = nil
		return *m, m.chooseCredential()
	}
	return *m, m.askAPIKey()
}

func (m *LoginModel) submitAPIKey() (LoginModel, tea.Cmd) {
	m.TextInput.SetCursor(0)
	switch val := cmp.Or(m.TextInput.Value(), m.Draft.APIKey); {
	case val == "" && m.Draft.HasKey && !m.keyAccounts():
		// Blank keeps the key the daemon holds.
	case val == "" && m.optionalKey():
	case val == "" || strings.ContainsFunc(val, func(r rune) bool { return r <= 0x20 || r == 0x7f }):
		return m.fail("Enter an API key without spaces or control characters.")
	default:
		if m.keyAccounts() {
			m.TextInput.SetValue("")
			m.Step = StepSaving
			conn, provider, endpoint, label, gen := m.Conn, m.Draft.Extension, m.Draft.BaseURL, m.Name, m.Generation
			return *m, func() tea.Msg {
				account, err := daemon.PutKeyAccount(context.Background(), conn, provider, endpoint, val, label)
				return keyAccountSavedMsg{Gen: gen, Account: account, Err: err}
			}
		}
		m.Draft.APIKey = val
	}
	m.Error = ""
	if m.isFixedProtocol() {
		return *m, m.advanceToModels()
	}
	m.Step = StepProtocol
	m.buildProtocolPicker()
	return *m, m.ProtocolPicker.Init()
}

type keyAccountSavedMsg struct {
	Err     error
	Account daemon.Account
	Gen     int
}
