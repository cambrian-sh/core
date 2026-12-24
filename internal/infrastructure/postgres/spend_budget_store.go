package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// PgSpendBudgetStore is the durable domain.SpendBudgetStore over the
// 0100_llm_spend_by_day table (ADR-2112; owner decision CAMBR-QN41: the spend
// is kept in the database, so a restart does not reset a budget). Schema comes
// from the migration runner; this adapter never creates tables. Each write is
// one upsert that adds to the day's row, so concurrent calls never lose an
// amount.
type PgSpendBudgetStore struct {
	pool *pgxpool.Pool
}

var _ domain.SpendBudgetStore = (*PgSpendBudgetStore)(nil)

// NewPgSpendBudgetStore wraps the shared pool.
func NewPgSpendBudgetStore(pool *pgxpool.Pool) *PgSpendBudgetStore {
	return &PgSpendBudgetStore{pool: pool}
}

// utcDay is the UTC calendar day of t, as the DATE column stores it.
func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// AddSpend adds usd to the principal's row for the UTC day of at.
func (s *PgSpendBudgetStore) AddSpend(ctx context.Context, principal string, at time.Time, usd float64) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO llm_spend_by_day (principal, day, spent_usd) VALUES ($1, $2, $3)
		ON CONFLICT (principal, day) DO UPDATE
		SET spent_usd = llm_spend_by_day.spent_usd + EXCLUDED.spent_usd, updated_at = now()`,
		principal, utcDay(at), usd)
	if err != nil {
		return fmt.Errorf("llm spend: add %.6f USD for %s: %w", usd, principal, err)
	}
	return nil
}

// AddRefusal counts one refused call on the principal's row for the UTC day of at.
func (s *PgSpendBudgetStore) AddRefusal(ctx context.Context, principal string, at time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO llm_spend_by_day (principal, day, refusals) VALUES ($1, $2, 1)
		ON CONFLICT (principal, day) DO UPDATE
		SET refusals = llm_spend_by_day.refusals + 1, updated_at = now()`,
		principal, utcDay(at))
	if err != nil {
		return fmt.Errorf("llm spend: count a refusal for %s: %w", principal, err)
	}
	return nil
}

// Spend sums the principal's rows over the UTC days d with from <= d < to.
func (s *PgSpendBudgetStore) Spend(ctx context.Context, principal string, from, to time.Time) (domain.PrincipalSpend, error) {
	var out domain.PrincipalSpend
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(spent_usd), 0), COALESCE(SUM(refusals), 0)::int
		FROM llm_spend_by_day WHERE principal = $1 AND day >= $2 AND day < $3`,
		principal, utcDay(from), utcDay(to)).Scan(&out.SpentUSD, &out.Refusals)
	if err != nil {
		return domain.PrincipalSpend{}, fmt.Errorf("llm spend: read the spend of %s: %w", principal, err)
	}
	return out, nil
}
