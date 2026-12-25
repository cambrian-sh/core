package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// BudgetPeriod is the window a spend budget covers: a UTC calendar day or a
// UTC calendar month (ADR-2112).
type BudgetPeriod string

const (
	BudgetDay   BudgetPeriod = "day"
	BudgetMonth BudgetPeriod = "month"
)

// PrincipalBudget is one operator-set spend budget: at most LimitUSD of model
// calls for Principal in each Period. Principal is PrincipalRef.String()
// ("user:alice"; KernelBudgetPrincipal for background work).
type PrincipalBudget struct {
	Principal string
	Period    BudgetPeriod
	LimitUSD  float64
}

// KernelBudgetPrincipal is the principal background model calls and calls
// with no principal are booked to (owner decision CAMBR-QN42): a person's
// budget covers only that person's own requests, and the kernel's budget
// covers the kernel's own work.
//
// A budget for the kernel refuses background calls like any other budget.
// The derivation journal (facts, KG triplets, embedding) then pauses its job
// and runs it again when the period turns or the limit is raised (owner
// decisions CAMBR-QN43 and CAMBR-QN49, CAMBR-FT123). Other model calls the
// kernel makes for itself have no durable queue: when the kernel's budget is
// used up they fail like any refused call (listed in a follow-up item).
var KernelBudgetPrincipal = domain.SystemPrincipal.String()

// SpendBudgets is the budget part of the SpendMeter (ADR-2112). With no
// Budgets the meter has no budget check and books nothing to a store.
type SpendBudgets struct {
	Budgets []PrincipalBudget
	// Store keeps the spend per principal and UTC day; required with budgets.
	Store domain.SpendBudgetStore
	// OutputCap is a generator's output cap in tokens, the most a call may bill
	// as output: its configured max_tokens, or the provider's own default; 0
	// when it has none. A call's worst-case price uses it when the request sets
	// no cap. A function, not a map, because generators can be reloaded while
	// the kernel runs.
	OutputCap func(generatorID string) int
	// Now is the clock for the budget period; nil means time.Now.
	Now func() time.Time
}

// ErrSpendBudget is the sentinel every budget refusal matches with errors.Is;
// it is domain.ErrSpendBudget, so callers outside this package can test it.
var ErrSpendBudget = domain.ErrSpendBudget

// SpendBudgetError is the typed budget refusal: it names the principal, the
// period and the numbers, so the caller's visible failure says why.
type SpendBudgetError struct {
	Principal string
	Period    BudgetPeriod
	Purpose   string
	SpentUSD  float64 // spent in the current period before this call
	PriceUSD  float64 // the refused call's worst-case price
	LimitUSD  float64
	// ResetAt is the end of the UTC period that refused the call: the budget
	// has room again then, unless an operator raises the limit sooner.
	ResetAt time.Time
}

// BudgetResetAt makes the error a domain.SpendBudgetRefusal.
func (e *SpendBudgetError) BudgetResetAt() time.Time { return e.ResetAt }

var _ domain.SpendBudgetRefusal = (*SpendBudgetError)(nil)

func (e *SpendBudgetError) Error() string {
	return fmt.Sprintf("%s: %s has spent %.4f of its %.4f USD %s budget; %s call of up to %.4f USD refused",
		ErrSpendBudget.Error(), e.Principal, e.SpentUSD, e.LimitUSD, e.Period, e.Purpose, e.PriceUSD)
}

// Is makes errors.Is(err, ErrSpendBudget) hold for the typed error.
func (e *SpendBudgetError) Is(target error) bool { return target == ErrSpendBudget }

// NewBudgetedSpendMeter is NewSpendMeter with spend budgets. The budgets and
// their store are constructor arguments, never attached later (AGENTS.md
// section 2.3); SetBudgets can only replace the list of a meter built with a
// store. It refuses budgets it cannot enforce (validateBudgets), and budgets
// without a store or a price list. With no budgets and no store it is the
// plain meter.
func NewBudgetedSpendMeter(ceiling int, prices PriceReader, log *slog.Logger, b SpendBudgets) (*SpendMeter, error) {
	m := NewSpendMeter(ceiling, prices, log)
	if len(b.Budgets) == 0 && b.Store == nil {
		return m, nil
	}
	if b.Store == nil {
		return nil, errors.New("spend budgets need a store (PostgreSQL keeps the spend, ADR-2112)")
	}
	if prices == nil {
		return nil, errors.New("spend budgets need the price list to price a call")
	}
	if err := validateBudgets(b.Budgets); err != nil {
		return nil, err
	}
	now := b.Now
	if now == nil {
		now = time.Now
	}
	list := append([]PrincipalBudget(nil), b.Budgets...)
	m.budgets.Store(&list)
	m.budgetStore = b.Store
	m.outputCap = b.OutputCap
	m.now = now
	return m, nil
}

// validateBudgets refuses a budget list that cannot be enforced: a budget with
// no principal, an unknown period, a limit that is not positive, or the same
// principal and period twice.
func validateBudgets(bs []PrincipalBudget) error {
	seen := map[string]bool{}
	for _, bg := range bs {
		if strings.TrimSpace(bg.Principal) == "" {
			return errors.New("a spend budget has no principal")
		}
		if bg.Period != BudgetDay && bg.Period != BudgetMonth {
			return fmt.Errorf("spend budget of %s: period %q is not %q or %q", bg.Principal, bg.Period, BudgetDay, BudgetMonth)
		}
		if !(bg.LimitUSD > 0) || math.IsInf(bg.LimitUSD, 0) {
			return fmt.Errorf("spend budget of %s per %s: limit_usd must be a number above 0", bg.Principal, bg.Period)
		}
		key := bg.Principal + "|" + string(bg.Period)
		if seen[key] {
			return fmt.Errorf("spend budget of %s per %s is set twice", bg.Principal, bg.Period)
		}
		seen[key] = true
	}
	return nil
}

// SetBudgets replaces the budget list of the running meter (owner decision
// CAMBR-QN49: a changed setting applies at once). An invalid list is refused
// and the old list stays in force. A meter built without a store cannot take
// budgets live: its spend was never kept, so the change needs a restart.
func (m *SpendMeter) SetBudgets(bs []PrincipalBudget) error {
	if m == nil || m.budgetStore == nil {
		return errors.New("this kernel booted without a spend store; spend budgets take effect after a restart")
	}
	if err := validateBudgets(bs); err != nil {
		return err
	}
	list := append([]PrincipalBudget(nil), bs...)
	m.budgets.Store(&list)
	m.log.Info("llm spend budgets replaced live", "budgets", len(list), "adr", "ADR-2112")
	return nil
}

// CanSetBudgets reports whether SetBudgets can work: the meter was built with
// a spend store. Nil-safe.
func (m *SpendMeter) CanSetBudgets() bool { return m != nil && m.budgetStore != nil }

// Budgets returns a copy of the budgets in force. Nil-safe.
func (m *SpendMeter) Budgets() []PrincipalBudget {
	if m == nil {
		return nil
	}
	p := m.budgets.Load()
	if p == nil {
		return nil
	}
	return append([]PrincipalBudget(nil), (*p)...)
}

// Budgeted reports whether the meter enforces spend budgets.
func (m *SpendMeter) Budgeted() bool {
	if m == nil {
		return false
	}
	p := m.budgets.Load()
	return p != nil && len(*p) > 0
}

// periodWindow is the UTC window [from, to) of period p that holds t.
func periodWindow(p BudgetPeriod, t time.Time) (time.Time, time.Time) {
	t = t.UTC()
	if p == BudgetMonth {
		from := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
		return from, from.AddDate(0, 1, 0)
	}
	from := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return from, from.AddDate(0, 0, 1)
}

// BudgetPrincipal is who a call made under ctx is booked to and limited by:
// the kernel for background work (domain.WithBackgroundSpend) and for a call
// with no principal; otherwise the principal in ctx.
func BudgetPrincipal(ctx context.Context) string {
	if domain.IsBackgroundSpend(ctx) {
		return KernelBudgetPrincipal
	}
	if p := domain.PrincipalFromContext(ctx); !p.IsZero() {
		return p.String()
	}
	return KernelBudgetPrincipal
}

// WorstCasePriceUSD is the most a call can cost on generatorID (ADR-2112): the
// prompt at the input price plus the output cap at the output price. The cap is
// the request's own (reqMaxTokens > 0), else the generator's. ok is false when
// the generator has a price and no cap, so its worst case has no bound. A
// generator with no price costs 0, as the meter books it.
func (m *SpendMeter) WorstCasePriceUSD(generatorID string, promptTokens, reqMaxTokens int) (float64, bool) {
	if m.prices == nil || generatorID == "" {
		return 0, true
	}
	in, out, ok := m.prices.Cost(strings.TrimPrefix(generatorID, "llm:"))
	if !ok {
		return 0, true
	}
	capTokens := reqMaxTokens
	if capTokens <= 0 && m.outputCap != nil {
		capTokens = m.outputCap(generatorID)
	}
	if capTokens <= 0 && out > 0 {
		return 0, false
	}
	return CalculateCost(TokenUsage{PromptTokens: promptTokens, CompletionTokens: capTokens}, in, out), true
}

// AdmitBudget refuses a call whose worst-case price would take its principal
// over a budget (ADR-2112). generatorIDs are the generators the call may run
// on (the gateway's candidates); the dearest one prices it. A refusal is
// counted in the store and returned as a *SpendBudgetError. When the spend
// cannot be read the call is refused too: a budget that cannot be checked is
// not enforced otherwise. Nil-safe; a meter without budgets admits everything.
//
// Calls admitted at the same time are each checked against the spend before
// them, so together they can pass the limit by their own prices, as with the
// session ceiling (ADR-0131 D3).
func (m *SpendMeter) AdmitBudget(ctx context.Context, principal, purpose string, generatorIDs []string, promptTokens, reqMaxTokens int) error {
	if !m.Budgeted() {
		return nil
	}
	var mine []PrincipalBudget
	for _, b := range m.Budgets() {
		if b.Principal == principal {
			mine = append(mine, b)
		}
	}
	if len(mine) == 0 {
		return nil
	}
	price := 0.0
	for _, id := range generatorIDs {
		p, ok := m.WorstCasePriceUSD(id, promptTokens, reqMaxTokens)
		if !ok {
			return fmt.Errorf("%w: %s call on generator %q has no output cap, so its price has no bound; set max_tokens for the generator",
				ErrSpendBudget, purpose, id)
		}
		if p > price {
			price = p
		}
	}
	now := m.now()
	for _, b := range mine {
		from, to := periodWindow(b.Period, now)
		s, err := m.budgetStore.Spend(ctx, principal, from, to)
		if err != nil {
			return fmt.Errorf("%w: the spend of %s could not be read, so the %s call is refused: %v", ErrSpendBudget, principal, purpose, err)
		}
		if s.SpentUSD+price <= b.LimitUSD {
			continue
		}
		if err := m.budgetStore.AddRefusal(context.WithoutCancel(ctx), principal, now); err != nil {
			m.log.Error("llm spend budget: the refusal could not be counted", "principal", principal, "err", err)
		}
		m.log.Warn("llm spend budget reached; call refused", "principal", principal, "period", b.Period,
			"purpose", purpose, "spent_usd", s.SpentUSD, "price_usd", price, "limit_usd", b.LimitUSD, "adr", "ADR-2112")
		return &SpendBudgetError{Principal: principal, Period: b.Period, Purpose: purpose,
			SpentUSD: s.SpentUSD, PriceUSD: price, LimitUSD: b.LimitUSD, ResetAt: to}
	}
	return nil
}

// BookBudget adds a finished call's cost to its principal's spend. Every
// principal's spend is kept while budgets are on, so a budget set later in a
// period sees what was spent before it. The call already ran, so a store
// failure is logged, not returned. Nil-safe.
func (m *SpendMeter) BookBudget(ctx context.Context, principal string, usd float64) {
	if !m.Budgeted() || usd <= 0 {
		return
	}
	if err := m.budgetStore.AddSpend(context.WithoutCancel(ctx), principal, m.now(), usd); err != nil {
		m.log.Error("llm spend budget: a call's cost could not be booked; the principal's spend is now too low",
			"principal", principal, "usd", usd, "err", err)
	}
}
