package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/memory"
)

// buildSpendMeter builds the ONE spend ledger (ADR-0131) with the operator's
// spend budgets (ADR-2112, execution.llm.spend_budgets). With PostgreSQL the
// meter always gets the spend store, so a budget an operator sets later can
// be applied live (CAMBR-QN49, applySpendBudgets); with no budgets it books
// nothing. Budgets without PostgreSQL stop the boot. Budgets also stop the
// boot while a priced generator has no output cap: such a call's worst-case
// price has no bound, so no budget could be checked before it runs. The error
// names the generator and the setting that fixes it.
func buildSpendMeter(cfg config.ExecutionConfig, provider *llm.Provider, pool *pgxpool.Pool, log *slog.Logger) (*llm.SpendMeter, error) {
	if log == nil {
		log = slog.Default()
	}
	ceiling := cfg.Session.MaxSessionTokens
	if pool == nil {
		if len(cfg.LLM.SpendBudgets) > 0 {
			return nil, errors.New("execution.llm.spend_budgets needs PostgreSQL, which keeps each principal's spend across restarts (ADR-2112)")
		}
		return llm.NewSpendMeter(ceiling, provider.Ledger(), log), nil
	}
	budgets := spendBudgetsOf(cfg.LLM.SpendBudgets)
	if len(budgets) > 0 {
		if err := checkOutputCaps(provider); err != nil {
			return nil, err
		}
	}
	m, err := llm.NewBudgetedSpendMeter(ceiling, provider.Ledger(), log, llm.SpendBudgets{
		Budgets:   budgets,
		Store:     postgres.NewPgSpendBudgetStore(pool),
		OutputCap: func(id string) int { return generatorOutputCap(provider, id) },
	})
	if err != nil {
		return nil, fmt.Errorf("execution.llm.spend_budgets: %w", err)
	}
	if len(budgets) > 0 {
		log.Info("llm spend budgets on", "budgets", len(budgets), "adr", "ADR-2112")
	}
	return m, nil
}

// spendBudgetsOf converts the configured budgets to the meter's form.
func spendBudgetsOf(bs []config.SpendBudgetConfig) []llm.PrincipalBudget {
	out := make([]llm.PrincipalBudget, 0, len(bs))
	for _, b := range bs {
		out = append(out, llm.PrincipalBudget{Principal: b.Principal, Period: llm.BudgetPeriod(b.Period), LimitUSD: b.LimitUSD})
	}
	return out
}

// checkOutputCaps refuses budgets while a priced generator of the live
// registry has no output cap (ADR-2112): its worst-case price has no bound.
func checkOutputCaps(provider *llm.Provider) error {
	for _, id := range provider.Registry().IDs() {
		_, out, priced := provider.Ledger().Cost(id)
		if priced && out > 0 && generatorOutputCap(provider, id) <= 0 {
			return fmt.Errorf("execution.llm.spend_budgets is set, but generator %q has an output price and no output cap, "+
				"so the most one of its calls can cost has no bound; set max_tokens for generator %q (ADR-2112)", id, id)
		}
	}
	return nil
}

// generatorOutputCap is the most output one call on generator id can bill: its
// configured max_tokens, or for Anthropic the default the client sends when
// none is set (config.AnthropicDefaultMaxTokens); 0 when it has no cap. It
// reads the provider's live registry, so a reloaded generator counts.
func generatorOutputCap(provider *llm.Provider, id string) int {
	e, ok := provider.Registry().Lookup(id)
	if !ok {
		return 0
	}
	if e.MaxTokens > 0 {
		return e.MaxTokens
	}
	if e.Provider == "anthropic" {
		return config.AnthropicDefaultMaxTokens
	}
	return 0
}

// wireSpendBudgetWrites gives the config writer its live spend-budget path
// (owner decision CAMBR-QN49) when the running meter can take budgets: a write
// is checked against the running provider, applied to the meter, and wakes the
// derivation jobs that wait on a budget (CAMBR-FT123). Without such a meter the
// writer is returned unchanged and a budget write is rejected.
func wireSpendBudgetWrites(w configWriteSource, meter *llm.SpendMeter, provider *llm.Provider, derivations *memory.DerivationJournaler) configWriteSource {
	if !meter.CanSetBudgets() {
		return w
	}
	live := spendBudgetLive{meter: meter, provider: provider}
	if derivations != nil {
		live.resume = derivations.ResumePaused
	}
	w.liveSpendBudgets = live.budgets
	w.checkSpendBudgets = live.check
	w.applySpendBudgets = live.apply
	return w
}

// spendBudgetLive is the live half of a spend-budget config write (owner
// decision CAMBR-QN49): it reads the budgets in force, checks a new list
// against the running provider, and applies it to the running meter, then
// wakes the derivation work that waits on a budget (CAMBR-FT123).
type spendBudgetLive struct {
	meter    *llm.SpendMeter
	provider *llm.Provider
	// resume makes the paused derivation jobs due now; nil when the kernel has
	// no derivation journal.
	resume func(ctx context.Context)
}

func (l spendBudgetLive) budgets() []config.SpendBudgetConfig {
	in := l.meter.Budgets()
	out := make([]config.SpendBudgetConfig, 0, len(in))
	for _, b := range in {
		out = append(out, config.SpendBudgetConfig{Principal: b.Principal, Period: string(b.Period), LimitUSD: b.LimitUSD})
	}
	return out
}

func (l spendBudgetLive) check(bs []config.SpendBudgetConfig) error {
	if len(bs) == 0 || l.provider == nil {
		return nil
	}
	return checkOutputCaps(l.provider)
}

// apply replaces the meter's budgets. A list the meter refuses leaves the old
// budgets in force and reports false.
func (l spendBudgetLive) apply(ctx context.Context, bs []config.SpendBudgetConfig) bool {
	if err := l.check(bs); err != nil {
		slog.WarnContext(ctx, "spend budgets not applied live; the budgets in force are unchanged", "err", err)
		return false
	}
	if err := l.meter.SetBudgets(spendBudgetsOf(bs)); err != nil {
		slog.WarnContext(ctx, "spend budgets not applied live; the budgets in force are unchanged", "err", err)
		return false
	}
	if l.resume != nil {
		l.resume(ctx)
	}
	return true
}
