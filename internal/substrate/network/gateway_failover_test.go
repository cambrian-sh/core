package network

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
)

// failingProvider is a stand-in provider endpoint that answers every
// completion with a server error. It counts the requests it saw.
func failingProvider(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hits.Add(1)
		http.Error(w, `{"error":{"message":"provider down"}}`, http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// ENGINE-REQ-37: the engine shall switch to the next configured provider when
// one provider fails, without losing the request.
//
// Given providers A and B and provider A returns errors
// When an agent asks for a completion
// Then provider B answers and the ledger names provider B
//
// Real path: the agent-stream gateway (SubstrateLLMGateway.StreamChunks under
// a step lease) over the real llm.Provider. A is the step's model; B is the
// configured default model, next on the step's chain, and marked equivalent
// to A (llm_provider.equivalent_generators). The lease's
// model record and the session spend ledger name the generator that served
// the call. Only the two provider endpoints are stand-ins.
//
// Scenario: ENGINE-REQ-37 Failover keeps the request
func TestGatewayE2E_FailoverToNextProviderKeepsTheRequest(t *testing.T) {
	t.Parallel()
	srvA, hitsA := failingProvider(t)
	srvB, hitsB := localOllama(t, "answer-from-provider-b", 30, 10)
	provider, err := llm.NewProvider(config.LLMProviderConfig{
		Default: "provider-a",
		Generators: []config.GeneratorConfig{
			{ID: "provider-a", Provider: "ollama", Model: "llama3", Endpoint: srvA.URL, TimeoutMs: 5000},
			{ID: "provider-b", Provider: "ollama", Model: "llama3", Endpoint: srvB.URL, TimeoutMs: 5000},
		},
		EquivalentGenerators: [][]string{{"provider-a", "provider-b"}},
		Health:               config.HealthConfig{FailureThreshold: 3, CooldownMs: 1000},
	}, nil)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	meter := llm.NewSpendMeter(0, provider.Ledger(), nil)
	provider.SetSpendMeter(meter)
	gw := NewLLMGateway(config.DefaultConfig().Execution, meter)
	gw.SetStepModels(provider)
	// The step's chain: A is the step's model, B the configured default after it.
	gw.SetDefaultModelID("llm:provider-b")

	ctx := context.Background()
	lease, err := gw.Acquire(ctx, domain.StepAllocation{Winner: domain.AgentDefinition{ID: "llm:provider-a"}}, 4096, time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	gw.BindLease(lease, domain.LeaseBinding{SessionID: "ses-failover", AgentID: "analyst"})

	out := make(chan domain.StreamChunk, 16)
	if err := gw.StreamChunks(ctx, lease, domain.UserPrompt("what is the stock level?"), out); err != nil {
		t.Fatalf("completion with provider A down: the request was lost: %v", err)
	}
	close(out)
	var text strings.Builder
	for c := range out {
		text.WriteString(c.Text)
	}
	if hitsA.Load() == 0 {
		t.Fatalf("provider A was never tried, so nothing failed over")
	}
	if hitsB.Load() != 1 {
		t.Fatalf("provider B hits = %d, want 1", hitsB.Load())
	}
	if !strings.Contains(text.String(), "answer-from-provider-b") {
		t.Fatalf("the reply did not come from provider B: %q", text.String())
	}

	// The record of the step names provider B as the generator that served it.
	st := gw.GetBudgetLeaseState(lease)
	if st == nil {
		t.Fatalf("no lease state for %s", lease)
	}
	var served []string
	for _, m := range st.Models {
		served = append(served, m.Generator)
	}
	if len(served) != 1 || served[0] != "provider-b" {
		t.Fatalf("lease model record = %v, want only provider-b", served)
	}
	if got := meter.Session("ses-failover").Models; got["provider-b"] != 1 || got["provider-a"] != 0 {
		t.Fatalf("session spend ledger models = %v, want provider-b once", got)
	}
}
