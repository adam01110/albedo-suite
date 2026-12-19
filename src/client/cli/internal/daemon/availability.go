package daemon

import (
	"context"
	"io"
	"net/http"

	"albedo/cli/internal/daemon/protocol"
	"albedo/cli/internal/platform/config"
)

// Provider and account availability (albedo-suite): saved profiles and
// accounts switch off without being signed out or deleted.

// SaveSignedInProvider saves the profile a browser sign-in produced and removes a
// saved api key the profile still carries: an omitted key is kept by the daemon,
// so a provider whose only credential is a stored sign-in account sends an
// explicit null. Without a clear, the leftover key refuses every later turn and
// the refusal's instruction to sign in again cannot take effect.
func SaveSignedInProvider(ctx context.Context, conn *Connection, name string, profile config.Settings, etag string, selectDefault bool) error {
	return saveProvider(ctx, conn, name, profile, etag, selectDefault, true)
}

// SetProviderEnabled switches a saved profile on or off. A disabled profile
// keeps its settings and credentials but serves no turn until enabled again.
func SetProviderEnabled(ctx context.Context, conn *Connection, name string, enabled bool, etag string) error {
	var change protocol.ProviderSettingsChange
	profile := protocol.ProviderProfilePatch{Enabled: protocol.SetPatch(enabled)}
	return patchSettingsGroup(ctx, conn, "providers", etag,
		protocol.ProviderSettingsPatch{Profiles: protocol.SetPatch(map[string]*protocol.ProviderProfilePatch{name: &profile})}, &change)
}

// SetAccountEnabled switches one saved account on or off without signing it
// out; the daemon rejects environment accounts and tool sign-ins.
func SetAccountEnabled(ctx context.Context, conn *Connection, id string, enabled bool) (Account, error) {
	var result Account
	err := executeMutation(ctx, conn, operation{Capability: "provider_auth", Name: "toggle provider account", BuildRequest: func(base string, body io.Reader) (*http.Request, error) {
		return protocol.NewPatchAccountRequestWithBody(base, id, "application/merge-patch+json", body)
	}, Body: protocol.AccountPatch{Enabled: protocol.SetPatch(enabled)}, Policy: noRecovery}, []int{200}, func(data []byte, _ int) error {
		var wire protocol.Account
		if err := decodeRequired(data, &wire); err != nil {
			return err
		}
		result = accountValue(wire)
		return nil
	})
	return result, err
}
