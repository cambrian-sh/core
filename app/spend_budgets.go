package app

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
)

// buildSpendMeter builds the ONE spend ledger (ADR-0131) with the operator's
// spend budgets (ADR-2112, execution.llm.spend_budgets). With no budgets it is
// the plain meter. With budgets it needs PostgreSQL, which keeps the spend
// across restarts (CAMBR-QN41), and it refuses to boot while a priced
// generator has no output cap: such a call's worst-case price has no bound, so
// no budget could be checked before it runs. The error names the generator and
// the setting that fixes it.
func buildSpendMeter(cfg config.ExecutionConfig, provider *llm.Provider, pool *pgxpool.Pool, log *slog.Logger) (*llm.SpendMeter, error) {
	if log == nil {
		log = slog.Default()
	}
	ceiling := cfg.Session.MaxSessionTokens
	if len(cfg.LLM.SpendBudgets) == 0 {
		return llm.NewSpendMeter(ceiling, provider.Ledger(), log), nil
	}
	if pool == nil {
		return nil, errors.New("execution.llm.spend_budgets needs PostgreSQL, which keeps each principal's spend across restarts (ADR-2112)")
	}
	outputCap := func(id string) int { return generatorOutputCap(provider, id) }
	for _, id := range provider.Registry().IDs() {
		_, out, priced := provider.Ledger().Cost(id)
		if priced && out > 0 && outputCap(id) <= 0 {
			return nil, fmt.Errorf("execution.llm.spend_budgets is set, but generator %q has an output price and no output cap, "+
				"so the most one of its calls can cost has no bound; set max_tokens for generator %q (ADR-2112)", id, id)
		}
	}
	budgets := make([]llm.PrincipalBudget, 0, len(cfg.LLM.SpendBudgets))
	for _, b := range cfg.LLM.SpendBudgets {
		budgets = append(budgets, llm.PrincipalBudget{Principal: b.Principal, Period: llm.BudgetPeriod(b.Period), LimitUSD: b.LimitUSD})
	}
	m, err := llm.NewBudgetedSpendMeter(ceiling, provider.Ledger(), log, llm.SpendBudgets{
		Budgets:   budgets,
		Store:     postgres.NewPgSpendBudgetStore(pool),
		OutputCap: outputCap,
	})
	if err != nil {
		return nil, fmt.Errorf("execution.llm.spend_budgets: %w", err)
	}
	log.Info("llm spend budgets on", "budgets", len(budgets), "adr", "ADR-2112")
	return m, nil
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
