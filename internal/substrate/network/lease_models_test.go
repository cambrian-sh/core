package network

import (
	"context"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// factsModels serves streams from one generator id and names its facts.
type factsModels struct {
	StepModels
	id, model, reported string
	sampling            domain.Level
	ignored             []string
}

func (f *factsModels) StreamOn(_ context.Context, _ []string, _ domain.GenerateRequest) (<-chan domain.StreamChunk, string, error) {
	ch := make(chan domain.StreamChunk, 2)
	ch <- domain.StreamChunk{Text: "ok"}
	ch <- domain.StreamChunk{IsFinal: true, Response: &domain.GenerateResponse{Text: "ok", Model: f.reported, Ignored: f.ignored}}
	close(ch)
	return ch, f.id, nil
}

func (f *factsModels) GeneratorFacts(id string) (string, domain.Capabilities, bool) {
	if id != f.id {
		return "", domain.Capabilities{}, false
	}
	return f.model, domain.Capabilities{Sampling: f.sampling}, true
}

// ADR-0195 D8: each streamed call records, on its lease, the generator, the
// model the provider reported (else the configured one) and the temperature
// settings applied; the record a reader gets is a copy.
func TestStreamChunks_RecordsTheModelThatServedTheLease(t *testing.T) {
	t.Parallel()
	gw := newTestGateway(4)
	gw.SetStepModels(&factsModels{id: "claudebox", model: "claude-haiku-5-5", sampling: domain.LevelUnsupported})
	gw.SetDefaultModelID("llm:claudebox")
	lease, err := gw.Acquire(context.Background(), domain.StepAllocation{}, 4096, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		out := make(chan domain.StreamChunk, 8)
		if err := gw.StreamChunks(context.Background(), lease, domain.UserPrompt("hi"), out); err != nil {
			t.Fatal(err)
		}
	}
	got := gw.GetBudgetLeaseState(lease).Models
	if len(got) != 1 || got[0].Generator != "claudebox" || got[0].Model != "claude-haiku-5-5" || got[0].Calls != 2 || !got[0].SamplingUnsupported {
		t.Fatalf("models = %+v", got)
	}
	got[0].Calls = 99
	if gw.GetBudgetLeaseState(lease).Models[0].Calls != 2 {
		t.Fatal("the lease's model record must not be shared with a reader")
	}

	// A temperature sent to a generator that applies it, with the model the
	// provider reported.
	gw.SetStepModels(&factsModels{id: "direct", model: "m-configured", reported: "m-reported", sampling: domain.LevelBestEffort})
	gw.SetDefaultModelID("llm:direct")
	lease2, _ := gw.Acquire(context.Background(), domain.StepAllocation{}, 4096, time.Minute)
	temp := float32(0.2)
	req := domain.UserPrompt("hi")
	req.Options.Temperature = &temp
	if err := gw.StreamChunks(context.Background(), lease2, req, make(chan domain.StreamChunk, 8)); err != nil {
		t.Fatal(err)
	}
	m := gw.GetBudgetLeaseState(lease2).Models
	if len(m) != 1 || m[0].Model != "m-reported" || m[0].TemperatureSent != 1 || m[0].TemperatureIgnored != 0 {
		t.Fatalf("direct models = %+v", m)
	}
}
