package llm

// CAMBR-DF197: no spend budget per principal and period stops a model call.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// memBudgetStore is an in-memory domain.SpendBudgetStore for the meter's unit
// tests; the Postgres store has its own tests.
type memBudgetStore struct {
	mu       sync.Mutex
	spent    map[string]float64 // principal|day
	refusals map[string]int
}

func newMemBudgetStore() *memBudgetStore {
	return &memBudgetStore{spent: map[string]float64{}, refusals: map[string]int{}}
}

func dayKey(principal string, day time.Time) string {
	return principal + "|" + day.UTC().Format("2006-01-02")
}

func (s *memBudgetStore) AddSpend(_ context.Context, principal string, at time.Time, usd float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spent[dayKey(principal, at)] += usd
	return nil
}

func (s *memBudgetStore) AddRefusal(_ context.Context, principal string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusals[dayKey(principal, at)]++
	return nil
}

func (s *memBudgetStore) Spend(_ context.Context, principal string, from, to time.Time) (domain.PrincipalSpend, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out domain.PrincipalSpend
	for d := from.UTC().Truncate(24 * time.Hour); d.Before(to); d = d.Add(24 * time.Hour) {
		out.SpentUSD += s.spent[dayKey(principal, d)]
		out.Refusals += s.refusals[dayKey(principal, d)]
	}
	return out, nil
}

// fixedPrices is a PriceReader with per-1M-token prices per generator id.
type fixedPrices map[string][2]float64

func (p fixedPrices) Cost(id string) (float64, float64, bool) {
	c, ok := p[id]
	return c[0], c[1], ok
}

// budgetModel is the model behind the meter: it counts the calls that reached it.
type budgetModel struct {
	mu    sync.Mutex
	calls int
}

func (g *budgetModel) Generate(context.Context, string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	return "ok", nil
}

func (g *budgetModel) n() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// ENGINE-REQ-36: the engine shall enforce a spend budget per principal and
// per period that an operator sets, and shall stop calls that would exceed it.
//
// Given a principal with a daily budget of 1 USD that has spent 0.99 USD
// When the principal's agent makes a call priced at 0.05 USD
// Then the gateway refuses the call with a budget error
// And the refusal is in the usage tally
//
// The call's price is its worst case (ADR-2112): the prompt at the input price
// plus the generator's output cap at the output price. Here the input is free
// and the cap is 1,000 tokens at 50 USD per million: 0.05 USD.
//
// Scenario: ENGINE-REQ-36 Budget stops the call
func TestAcceptance_PrincipalBudgetStopsTheCall(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	store := newMemBudgetStore()
	m, err := NewBudgetedSpendMeter(0, fixedPrices{"g1": {0, 50}}, nil, SpendBudgets{
		Budgets:   []PrincipalBudget{{Principal: "user:alice", Period: BudgetDay, LimitUSD: 1.00}},
		Store:     store,
		OutputCap: func(string) int { return 1000 },
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBudgetedSpendMeter: %v", err)
	}
	ctx := context.Background()
	if err := store.AddSpend(ctx, "user:alice", now.Add(-time.Hour), 0.99); err != nil {
		t.Fatal(err)
	}
	model := &budgetModel{}
	gen := &meteredGenerator{inner: model, meter: m, purpose: "chat", generatorID: "g1"}

	alice := domain.WithPrincipal(ctx, domain.UserPrincipal("alice"))
	_, err = gen.Generate(alice, "hello")
	if !errors.Is(err, ErrSpendBudget) {
		t.Fatalf("call over the daily budget: got %v, want ErrSpendBudget", err)
	}
	var be *SpendBudgetError
	if !errors.As(err, &be) || be.Principal != "user:alice" || !strings.Contains(err.Error(), "user:alice") {
		t.Fatalf("the refusal does not name the principal: %v", err)
	}
	if model.n() != 0 {
		t.Fatalf("the refused call reached the model %d times", model.n())
	}
	got, err := store.Spend(ctx, "user:alice", now.Truncate(24*time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got.Refusals != 1 {
		t.Fatalf("usage tally holds %d refusals, want 1", got.Refusals)
	}

	// Another principal is not limited by alice's budget.
	bob := domain.WithPrincipal(ctx, domain.UserPrincipal("bob"))
	if _, err := gen.Generate(bob, "hello"); err != nil {
		t.Fatalf("bob has no budget set: %v", err)
	}
	if model.n() != 1 {
		t.Fatalf("bob's call reached the model %d times, want 1", model.n())
	}
}
