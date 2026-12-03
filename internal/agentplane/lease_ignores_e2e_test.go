package agentplane

import (
	"context"
	"testing"
	"time"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/substrate/network"

	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

// ADR-0195 D8 (amendment 1), end to end through the real kernel pieces: a lease
// served by a generator declared sampling-unsupported (the claudebox proxy)
// reaches the agent, over gRPC, with "_lease_ignores: temperature" before its
// first model call. A lease on a generator that applies temperature carries no
// key, and a caller's copy of the kernel key never survives.
func TestCallAgent_LeaseIgnoresReachesTheAgentBeforeItsFirstCall(t *testing.T) {
	provider, err := llm.NewProvider(config.LLMProviderConfig{
		Default: "direct",
		Generators: []config.GeneratorConfig{
			{ID: "direct", Provider: "openai", Model: "m-direct", Endpoint: "http://127.0.0.1:1", TimeoutMs: 1000},
			{ID: "claudebox", Provider: "openai", Model: "claude-haiku-5-5", Endpoint: "http://127.0.0.1:1", TimeoutMs: 1000,
				RequestCapabilities: map[string]string{"sampling": "unsupported"}},
		},
		Health: config.HealthConfig{FailureThreshold: 5, CooldownMs: 60000},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	gw := network.NewLLMGateway(config.ExecutionConfig{
		Session: config.SessionConfig{SessionTokenTTLMultiplier: 5.0},
		LLM:     config.LLMConfig{LLMGatewayMaxConcurrency: 2},
	}, llm.NewSpendMeter(0, nil, nil))
	gw.SetStepModels(provider)
	gw.SetDefaultModelID("llm:direct")
	gw.SetAgentModelPreference(func(agent string) string {
		if agent == "study-agent" {
			return "claudebox"
		}
		return ""
	})

	lis := bufconn.Listen(1 << 16)
	srv := grpc.NewServer()
	agent := &metadataAgent{}
	pb.RegisterAgentServiceServer(srv, agent)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	tr := New(&dedicatedDialer{lis: lis})
	tr.LeaseOptions = gw

	call := func(agentID string, extra map[string]string) map[string]string {
		t.Helper()
		lease, err := gw.Acquire(context.Background(), domain.StepAllocation{}, 4096, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		in := &domain.Handoff{Payload: &domain.Payload{Data: []byte("hi")},
			Context: map[string]string{"_session_token_id": string(lease)}}
		for k, v := range extra {
			in.Context[k] = v
		}
		before := len(in.Context)
		if _, err := tr.CallAgent(domain.WithDedicatedInstance(context.Background()), agentID, in, ""); err != nil {
			t.Fatalf("CallAgent: %v", err)
		}
		if len(in.Context) != before {
			t.Errorf("the caller's handoff was mutated: %v", in.Context)
		}
		agent.mu.Lock()
		defer agent.mu.Unlock()
		return agent.got
	}

	if got := call("study-agent", nil); got[domain.HandoffKeyLeaseIgnores] != "temperature" {
		t.Errorf("study agent on the proxy received %v, want %s=temperature", got, domain.HandoffKeyLeaseIgnores)
	}
	if got := call("other-agent", map[string]string{domain.HandoffKeyLeaseIgnores: "temperature"}); got[domain.HandoffKeyLeaseIgnores] != "" {
		t.Errorf("an agent on a generator that applies temperature received %v; the caller's key must not survive", got)
	}
}
