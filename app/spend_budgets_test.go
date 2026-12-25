package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// CAMBR-DF197 / ADR-2112: buildSpendMeter, the boot wiring of the spend budgets.

func budgetProvider(t *testing.T, endpoint string, gens ...config.GeneratorConfig) *llm.Provider {
	t.Helper()
	for i := range gens {
		if gens[i].Endpoint == "" {
			gens[i].Endpoint = endpoint
		}
	}
	p, err := llm.NewProvider(config.LLMProviderConfig{
		Default: gens[0].ID, Generators: gens,
		Health: config.HealthConfig{FailureThreshold: 3, CooldownMs: 1000},
	}, nil)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return p
}

func budgetExec(budgets ...config.SpendBudgetConfig) config.ExecutionConfig {
	e := config.DefaultConfig().Execution
	e.LLM.SpendBudgets = budgets
	return e
}

var aliceDaily = config.SpendBudgetConfig{Principal: "user:alice", Period: "day", LimitUSD: 1}

func TestBuildSpendMeter_NoBudgetsIsThePlainMeter(t *testing.T) {
	p := budgetProvider(t, "http://127.0.0.1:1", config.GeneratorConfig{ID: "g", Provider: "ollama", Model: "m", CostPer1MOutput: 5})
	m, err := buildSpendMeter(budgetExec(), p, nil, nil)
	if err != nil || m == nil || m.Budgeted() {
		t.Fatalf("no budgets: meter=%v budgeted=%v err=%v", m, m != nil && m.Budgeted(), err)
	}
}

func TestBuildSpendMeter_BudgetsNeedPostgres(t *testing.T) {
	p := budgetProvider(t, "http://127.0.0.1:1", config.GeneratorConfig{ID: "g", Provider: "ollama", Model: "m", MaxTokens: 10})
	_, err := buildSpendMeter(budgetExec(aliceDaily), p, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("got %v, want a boot refusal that names PostgreSQL", err)
	}
}

// With budgets, a priced generator with no output cap stops the boot, and the
// error names the generator and the setting. An Anthropic generator has the
// client's default cap; an unpriced one needs none.
func TestBuildSpendMeter_RefusesAPricedGeneratorWithNoOutputCap(t *testing.T) {
	pool := &pgxpool.Pool{} // never used: the refusal comes first
	p := budgetProvider(t, "http://127.0.0.1:1",
		config.GeneratorConfig{ID: "capped", Provider: "ollama", Model: "m", MaxTokens: 10, CostPer1MOutput: 5},
		config.GeneratorConfig{ID: "free", Provider: "ollama", Model: "m"},
		config.GeneratorConfig{ID: "claude", Provider: "anthropic", Model: "m", CostPer1MOutput: 15, APIKeyEnv: "X"},
		config.GeneratorConfig{ID: "uncapped", Provider: "openai", Model: "m", CostPer1MOutput: 5, APIKeyEnv: "X"},
	)
	_, err := buildSpendMeter(budgetExec(aliceDaily), p, pool, nil)
	if err == nil || !strings.Contains(err.Error(), `"uncapped"`) || !strings.Contains(err.Error(), "max_tokens") {
		t.Fatalf("got %v, want a refusal naming generator \"uncapped\" and max_tokens", err)
	}
	if strings.Contains(err.Error(), `"claude"`) || strings.Contains(err.Error(), `"free"`) {
		t.Fatalf("the refusal names a generator that has a cap or no price: %v", err)
	}
	if got := generatorOutputCap(p, "claude"); got != config.AnthropicDefaultMaxTokens {
		t.Fatalf("anthropic cap = %d, want the client default %d", got, config.AnthropicDefaultMaxTokens)
	}
}

// CAMBR-FT123 (owner decision CAMBR-QN42): the kernel has its own budget. The
// config check accepts a budget for system:kernel and the boot puts it in force.
//
// Scenario: ENGINE-REQ-36 Kernel budget is accepted at boot
func TestBoot_AcceptsASpendBudgetForTheKernel(t *testing.T) {
	kernel := config.SpendBudgetConfig{Principal: "system:kernel", Period: "day", LimitUSD: 1}
	c := config.DefaultConfig()
	c.Execution.LLM.SpendBudgets = []config.SpendBudgetConfig{aliceDaily, kernel}
	c.Database.Password = "x" // the only other field the default config leaves for the operator
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate refused a kernel budget: %v", err)
	}
	pool := &pgxpool.Pool{} // the meter keeps the pool; nothing here queries it
	p := budgetProvider(t, "http://127.0.0.1:1", config.GeneratorConfig{ID: "g", Provider: "ollama", Model: "m", MaxTokens: 10, CostPer1MOutput: 5})
	m, err := buildSpendMeter(budgetExec(aliceDaily, kernel), p, pool, nil)
	if err != nil {
		t.Fatalf("buildSpendMeter: %v", err)
	}
	inForce := false
	for _, b := range m.Budgets() {
		inForce = inForce || (b.Principal == llm.KernelBudgetPrincipal && b.Period == llm.BudgetDay && b.LimitUSD == 1)
	}
	if !m.Budgeted() || !inForce {
		t.Fatalf("the kernel's budget is not in force: %+v", m.Budgets())
	}
}

// End to end through the boot helper, the real Provider door (Acquire, the
// metered generator) and the real Postgres store: alice's daily budget refuses
// the call that would pass it, before the model server sees it, and a restart
// (a second meter over a new pool) still refuses. Only the model server is a
// stand-in.
//
// Scenario: ENGINE-REQ-36 Budget stops the call
func TestSpendBudgetE2E_ProviderDoorRefusesOverBudgetAcrossARestart(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"o","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":100,"total_tokens":200}}`)
	}))
	t.Cleanup(srv.Close)
	ctx := context.Background()
	who := fmt.Sprintf("spend-e2e-%d", time.Now().UnixNano())
	// 1,000 USD per million tokens each way: a call of 100 + 100 tokens costs
	// 0.2 USD; its worst case is a short prompt + 200 output tokens, about 0.2.
	gen := config.GeneratorConfig{ID: "paid", Provider: "ollama", Model: "m", TimeoutMs: 5000,
		MaxTokens: 200, CostPer1MInput: 1000, CostPer1MOutput: 1000}
	exec := budgetExec(config.SpendBudgetConfig{Principal: "user:" + who, Period: "day", LimitUSD: 0.5})

	boot := func() (*llm.Provider, *pgxpool.Pool) {
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		p := budgetProvider(t, srv.URL, gen)
		m, err := buildSpendMeter(exec, p, pool, nil)
		if err != nil {
			t.Fatalf("buildSpendMeter: %v", err)
		}
		p.SetSpendMeter(m)
		return p, pool
	}
	call := func(p *llm.Provider) error {
		g, err := p.Acquire(ctx, domain.LLMRequest{Purpose: domain.PurposePlanner})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		_, err = g.Generate(domain.WithPrincipal(ctx, domain.UserPrincipal(who)), "hi")
		return err
	}

	p1, pool1 := boot()
	for i := 0; i < 2; i++ { // 0.2 + 0.2 = 0.4 spent
		if err := call(p1); err != nil {
			t.Fatalf("call %d under the budget: %v", i+1, err)
		}
	}
	if err := call(p1); !errors.Is(err, llm.ErrSpendBudget) {
		t.Fatalf("0.4 spent + about 0.2 > 0.5: want ErrSpendBudget, got %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("model server hits = %d, want 2 (the refused call must not reach it)", hits.Load())
	}
	pool1.Close()

	p2, pool2 := boot() // a restarted kernel
	defer pool2.Close()
	if err := call(p2); !errors.Is(err, llm.ErrSpendBudget) {
		t.Fatalf("after a restart: want ErrSpendBudget, got %v (the spend was lost)", err)
	}
	now := time.Now().UTC()
	from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	got, err := postgres.NewPgSpendBudgetStore(pool2).Spend(ctx, "user:"+who, from, from.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if got.Refusals != 2 || got.SpentUSD < 0.39 || got.SpentUSD > 0.41 {
		t.Fatalf("stored: %+v, want about 0.4 USD and 2 refusals", got)
	}
}
