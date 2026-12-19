package accounts

import (
	"context"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/platform/config"
	"albedo/cli/internal/terminalclient/chrome"
	"albedo/cli/internal/tui/screens/screenstate"

	tea "charm.land/bubbletea/v2"
)

// Suite sign-in behaviour (albedo-suite): browser-only providers (Zed),
// provider availability, and the named OpenCode Go shortcut.

// browserOnly reports the extensions whose only credential is a stored sign-in
// account: their profiles never offer, keep, or describe an api key.
func browserOnly(extension string) bool { return extension == "zed" }

// signedInDraft is the profile a sign-in saves. A browser-only provider holds
// its credential in the daemon's store, so a key the profile still carries is
// dropped here instead of being saved again.
func signedInDraft(settings config.Settings, extension string) config.Settings {
	if browserOnly(extension) {
		settings.APIKey, settings.HasKey = "", false
	}
	return settings
}

type providerAvailabilityMsg struct {
	Result signInsLoadedMsg
	Name   string
}

func (m *Model) toggleProvider() tea.Cmd {
	name, ok := m.highlightedProfile()
	if !ok {
		return nil
	}
	enabled := !m.Profiles.Providers[name].IsEnabled()
	etag := m.Profiles.ETag
	m.Error = ""
	m.Step = StepSaving
	// The toggle supersedes any list read still in flight, whose answer would
	// put back the flag and validator from before it.
	m.Generation = screenstate.NextGeneration()
	reload := m.reloadCmd(func(ctx context.Context) error {
		return daemon.SetProviderEnabled(ctx, m.Conn, name, enabled, etag)
	})
	return func() tea.Msg {
		// reloadCmd always answers with signInsLoadedMsg.
		result, _ := reload().(signInsLoadedMsg)
		return providerAvailabilityMsg{Result: result, Name: name}
	}
}

// handleProviderAvailability shows the list a provider toggle re-read, with
// the toggled profile still under the cursor and the filter kept.
func (m *Model) handleProviderAvailability(msg providerAvailabilityMsg) (Model, tea.Cmd) {
	if msg.Result.Gen != m.Generation || m.closed {
		return *m, nil
	}
	old := m.ChoosePicker
	next, cmd := m.Update(msg.Result)
	next.ChoosePicker.InheritFilter(old.ListView, "use:"+msg.Name)
	focusLoginCredential(&next, "use:"+msg.Name)
	return next, cmd
}

// useNamedGoProvider makes a profile named opencode-go an OpenCode Go one.
func (m *Model) useNamedGoProvider(name string) {
	if name != "opencode-go" || m.Draft.Extension != "openai" {
		return
	}
	p, _ := customProviderByID("add-opencode-go")
	m.Draft = config.Settings{Extension: p.Extension, BaseURL: p.DefaultURL, Protocol: p.FixedProtocol}
}

// zedSignInFooter is an inline Zed sign-in's keys: the browser finishes it,
// and the identity the daemon verified is shown beside the confirmation keys.
func (m *Model) zedSignInFooter(render chrome.FooterRenderer, width int) string {
	if m.Error != "" {
		return render(width, m.hints(), chrome.DefaultStyles.Error.Render(m.Error), true)
	}
	if m.LoginState == "confirming" {
		return render(width, m.hints(), chrome.DefaultStyles.Warning.Render(m.Status), m.Status != "")
	}
	return render(width, m.hints(), chrome.DefaultStyles.Faint.Render(m.signInHint()), true)
}

// keyFact is what a profile's saved key is for: a browser-only provider's is
// a leftover it never sends.
func keyFact(extension string) string {
	if browserOnly(extension) {
		return "stored but unused; enter signs in"
	}
	return "saved"
}
