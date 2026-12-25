package llm

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// CAMBR-DF197 unit tests of the spend budgets (ADR-2112); the acceptance test
// is principal_budget_test.go.

func budgetMeter(t *testing.T, store domain.SpendBudgetStore, now time.Time, caps map[string]int, budgets ...PrincipalBudget) *SpendMeter {
	t.Helper()
	m, err := NewBudgetedSpendMeter(0, fixedPrices{"g1": {1_000_000, 1_000_000}, "g2": {0, 2_000_000}, "free": {0, 0}}, nil, SpendBudgets{
		Budgets:   budgets,
		Store:     store,
		OutputCap: func(id string) int { return caps[id] },
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBudgetedSpendMeter: %v", err)
	}
	return m
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestNewBudgetedSpendMeter_RefusesBudgetsItCannotEnforce(t *testing.T) {
	store := newMemBudgetStore()
	ok := PrincipalBudget{Principal: "user:a", Period: BudgetDay, LimitUSD: 1}
	cases := map[string]struct {
		prices PriceReader
		b      SpendBudgets
		want   string
	}{
		"no store":     {fixedPrices{}, SpendBudgets{Budgets: []PrincipalBudget{ok}}, "store"},
		"no prices":    {nil, SpendBudgets{Budgets: []PrincipalBudget{ok}, Store: store}, "price"},
		"no principal": {fixedPrices{}, SpendBudgets{Budgets: []PrincipalBudget{{Period: BudgetDay, LimitUSD: 1}}, Store: store}, "no principal"},
		"bad period":   {fixedPrices{}, SpendBudgets{Budgets: []PrincipalBudget{{Principal: "user:a", Period: "week", LimitUSD: 1}}, Store: store}, "period"},
		"zero limit":   {fixedPrices{}, SpendBudgets{Budgets: []PrincipalBudget{{Principal: "user:a", Period: BudgetDay}}, Store: store}, "limit_usd"},
		"set twice":    {fixedPrices{}, SpendBudgets{Budgets: []PrincipalBudget{ok, ok}, Store: store}, "twice"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := NewBudgetedSpendMeter(0, c.prices, nil, c.b)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error naming %q", err, c.want)
			}
		})
	}
	m, err := NewBudgetedSpendMeter(0, nil, nil, SpendBudgets{})
	if err != nil || m.Budgeted() {
		t.Fatalf("no budgets: got budgeted=%v err=%v, want a plain meter", m.Budgeted(), err)
	}
}

// The worst case is the prompt at the input price plus the output cap at the
// output price; the request's own cap wins over the generator's.
func TestWorstCasePrice_UsesTheRequestCapElseTheGenerators(t *testing.T) {
	m := budgetMeter(t, newMemBudgetStore(), time.Now(), map[string]int{"g1": 100},
		PrincipalBudget{Principal: "user:a", Period: BudgetDay, LimitUSD: 1})
	// 10 prompt tokens + 100 output tokens at 1 USD per token each.
	if p, ok := m.WorstCasePriceUSD("g1", 10, 0); !ok || !approx(p, 110) {
		t.Fatalf("generator cap: got %v %v, want 110", p, ok)
	}
	if p, ok := m.WorstCasePriceUSD("g1", 10, 5); !ok || !approx(p, 15) {
		t.Fatalf("request cap: got %v %v, want 15", p, ok)
	}
	if _, ok := m.WorstCasePriceUSD("g2", 10, 0); ok {
		t.Fatal("a priced generator with no cap must have no bound")
	}
	if p, ok := m.WorstCasePriceUSD("unpriced", 10, 0); !ok || p != 0 {
		t.Fatalf("an unpriced generator costs 0, as the meter books it: got %v %v", p, ok)
	}
}

func TestAdmitBudget_RefusesAnUnboundedCallForABudgetedPrincipal(t *testing.T) {
	store := newMemBudgetStore()
	m := budgetMeter(t, store, time.Now(), nil, PrincipalBudget{Principal: "user:a", Period: BudgetDay, LimitUSD: 1})
	err := m.AdmitBudget(context.Background(), "user:a", "chat", []string{"g2"}, 1, 0)
	if !errors.Is(err, ErrSpendBudget) || !strings.Contains(err.Error(), "max_tokens") {
		t.Fatalf("got %v, want a budget refusal that names max_tokens", err)
	}
	// A principal with no budget is not checked at all.
	if err := m.AdmitBudget(context.Background(), "user:b", "chat", []string{"g2"}, 1, 0); err != nil {
		t.Fatalf("user:b has no budget: %v", err)
	}
}

// The dearest candidate prices a gateway call that may fall back.
func TestAdmitBudget_PricesTheDearestCandidate(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	m := budgetMeter(t, newMemBudgetStore(), now, map[string]int{"free": 10, "g2": 1},
		PrincipalBudget{Principal: "user:a", Period: BudgetDay, LimitUSD: 1.5})
	if err := m.AdmitBudget(context.Background(), "user:a", "chat", []string{"free"}, 0, 0); err != nil {
		t.Fatalf("free alone: %v", err)
	}
	// g2: 1 output token at 2 USD — over 1.5 even though "free" comes first.
	if err := m.AdmitBudget(context.Background(), "user:a", "chat", []string{"free", "g2"}, 0, 0); !errors.Is(err, ErrSpendBudget) {
		t.Fatalf("got %v, want the dearest candidate to price the call", err)
	}
}

// A month budget sums the month's days; a new month starts from zero.
func TestAdmitBudget_MonthSumsItsDaysAndANewMonthStartsAtZero(t *testing.T) {
	store := newMemBudgetStore()
	ctx := context.Background()
	_ = store.AddSpend(ctx, "user:a", time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), 0.6)
	_ = store.AddSpend(ctx, "user:a", time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), 0.3)
	_ = store.AddSpend(ctx, "user:a", time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), 5) // last month
	m := budgetMeter(t, store, time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC), map[string]int{"free": 1},
		PrincipalBudget{Principal: "user:a", Period: BudgetMonth, LimitUSD: 1})
	// 0.9 spent this month; a call priced 0.2 would pass 1.
	m.prices = fixedPrices{"p": {0, 200_000}}
	m.outputCap = func(string) int { return 1 }
	if err := m.AdmitBudget(ctx, "user:a", "chat", []string{"p"}, 0, 0); !errors.Is(err, ErrSpendBudget) {
		t.Fatalf("December: got %v, want a refusal (0.9 + 0.2 > 1)", err)
	}
	var be *SpendBudgetError
	if !errors.As(m.AdmitBudget(ctx, "user:a", "chat", []string{"p"}, 0, 0), &be) || !approx(be.SpentUSD, 0.9) || be.Period != BudgetMonth {
		t.Fatalf("the refusal must report the month's 0.9 USD: %+v", be)
	}
	// January 1st: the month starts again.
	m.now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC) }
	if err := m.AdmitBudget(ctx, "user:a", "chat", []string{"p"}, 0, 0); err != nil {
		t.Fatalf("a new month starts at zero: %v", err)
	}
}

// A day budget looks at the UTC day only.
func TestAdmitBudget_DayIsTheUTCDay(t *testing.T) {
	store := newMemBudgetStore()
	ctx := context.Background()
	_ = store.AddSpend(ctx, "user:a", time.Date(2026, 12, 23, 23, 59, 0, 0, time.UTC), 0.95)
	m := budgetMeter(t, store, time.Date(2026, 12, 24, 0, 0, 30, 0, time.UTC), map[string]int{"g1": 0},
		PrincipalBudget{Principal: "user:a", Period: BudgetDay, LimitUSD: 1})
	m.prices = fixedPrices{"p": {0, 100_000}}
	m.outputCap = func(string) int { return 1 }
	if err := m.AdmitBudget(ctx, "user:a", "chat", []string{"p"}, 0, 0); err != nil {
		t.Fatalf("yesterday's spend does not count today: %v", err)
	}
}

// A budget that cannot be checked refuses the call (fail closed).
func TestAdmitBudget_RefusesWhenTheSpendCannotBeRead(t *testing.T) {
	m := budgetMeter(t, failingStore{}, time.Now(), map[string]int{"g1": 1},
		PrincipalBudget{Principal: "user:a", Period: BudgetDay, LimitUSD: 100})
	err := m.AdmitBudget(context.Background(), "user:a", "chat", []string{"g1"}, 0, 0)
	if !errors.Is(err, ErrSpendBudget) || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("got %v, want a refusal that says the spend could not be read", err)
	}
}

type failingStore struct{}

func (failingStore) AddSpend(context.Context, string, time.Time, float64) error {
	return errors.New("db down")
}
func (failingStore) AddRefusal(context.Context, string, time.Time) error {
	return errors.New("db down")
}
func (failingStore) Spend(context.Context, string, time.Time, time.Time) (domain.PrincipalSpend, error) {
	return domain.PrincipalSpend{}, errors.New("db down")
}

// A finished call books its real cost to its principal, and the next call is
// checked against it. Background work and calls with no principal are the
// kernel's (owner decision CAMBR-QN42).
func TestRecord_BooksTheCostToTheCallsPrincipal(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	store := newMemBudgetStore()
	m := budgetMeter(t, store, now, map[string]int{"g1": 1},
		PrincipalBudget{Principal: "user:carol", Period: BudgetDay, LimitUSD: 1000})
	ctx := context.Background()
	alice := domain.WithPrincipal(ctx, domain.UserPrincipal("alice"))
	m.Record(alice, "chat", "g1", TokenUsage{PromptTokens: 2, CompletionTokens: 3})          // 5 USD
	m.Record(domain.WithBackgroundSpend(alice), "verify", "g1", TokenUsage{PromptTokens: 1}) // 1 USD
	m.Record(ctx, "maintenance", "g1", TokenUsage{CompletionTokens: 4})                      // 4 USD
	day := now.Truncate(24 * time.Hour)
	got := func(p string) float64 {
		s, _ := store.Spend(ctx, p, day, day.Add(24*time.Hour))
		return s.SpentUSD
	}
	if !approx(got("user:alice"), 5) || !approx(got(KernelBudgetPrincipal), 5) {
		t.Fatalf("alice %v (want 5), kernel %v (want 5: background 1 + no principal 4)", got("user:alice"), got(KernelBudgetPrincipal))
	}
	if BudgetPrincipal(domain.WithBackgroundSpend(alice)) != "system:kernel" {
		t.Fatalf("background work is the kernel's: %q", BudgetPrincipal(domain.WithBackgroundSpend(alice)))
	}
}

// Without budgets the meter writes nothing to a store and refuses nothing.
func TestNoBudgets_NoStoreWritesAndNoRefusals(t *testing.T) {
	m := NewSpendMeter(0, fixedPrices{"g1": {1_000_000, 1_000_000}}, nil)
	if err := m.AdmitBudget(context.Background(), "user:a", "chat", []string{"g1"}, 1_000_000, 0); err != nil {
		t.Fatalf("no budgets: %v", err)
	}
	m.BookBudget(context.Background(), "user:a", 5) // must not touch a nil store
}

// CAMBR-FT123 (owner decisions CAMBR-QN42, CAMBR-QN43): the kernel has its own
// budget. A background call that would pass it is refused with a typed error
// that says when the period ends, and the refusal is counted under the kernel.
// A person's budget is untouched by the kernel's spend.
//
// Scenario: ENGINE-REQ-36 Kernel budget pauses background work
// Scenario: ENGINE-REQ-36 A person's calls ignore the kernel's budget
func TestKernelBudget_RefusesBackgroundCallsWithTheirResetTime(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	store := newMemBudgetStore()
	m := budgetMeter(t, store, now, map[string]int{"g1": 1},
		PrincipalBudget{Principal: KernelBudgetPrincipal, Period: BudgetDay, LimitUSD: 1},
		PrincipalBudget{Principal: "user:alice", Period: BudgetDay, LimitUSD: 1})
	alice := domain.WithPrincipal(context.Background(), domain.UserPrincipal("alice"))
	bg := domain.WithBackgroundSpend(alice)
	m.Record(bg, "verify", "g1", TokenUsage{CompletionTokens: 1}) // g1 costs 1 USD a token: the 1 USD budget is used up
	err := m.AdmitBudget(bg, BudgetPrincipal(bg), "verify", []string{"g1"}, 1, 0)
	var be *SpendBudgetError
	if !errors.As(err, &be) || be.Principal != KernelBudgetPrincipal {
		t.Fatalf("background call over the kernel's budget: got %v, want a SpendBudgetError for %s", err, KernelBudgetPrincipal)
	}
	var r domain.SpendBudgetRefusal
	if !errors.As(err, &r) || !r.BudgetResetAt().Equal(time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("reset time: got %v, want the end of the UTC day", err)
	}
	if !errors.Is(err, domain.ErrSpendBudget) {
		t.Fatal("a budget refusal must match domain.ErrSpendBudget")
	}
	day := now.Truncate(24 * time.Hour)
	if k, _ := store.Spend(context.Background(), KernelBudgetPrincipal, day, day.Add(24*time.Hour)); k.Refusals != 1 {
		t.Fatalf("kernel refusals %d, want 1", k.Refusals)
	}
	// Alice's own call is judged by her budget, which the kernel's spend never touched.
	if err := m.AdmitBudget(alice, BudgetPrincipal(alice), "chat", []string{"g1"}, 0, 0); err != nil {
		t.Fatalf("alice's call refused by the kernel's spend: %v", err)
	}
}

// CAMBR-QN49: SetBudgets replaces the budgets of the running meter; an invalid
// list is refused and the old list stays in force; a meter built without a
// store cannot take budgets live.
func TestSetBudgets_ReplacesLiveAndKeepsTheOldListOnError(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	store := newMemBudgetStore()
	m := budgetMeter(t, store, now, map[string]int{"g1": 1},
		PrincipalBudget{Principal: KernelBudgetPrincipal, Period: BudgetDay, LimitUSD: 1})
	kctx := domain.WithBackgroundSpend(context.Background())
	m.Record(kctx, "verify", "g1", TokenUsage{CompletionTokens: 1}) // 1 USD: the budget is used up
	if err := m.AdmitBudget(kctx, KernelBudgetPrincipal, "verify", []string{"g1"}, 0, 0); !errors.Is(err, ErrSpendBudget) {
		t.Fatalf("before the raise: got %v, want a refusal", err)
	}
	bad := []PrincipalBudget{{Principal: KernelBudgetPrincipal, Period: "week", LimitUSD: 9}}
	if err := m.SetBudgets(bad); err == nil {
		t.Fatal("an invalid list was accepted")
	}
	if got := m.Budgets(); len(got) != 1 || got[0].LimitUSD != 1 {
		t.Fatalf("after a refused list the budgets are %+v, want the old one", got)
	}
	if err := m.SetBudgets([]PrincipalBudget{{Principal: KernelBudgetPrincipal, Period: BudgetDay, LimitUSD: 5}}); err != nil {
		t.Fatalf("raise: %v", err)
	}
	if err := m.AdmitBudget(kctx, KernelBudgetPrincipal, "verify", []string{"g1"}, 0, 0); err != nil {
		t.Fatalf("after the raise the call is still refused: %v", err)
	}
	plain := NewSpendMeter(0, fixedPrices{}, nil)
	if plain.CanSetBudgets() || plain.SetBudgets([]PrincipalBudget{{Principal: "user:a", Period: BudgetDay, LimitUSD: 1}}) == nil {
		t.Fatal("a meter without a store took budgets live")
	}
	empty, err := NewBudgetedSpendMeter(0, fixedPrices{}, nil, SpendBudgets{Store: store})
	if err != nil || !empty.CanSetBudgets() || empty.Budgeted() {
		t.Fatalf("a meter with a store and no budgets: err %v, can set %v, budgeted %v", err, empty.CanSetBudgets(), empty.Budgeted())
	}
}
