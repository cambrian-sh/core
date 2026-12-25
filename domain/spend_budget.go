package domain

import (
	"context"
	"errors"
	"time"
)

// ErrSpendBudget is the sentinel every spend-budget refusal of a model call
// matches with errors.Is (ADR-2112). It lives in domain so background work
// outside the LLM adapter (the derivation journal, CAMBR-FT123) can tell a
// budget refusal from a failure without importing the adapter.
var ErrSpendBudget = errors.New("llm spend budget reached")

// SpendBudgetRefusal is a budget refusal that knows when its budget has room
// again: the end of the UTC period that refused the call (ADR-2112). Work that
// waits on the budget (owner decision CAMBR-QN43) is due again then, or
// earlier when an operator raises the limit (CAMBR-QN49).
type SpendBudgetRefusal interface {
	error
	BudgetResetAt() time.Time
}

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
