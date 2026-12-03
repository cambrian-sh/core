package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
)

// ADR-0195 D8 (ENG-3464), end to end on the kernel side: the model calls an
// agent makes under a plugin-minted lease (the agent_form step's path) go
// through the gateway to the real Provider and adapter, and the lease usage a
// plugin reads before release names each generator, the model the provider
// reported, and whether the temperature asked for was applied. A generator
// declared sampling-unsupported (the claudebox proxy) reports not applied even
// though the agent sent no temperature to it.
func TestKernelLeaseUsage_NamesTheModelsThatServedTheLease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5-served",
 "content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,
 "usage":{"input_tokens":40,"output_tokens":12}}`)
	}))
	t.Cleanup(srv.Close)
	provider, err := llm.NewProvider(config.LLMProviderConfig{
		Default: "direct",
		Generators: []config.GeneratorConfig{
			{ID: "direct", Provider: "anthropic", Model: "claude-direct", Endpoint: srv.URL + "/v1", TimeoutMs: 5000},
			{ID: "claudebox", Provider: "anthropic", Model: "claude-haiku-5-5", Endpoint: srv.URL + "/v1", TimeoutMs: 5000,
				RequestCapabilities: map[string]string{"sampling": "unsupported"}},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	gw := subnetwork.NewLLMGateway(config.DefaultConfig().Execution, llm.NewSpendMeter(0, nil, nil))
	gw.SetStepModels(provider)
	gw.SetDefaultModelID("llm:direct")
	gw.SetAgentModelPreference(func(agent string) string {
		if agent == "study-reviewer" {
			return "claudebox"
		}
		return ""
	})
	temp := float32(0.7)
	withTemp := domain.UserPrompt("review the study")
	withTemp.Options.Temperature = &temp

	run := func(agent string, reqs ...domain.GenerateRequest) []domain.LeaseModelUse {
		t.Helper()
		tok, release, err := acquireKernelLLMToken(context.Background(), gw, agent, 1<<20, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		for _, req := range reqs {
			if _, err := gw.GenerateWithTools(context.Background(), domain.LeaseID(tok), req); err != nil {
				t.Fatalf("%s: %v", agent, err)
			}
		}
		u, ok := kernelLeaseUsage(gw, tok)
		if !ok {
			t.Fatalf("%s: no usage", agent)
		}
		return u.Models
	}

	// The SDK withholds the temperature from the proxy (ENG-3463); one call
	// still sends it, as an older agent would.
	got := run("study-reviewer", domain.UserPrompt("review the study"), withTemp)
	if len(got) != 1 {
		t.Fatalf("models = %+v, want one", got)
	}
	m := got[0]
	if m.Generator != "claudebox" || m.Model != "claude-haiku-5-5-served" || m.Calls != 2 || !m.SamplingUnsupported {
		t.Fatalf("proxy record = %+v", m)
	}
	if a := m.TemperatureApplied(); a == nil || *a {
		t.Fatalf("proxy temperature_applied = %v, want false", a)
	}

	got = run("worker", withTemp)
	if len(got) != 1 || got[0].Generator != "direct" || got[0].Calls != 1 || got[0].SamplingUnsupported {
		t.Fatalf("direct record = %+v", got)
	}
	if a := got[0].TemperatureApplied(); a == nil || !*a {
		t.Fatalf("direct temperature_applied = %v, want true", a)
	}
	if a := run("worker", domain.UserPrompt("x"))[0].TemperatureApplied(); a != nil {
		t.Fatalf("no temperature sent to a generator that could apply one: %v, want absent", *a)
	}
}
