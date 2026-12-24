package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// CAMBR-DF197 / ADR-2112: the spend per principal and UTC day, against a real
// migrated Postgres (PG_TEST_DSN; 0100). Each test uses principals of its own,
// so the rows of other runs do not matter.

func newSpendPool(t *testing.T) (*pgxpool.Pool, context.Context, string) {
	t.Helper()
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx, fmt.Sprintf("user:spend-%d", time.Now().UnixNano())
}

func TestPgSpendBudgetStore_AddsByUTCDayAndSumsAWindow(t *testing.T) {
	pool, ctx, who := newSpendPool(t)
	st := NewPgSpendBudgetStore(pool)
	d1 := time.Date(2026, 12, 1, 23, 30, 0, 0, time.UTC)
	d2 := time.Date(2026, 12, 2, 0, 30, 0, 0, time.UTC)
	for _, w := range []struct {
		at  time.Time
		usd float64
	}{{d1, 0.25}, {d1, 0.5}, {d2, 1}} {
		if err := st.AddSpend(ctx, who, w.at, w.usd); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AddRefusal(ctx, who, d2); err != nil {
		t.Fatal(err)
	}
	day1, err := st.Spend(ctx, who, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(day1.SpentUSD-0.75) > 1e-9 || day1.Refusals != 0 {
		t.Fatalf("1 December: %+v, want 0.75 USD and no refusals", day1)
	}
	month, err := st.Spend(ctx, who, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(month.SpentUSD-1.75) > 1e-9 || month.Refusals != 1 {
		t.Fatalf("December: %+v, want 1.75 USD and 1 refusal", month)
	}
}

// Concurrent calls never lose an amount: each write adds in one upsert.
func TestPgSpendBudgetStore_ConcurrentAddsAllCount(t *testing.T) {
	pool, ctx, who := newSpendPool(t)
	st := NewPgSpendBudgetStore(pool)
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := st.AddSpend(ctx, who, at, 0.1); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, err := st.Spend(ctx, who, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(got.SpentUSD-2) > 1e-9 {
		t.Fatalf("20 concurrent adds of 0.1 = %v, want 2", got.SpentUSD)
	}
}

// ADR-2112 confirmation: a restart does not reset a budget. The first meter
// books spend; a new pool, store and meter (a restarted kernel) read it back
// and refuse the call that would pass the budget.
func TestPgSpendBudget_TheCountSurvivesARestart(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	who := fmt.Sprintf("user:restart-%d", time.Now().UnixNano())
	now := time.Now().UTC()
	prices := fixedPriceList{"g1": {0, 1_000_000}} // 1 USD per output token
	newMeter := func(pool *pgxpool.Pool) *llm.SpendMeter {
		m, err := llm.NewBudgetedSpendMeter(0, prices, nil, llm.SpendBudgets{
			Budgets:   []llm.PrincipalBudget{{Principal: who, Period: llm.BudgetDay, LimitUSD: 10}},
			Store:     NewPgSpendBudgetStore(pool),
			OutputCap: func(string) int { return 2 },
			Now:       func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("NewBudgetedSpendMeter: %v", err)
		}
		return m
	}

	before, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	m1 := newMeter(before)
	m1.BookBudget(ctx, who, 9)
	before.Close()

	after, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	m2 := newMeter(after)
	// 9 spent + a worst case of 2 > 10.
	err = m2.AdmitBudget(ctx, who, "chat", []string{"g1"}, 0, 0)
	if !errors.Is(err, llm.ErrSpendBudget) {
		t.Fatalf("after the restart: want ErrSpendBudget, got %v (the spend was not kept)", err)
	}
	from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	got, err := NewPgSpendBudgetStore(after).Spend(ctx, who, from, from.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(got.SpentUSD-9) > 1e-9 || got.Refusals != 1 {
		t.Fatalf("stored after the restart: %+v, want 9 USD and 1 refusal", got)
	}
}

type fixedPriceList map[string][2]float64

func (p fixedPriceList) Cost(id string) (float64, float64, bool) {
	c, ok := p[id]
	return c[0], c[1], ok
}
