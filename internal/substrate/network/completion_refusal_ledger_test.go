package network

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/ledger"
)

// CAMBR-DF318, through the real classified ledger writer (ledger.Recorder) and
// enforced reader, as kernel.NewLedgerStack assembles them: the entry is the
// pseudo-tool model_completion under the caller's lease provenance, its body is
// the refusal reason only, and the prompt is not in it.
func TestRefusedCompletion_IsARecordedLedgerEntryWithTheReasonOnly(t *testing.T) {
	t.Parallel()
	gw, lease, _ := exhaustedGateway(t)
	raw := &memLedgerStore{rows: map[string]domain.LedgerEntry{}}
	srv := &Server{LLMGateway: gw, Ledger: &LedgerAccess{
		Writer: ledger.NewRecorder(raw, nil, ledger.RecorderConfig{}),
		Reader: authz.NewEnforcingLedger(raw, nil),
	}}
	const prompt = "summarise the salary file of Jane Doe"
	err := srv.GenerateViaModelStream(&pb.GenerateStreamRequest{LeaseId: string(lease), Prompt: prompt}, &streamRecorder{ctx: agentHRCtx(lease)})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("want ResourceExhausted, got %v", err)
	}
	if len(raw.rows) != 1 {
		t.Fatalf("want one ledger entry, got %d", len(raw.rows))
	}
	for _, e := range raw.rows {
		if e.Kind != domain.LedgerToolResult || e.ToolName != domain.CompletionToolName ||
			e.ConversationID != "conv-hr" || e.TurnID != "msg-1" {
			t.Fatalf("entry = %+v", e)
		}
		var body map[string]string
		if err := json.Unmarshal(e.Body, &body); err != nil || len(body) != 1 || !strings.Contains(body["refused"], "ceiling") {
			t.Fatalf("body = %s (%v)", e.Body, err)
		}
		if strings.Contains(string(e.Body), "Jane Doe") {
			t.Fatalf("the prompt reached the ledger: %s", e.Body)
		}
	}
}

// CAMBR-DF318: the tool-calling completion path records the same refusal.
func TestRefusedCompletion_ToolTurnIsInTheLedger(t *testing.T) {
	t.Parallel()
	gw, lease, hits := exhaustedGateway(t)
	led := &computeLedger{}
	srv := &Server{LLMGateway: gw, Ledger: &LedgerAccess{Writer: led, Reader: memLedgerReader{}}}
	_, err := srv.GenerateWithTools(agentHRCtx(lease), &pb.GenerateWithToolsRequest{LeaseId: string(lease), Prompt: "q"})
	if status.Code(err) != codes.ResourceExhausted || hits.Load() != 0 {
		t.Fatalf("want ResourceExhausted before the model, got %v (hits %d)", err, hits.Load())
	}
	if len(led.recs) != 1 || led.recs[0].ToolName != domain.CompletionToolName {
		t.Fatalf("records = %+v", led.recs)
	}
}

// CAMBR-DF318: the ledger is bookkeeping. A failed write leaves the refusal and
// its code as they are; a caller without a kernel lease places no entry.
func TestRefusedCompletion_LedgerFailureOrNoLeaseKeepsTheRefusal(t *testing.T) {
	t.Parallel()
	gw, lease, _ := exhaustedGateway(t)
	failing := &computeLedger{failWith: errors.New("ledger down")}
	srv := &Server{LLMGateway: gw, Ledger: &LedgerAccess{Writer: failing, Reader: memLedgerReader{}}}
	err := srv.GenerateViaModelStream(&pb.GenerateStreamRequest{LeaseId: string(lease), Prompt: "q"}, &streamRecorder{ctx: agentHRCtx(lease)})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a failed ledger write changed the refusal: %v", err)
	}

	led := &computeLedger{}
	srv.Ledger = &LedgerAccess{Writer: led, Reader: memLedgerReader{}}
	srv.recordCompletionRefusal(agentHRCtx("lease-forged"), "lease-forged", llm.ErrSpendCeiling)
	if len(led.recs) != 0 {
		t.Fatalf("a lease the kernel did not issue placed %d entries", len(led.recs))
	}
	// A fault that is not a spend refusal is not recorded.
	srv.recordCompletionRefusal(agentHRCtx(lease), lease, errors.New("provider unreachable"))
	if len(led.recs) != 0 {
		t.Fatalf("a non-refusal error placed %d entries", len(led.recs))
	}
}
