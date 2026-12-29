package accounts

import (
	"strings"
	"testing"
	"time"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/terminalclient/chrome"
)

// TestIconsDrawAccountMarks overrides every account mark and finds each
// override where it is drawn.
func TestIconsDrawAccountMarks(t *testing.T) {
	saved := chrome.Icon
	t.Cleanup(func() { chrome.UseIcons(saved) })
	icons := chrome.DefaultIcons
	icons.StatusReady, icons.StatusOff, icons.StatusFailed, icons.StatusLimited = "R", "O", "F", "L"
	chrome.UseIcons(icons)
	now := time.Now()
	limited := now.Add(time.Hour).Format(time.RFC3339)
	first := func(s ...string) string { return s[0] }
	for _, c := range []struct {
		name, got, want string
	}{
		{"ready account", first(accountState(daemon.Account{}, now)), "R"},
		{"disabled account", first(accountState(daemon.Account{Enabled: new(false)}, now)), "O"},
		{"signed-out account", first(accountState(daemon.Account{NeedsSignIn: true}, now)), "F"},
		{"expired key account", first(accountState(daemon.Account{ExpiresAt: new(now.Add(-time.Hour).Format(time.RFC3339))}, now)), "F"},
		{"limited account", first(accountState(daemon.Account{LimitedUntil: &limited}, now)), "L"},
		{"account lead", accountLead(daemon.Account{NeedsSignIn: true}, now), "F"},
		{"ready lead", accountLead(daemon.Account{}, now), "R"},
	} {
		if !strings.Contains(c.got, c.want) {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}
