package daemon

import (
	"context"

	"albedo/cli/internal/daemon/protocol"
)

// Provider and account availability (albedo-suite): saved profiles and
// accounts switch off without being signed out or deleted.

// SignInOnly reports the extensions whose only credential is a stored sign-in
// account. SaveProvider clears any api key their profiles still carry: an
// omitted key is kept by the daemon, and a leftover one refuses every later
// turn while the refusal's instruction to sign in again cannot take effect.
func SignInOnly(extension string) bool { return extension == "zed" }

// SetProviderEnabled switches a saved profile on or off. A disabled profile
// keeps its settings and credentials but serves no turn until enabled again.
func SetProviderEnabled(ctx context.Context, conn *Connection, name string, enabled bool, etag string) error {
	profile := protocol.ProviderProfilePatch{Enabled: protocol.SetPatch(enabled)}
	_, err := patchSettings[protocol.ProviderSettingsChange](ctx, conn, "providers", etag,
		protocol.ProviderSettingsPatch{Profiles: protocol.SetPatch(map[string]*protocol.ProviderProfilePatch{name: &profile})})
	return err
}

// SetAccountEnabled switches one saved account on or off without signing it
// out; the daemon rejects environment accounts and tool sign-ins.
func SetAccountEnabled(ctx context.Context, conn *Connection, id string, enabled bool) (Account, error) {
	return requestAccount(ctx, conn, operation{Name: "toggle provider account", BuildRequest: protocol.NewPatchAccountRequest(id), Body: protocol.AccountPatch{Enabled: protocol.SetPatch(enabled)}, Policy: noRecovery})
}
