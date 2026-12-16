package network

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
)

// localOllama is a stand-in Ollama server: it serves only Ollama's
// OpenAI-compatible route (/v1/chat/completions) and answers a streamed reply
// with provider usage on a trailing chunk. It counts the requests it saw.
func localOllama(t *testing.T, text string, prompt, completion int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"o","object":"chat.completion.chunk","created":1,"model":"llama3","choices":[{"index":0,"delta":{"content":"`+text+`"},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"o","object":"chat.completion.chunk","created":1,"model":"llama3","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"o","object":"chat.completion.chunk","created":1,"model":"llama3","choices":[],"usage":{"prompt_tokens":`+strconv.Itoa(prompt)+`,"completion_tokens":`+strconv.Itoa(completion)+`,"total_tokens":`+strconv.Itoa(prompt+completion)+`}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// Acceptance: "Given an Ollama provider configured and a session ceiling,
// When an agent asks for a completion, Then the gateway answers from Ollama,
// meters the call, and refuses the call that would pass the ceiling."
//
// Real path: the agent-stream gateway (SubstrateLLMGateway.StreamChunks under a
// step lease) over the real llm.Provider with a generator of provider type
// "ollama", metered by the real SpendMeter with a 100-token session ceiling.
// Only the Ollama server is a stand-in.
// Scenario: ENGINE-REQ-13 Local model through the gateway
func TestGatewayE2E_LocalOllamaModelIsMeteredAndCeilingRefuses(t *testing.T) {
	t.Parallel()
	srv, hits := localOllama(t, "answer-from-local-model", 80, 40)
	provider, err := llm.NewProvider(config.LLMProviderConfig{
		Default: "local",
		Generators: []config.GeneratorConfig{{
			ID: "local", Provider: "ollama", Model: "llama3", Endpoint: srv.URL, TimeoutMs: 5000,
		}},
		Health: config.HealthConfig{FailureThreshold: 3, CooldownMs: 1000},
	}, nil)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	const ceiling = 100
	meter := llm.NewSpendMeter(ceiling, provider.Ledger(), nil)
	provider.SetSpendMeter(meter)
	gw := NewLLMGateway(config.DefaultConfig().Execution, meter)
	gw.SetStepModels(provider)

	ctx := context.Background()
	lease, err := gw.Acquire(ctx, domain.StepAllocation{Winner: domain.AgentDefinition{ID: "llm:local"}}, 4096, time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	gw.BindLease(lease, domain.LeaseBinding{SessionID: "ses-local", AgentID: "analyst"})

	// First completion: answered by the local model and metered.
	out := make(chan domain.StreamChunk, 16)
	if err := gw.StreamChunks(ctx, lease, domain.UserPrompt("what is the stock level?"), out); err != nil {
		t.Fatalf("first completion under the ceiling: %v", err)
	}
	close(out)
	var text strings.Builder
	for c := range out {
		text.WriteString(c.Text)
	}
	if !strings.Contains(text.String(), "answer-from-local-model") {
		t.Fatalf("the reply did not come from the Ollama server: %q", text.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("Ollama hits = %d, want 1", hits.Load())
	}
	got := meter.Session("ses-local")
	if got.Calls != 1 || got.InputTokens != 80 || got.OutputTokens != 40 {
		t.Fatalf("the call was not metered from the provider's usage: %+v", got)
	}

	// Second completion: 120 tokens used against a 100-token ceiling, so the
	// gateway refuses it before the model is asked.
	out2 := make(chan domain.StreamChunk, 16)
	err = gw.StreamChunks(ctx, lease, domain.UserPrompt("and next week?"), out2)
	if !errors.Is(err, llm.ErrSpendCeiling) {
		t.Fatalf("the call past the ceiling: want ErrSpendCeiling, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("a refused call reached the Ollama server: %d hits", hits.Load())
	}
}
