package accounts

import (
	"context"

	"albedo/cli/internal/daemon"
	"albedo/cli/internal/tui/screens/screenstate"

	tea "charm.land/bubbletea/v2"
)

// Account availability (albedo-suite): ctrl+t switches a saved account off
// and on without signing it out.

// toggleable reports a saved model or key account the user can switch off
// and on; environment accounts and tool sign-ins have no switch.
func toggleable(a daemon.Account) bool {
	return a.Source != "env" && a.Kind != "service"
}

// disabled reports a saved account the user switched off: it stays signed in,
// but no rotation or pin uses it until it is enabled again.
func disabled(a daemon.Account) bool { return a.Enabled != nil && !*a.Enabled }

// toggleVerb is what ctrl+t does to an account.
func toggleVerb(a daemon.Account) string {
	if disabled(a) {
		return "enable"
	}
	return "disable"
}

// toggleAccount switches one account off or on, leaving the rest of its
// service and every setup as they are, then re-reads what the daemon holds.
func (m *Model) toggleAccount(a daemon.Account) tea.Cmd {
	enabled := disabled(a)
	m.Error, m.Status = "", ""
	verb := "disabling "
	if enabled {
		verb = "enabling "
	}
	m.listBusy = verb + a.Label + "…"
	m.focus = rowAccount + a.ID
	m.buildChoosePicker()
	m.Step = StepSaving
	// The toggle supersedes any list read still in flight, whose answer would
	// put back the account's state from before it.
	m.Generation = screenstate.NextGeneration()
	conn, id := m.Conn, a.ID
	return m.reloadCmd(func(ctx context.Context) error {
		_, err := daemon.SetAccountEnabled(ctx, conn, id, enabled)
		return err
	})
}
