package daemon

import (
	"context"
	"math"

	"albedo/cli/internal/daemon/protocol"
)

// TotalCost is the estimated USD of every stored session, archived and child
// sessions included. Partial means sessions with unpriced requests are left out.
type TotalCost struct {
	USD     float64
	Partial bool
}

// totalSink is the context key of the **TotalCost a listing fills from the
// first page that reports one, so filtered listings carry it unchanged. It
// rides the context so upstream's listSessions keeps its signature.
type totalSink struct{}

// ListSessionsUnderWithTotal is ListSessionsUnder with the daemon's
// all-session cost estimate; nil when the daemon does not report it.
func ListSessionsUnderWithTotal(ctx context.Context, conn *Connection, filter SessionFilter, keepPins bool) ([]Session, *TotalCost, error) {
	var total *TotalCost
	sessions, err := ListSessionsUnder(context.WithValue(ctx, totalSink{}, &total), conn, filter, keepPins)
	if err != nil {
		return nil, nil, err
	}
	return sessions, total, nil
}

// fillTotalCost records a page's total into the listing's sink, keeping the
// first one reported. A negative total is a malformed page.
func fillTotalCost(total **TotalCost, page protocol.SessionPage) error {
	reported := page.TotalCost
	if reported == nil {
		return nil
	}
	if reported.Usd < 0 {
		return fieldError("total cost")
	}
	if total != nil && *total == nil {
		*total = &TotalCost{USD: reported.Usd, Partial: reported.Partial}
	}
	return nil
}

// FormatSessionCost formats a session cost, billed where the provider
// reported it and estimated at catalog rates otherwise, as FormatCharge writes
// charges; false means it is unknown.
func FormatSessionCost(cost *float64) (string, bool) {
	if cost == nil || *cost < 0 || math.IsNaN(*cost) || math.IsInf(*cost, 0) {
		return "", false
	}
	return FormatCharge(*cost), true
}
