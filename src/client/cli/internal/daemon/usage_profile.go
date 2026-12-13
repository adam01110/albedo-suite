package daemon

import (
	"time"

	"albedo/cli/internal/daemon/protocol"
)

// UsageMaxDays is the longest window a usage read asks for: the suite raises
// upstream's 90 so the profile's calendar covers 53 weeks (albedo-suite). It
// must match the daemon's clamp.
const UsageMaxDays = usageMaxDays

// UsageProfile is what every recorded call used, counted in the query's days.
// Tokens are input plus output, as a usage bar measures them.
type UsageProfile struct {
	LifetimeTokens    int64
	LifetimeCalls     int64
	ActiveDays        int64
	FirstDay          time.Time // zero before any use
	PeakDay           time.Time // zero before any use
	PeakDayTokens     int64
	LongestStreakDays int64
	CurrentStreakDays int64
	// LongestTurn is the longest completed turn still recorded; zero when none.
	LongestTurn time.Duration
}

// decodeUsageProfile sets summary's lifetime profile, leaving it nil when the
// daemon sent none.
func decodeUsageProfile(p *protocol.UsageProfile, summary *UsageSummary) error {
	if p == nil {
		return nil
	}
	profile := UsageProfile{
		LifetimeTokens:    p.LifetimeTokens,
		LifetimeCalls:     p.LifetimeCalls,
		ActiveDays:        p.ActiveDays,
		PeakDayTokens:     p.PeakDayTokens,
		LongestStreakDays: p.LongestStreakDays,
		CurrentStreakDays: p.CurrentStreakDays,
	}
	var err error
	if profile.FirstDay, err = usageStamp(p.FirstDay); err != nil {
		return err
	}
	if profile.PeakDay, err = usageStamp(p.PeakDay); err != nil {
		return err
	}
	if p.LongestTurnMs != nil {
		profile.LongestTurn = time.Duration(*p.LongestTurnMs) * time.Millisecond
	}
	summary.Profile = &profile
	return nil
}

// usageStamp is an optional wire stamp, zero when the daemon sent none.
func usageStamp(stamp *protocol.Timestamp) (time.Time, error) {
	if stamp == nil {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, *stamp)
}
