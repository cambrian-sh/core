package network

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
)

// CAMBR-DF197 / ADR-2112: the agent door (SubstrateLLMGateway) books a lease's
// model calls to the principal the kernel bound at dispatch and refuses a call
// that would pass that principal's budget. Real path: the gateway's StreamChunks
// over the real llm.Provider with an "ollama" generator, metered by the real
// SpendMeter with a budget. Only the model server and the spend store are
// stand-ins (the Postgres store has its own test).

type daySpendStore struct {
	mu       sync.Mutex
	spent    map[string]float64
	refusals map[string]int
}

func newDaySpendStore() *daySpendStore {
	return &daySpendStore{spent: map[string]float64{}, refusals: map[string]int{}}
}

func (s *daySpendStore) AddSpend(_ context.Context, p string, _ time.Time, usd float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spent[p] += usd
	return nil
}

func (s *daySpendStore) AddRefusal(_ context.Context, p string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusals[p]++
	return nil
}

func (s *daySpendStore) Spend(_ context.Context, p string, _, _ time.Time) (domain.PrincipalSpend, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return domain.PrincipalSpend{SpentUSD: s.spent[p], Refusals: s.refusals[p]}, nil
}

func budgetGateway(t *testing.T, srvURL string, store domain.SpendBudgetStore, budgets ...llm.PrincipalBudget) *SubstrateLLMGateway {
	t.Helper()
	// 1 USD per 1,000 tokens each way; output cap 100 tokens.
	provider, err := llm.NewProvider(config.LLMProviderConfig{
		Default: "local",
		Generators: []config.GeneratorConfig{{
			ID: "local", Provider: "ollama", Model: "llama3", Endpoint: srvURL, TimeoutMs: 5000,
			MaxTokens: 100, CostPer1MInput: 1000, CostPer1MOutput: 1000,
		}},
		Health: config.HealthConfig{FailureThreshold: 3, CooldownMs: 1000},
	}, nil)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	meter, err := llm.NewBudgetedSpendMeter(0, provider.Ledger(), nil, llm.SpendBudgets{
		Budgets:   budgets,
		Store:     store,
		OutputCap: func(string) int { return 100 },
	})
	if err != nil {
		t.Fatalf("NewBudgetedSpendMeter: %v", err)
	}
	provider.SetSpendMeter(meter)
	gw := NewLLMGateway(config.DefaultConfig().Execution, meter)
	gw.SetStepModels(provider)
	return gw
}

func streamOnce(gw *SubstrateLLMGateway, lease domain.LeaseID, prompt string) error {
	out := make(chan domain.StreamChunk, 16)
	err := gw.StreamChunks(context.Background(), lease, domain.UserPrompt(prompt), out)
	close(out)
	for range out {
	}
	return err
}

// Scenario: ENGINE-REQ-36 Budget stops the agent's call
func TestGatewayE2E_PrincipalBudgetStopsTheAgentsCall(t *testing.T) {
	t.Parallel()
	srv, hits := localOllama(t, "answer", 80, 40) // 120 tokens: 0.12 USD
	store := newDaySpendStore()
	gw := budgetGateway(t, srv.URL, store, llm.PrincipalBudget{Principal: "user:alice", Period: llm.BudgetDay, LimitUSD: 0.30})

	lease, err := gw.Acquire(context.Background(), domain.StepAllocation{Winner: domain.AgentDefinition{ID: "llm:local"}}, 100_000, time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	gw.BindLease(lease, domain.LeaseBinding{SessionID: "ses-a", AgentID: "analyst", Principal: domain.UserPrincipal("alice")})

	// Each call's worst case is about 0.1 USD (a short prompt + 100 output tokens).
	// It really costs 0.12 (the stand-in reports 80 + 40). Two fit in 0.30.
	for i := 0; i < 2; i++ {
		if err := streamOnce(gw, lease, "how much stock?"); err != nil {
			t.Fatalf("call %d under the budget: %v", i+1, err)
		}
	}
	if got := store.spent["user:alice"]; math.Abs(got-0.24) > 1e-9 {
		t.Fatalf("alice's booked spend = %v, want 0.24 (two calls at the provider's usage)", got)
	}
	// 0.24 spent + about 0.1 worst case > 0.30: refused before the model.
	err = streamOnce(gw, lease, "and next week?")
	if !errors.Is(err, llm.ErrSpendBudget) {
		t.Fatalf("the call past the budget: want ErrSpendBudget, got %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("a refused call reached the model server: %d hits", hits.Load())
	}
	if store.refusals["user:alice"] != 1 {
		t.Fatalf("refusals counted = %d, want 1", store.refusals["user:alice"])
	}
}

// A lease bound to another person is not limited by alice's budget, and a
// lease with no principal is the kernel's (owner decision CAMBR-QN42). The
// kernel has no budget here, so its calls are counted and run: the kernel is
// far past what any budget would allow, and its call still runs. A budget for
// the kernel refuses them (CAMBR-FT123, llm.TestKernelBudget_*).
func TestGateway_BudgetFollowsTheLeasePrincipal(t *testing.T) {
	t.Parallel()
	srv, _ := localOllama(t, "answer", 80, 40)
	store := newDaySpendStore()
	store.spent["user:alice"] = 100                // alice is far over
	store.spent[llm.KernelBudgetPrincipal] = 1_000 // the kernel has spent a lot
	gw := budgetGateway(t, srv.URL, store,
		llm.PrincipalBudget{Principal: "user:alice", Period: llm.BudgetDay, LimitUSD: 1})
	acquire := func(b domain.LeaseBinding) domain.LeaseID {
		lease, err := gw.Acquire(context.Background(), domain.StepAllocation{Winner: domain.AgentDefinition{ID: "llm:local"}}, 100_000, time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		gw.BindLease(lease, b)
		return lease
	}
	bob := acquire(domain.LeaseBinding{SessionID: "ses-b", Principal: domain.UserPrincipal("bob")})
	if err := streamOnce(gw, bob, "hello"); err != nil {
		t.Fatalf("bob has no budget: %v", err)
	}
	if store.spent["user:bob"] <= 0 {
		t.Fatal("bob's call was not booked to bob")
	}
	// A lease with no bound principal and no principal in ctx is the kernel's:
	// booked to the kernel, never refused.
	nobody := acquire(domain.LeaseBinding{SessionID: "ses-k"})
	if err := streamOnce(gw, nobody, "hello"); err != nil {
		t.Fatalf("a kernel call was refused: %v", err)
	}
	if store.spent[llm.KernelBudgetPrincipal] <= 1_000 {
		t.Fatal("the kernel's call was not booked to the kernel")
	}
	if store.refusals[llm.KernelBudgetPrincipal] != 0 {
		t.Fatalf("kernel refusals = %d, want 0", store.refusals[llm.KernelBudgetPrincipal])
	}
	// alice's lease is still refused: her budget holds while the kernel's runs.
	alice := acquire(domain.LeaseBinding{SessionID: "ses-a", Principal: domain.UserPrincipal("alice")})
	if err := streamOnce(gw, alice, "hello"); !errors.Is(err, llm.ErrSpendBudget) {
		t.Fatalf("alice past her budget: want ErrSpendBudget, got %v", err)
	}
}
