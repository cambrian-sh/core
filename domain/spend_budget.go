package domain

import (
	"context"
	"time"
)

// PrincipalSpend is what one principal spent on model calls in a time window,
// and how many of its calls a spend budget refused there (ADR-2112).
type PrincipalSpend struct {
	SpentUSD float64
	Refusals int
}

// SpendBudgetStore keeps the money each principal spent on model calls, by UTC
// day, so a spend budget holds across a kernel restart (ADR-2112, owner
// decision CAMBR-QN41: the count lives in the database). A principal is keyed
// by PrincipalRef.String() ("user:alice", "system:kernel").
//
// A month's spend is the sum of its days, so one row per principal and day
// serves both budget periods.
type SpendBudgetStore interface {
	// AddSpend adds usd to the principal's spend on the UTC day of at.
	AddSpend(ctx context.Context, principal string, at time.Time, usd float64) error
	// AddRefusal counts one refused model call on the UTC day of at.
	AddRefusal(ctx context.Context, principal string, at time.Time) error
	// Spend sums the principal's spend and refusals over the UTC days d with
	// from <= d < to (from and to are day boundaries).
	Spend(ctx context.Context, principal string, from, to time.Time) (PrincipalSpend, error)
}
