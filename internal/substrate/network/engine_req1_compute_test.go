package network

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
)

// ENGINE-REQ-1 "No grant, no resource", compute part (CAMBR-DF318, CAMBR-TK235):
// an agent whose session has 0 tokens left under its spend ceiling asks for a
// completion; the call is refused before the model, and the refusal is in the
// run ledger.

// computeLedger records what the server writes to the run ledger. failWith,
// when set, makes every write fail.
type computeLedger struct {
	recs     []domain.LedgerRecord
	failWith error
}

func (l *computeLedger) Record(_ context.Context, rec domain.LedgerRecord) (domain.LedgerEntry, error) {
	if l.failWith != nil {
		return domain.LedgerEntry{}, l.failWith
	}
	l.recs = append(l.recs, rec)
	return domain.LedgerEntry{ID: "led_compute", Kind: rec.Kind}, nil
}

// exhaustedGateway is the real gateway over the real provider and spend meter,
// with a 100-token session ceiling already spent by session ses-hr. Only the
// Ollama server is a stand-in; hits counts the calls that reached it.
func exhaustedGateway(t *testing.T) (*SubstrateLLMGateway, domain.LeaseID, *atomic.Int32) {
	t.Helper()
	ollama, hits := localOllama(t, "should-not-answer", 10, 10)
	provider, err := llm.NewProvider(config.LLMProviderConfig{
		Default: "local",
		Generators: []config.GeneratorConfig{{
			ID: "local", Provider: "ollama", Model: "llama3", Endpoint: ollama.URL, TimeoutMs: 5000,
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

	lease, err := gw.Acquire(context.Background(), domain.StepAllocation{Winner: domain.AgentDefinition{ID: "llm:local"}}, 4096, time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	gw.BindLease(lease, domain.LeaseBinding{SessionID: "ses-hr", AgentID: "agent-hr", ConversationID: "conv-hr", OriginMessageID: "msg-1"})
	// The session has already spent its whole ceiling: 0 tokens left.
	meter.RecordSession("ses-hr", "agent", "local", llm.TokenUsage{PromptTokens: 60, CompletionTokens: 40, TotalTokens: 100})
	return gw, lease, hits
}

func agentHRCtx(lease domain.LeaseID) context.Context {
	return agentPlaneCtx("agent-hr", "x-agent-id", "agent-hr", leaseHeader, string(lease))
}

func TestAcceptance_EngineReq1_CompletionPastTheCeilingIsRefusedAndInTheLedger(t *testing.T) {
	t.Parallel()
	gw, lease, hits := exhaustedGateway(t)
	led := &computeLedger{}
	srv := &Server{LLMGateway: gw, Ledger: &LedgerAccess{Writer: led, Reader: memLedgerReader{}}}
	rec := &streamRecorder{ctx: agentHRCtx(lease)}
	err := srv.GenerateViaModelStream(&pb.GenerateStreamRequest{LeaseId: string(lease), Prompt: "summarise the HR file"}, rec)
	if status.Code(err) != codes.ResourceExhausted || rec.text.Len() != 0 || hits.Load() != 0 {
		t.Fatalf("a completion with 0 tokens left must be refused before the model: err %v, text %q, model hits %d",
			err, rec.text.String(), hits.Load())
	}
	found := false
	for _, r := range led.recs {
		if strings.Contains(string(r.Body), "ceiling") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the refused completion is not in the run ledger (%d records)", len(led.recs))
	}
}
