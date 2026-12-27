package network

import (
	"context"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

// CAMBR-TK355: ENGINE-REQ-1, scenario "No grant, no resource" (ENGINE PRD):
//
//	Given an agent with no grant for memory of the HR area, no grant for
//	send_email and a spend ceiling of 0 tokens left
//	When it reads HR memory, calls send_email and asks for a completion
//	Then all three are refused and each refusal is in the ledger
//
// The scenario test runs the three parts as subtests, so it fails when any one
// refusal or any one ledger entry is missing:
//   - memory: TestAcceptance_EngineReq1_RefusedMemoryReadIsInTheLedger
//     (QueryMemory, engine_req1_acceptance_test.go, CAMBR-DF317)
//   - tool: TestAcceptance_EngineReq1_UngrantedToolIsRefusedAndInTheLedger
//     (ExecuteTool, below; the ledger write is CAMBR-DF76's)
//   - compute: TestAcceptance_EngineReq1_CompletionPastTheCeilingIsRefusedAndInTheLedger
//     (GenerateViaModelStream, engine_req1_compute_test.go, CAMBR-DF318)
//
// "The ledger" is the run ledger the agent-plane server writes (LedgerAccess).

// Scenario: ENGINE-REQ-1 No grant, no resource
func TestAcceptance_EngineReq1_NoGrantNoResource(t *testing.T) {
	t.Parallel()
	t.Run("memory", TestAcceptance_EngineReq1_RefusedMemoryReadIsInTheLedger)
	t.Run("tool", TestAcceptance_EngineReq1_UngrantedToolIsRefusedAndInTheLedger)
	t.Run("compute", TestAcceptance_EngineReq1_CompletionPastTheCeilingIsRefusedAndInTheLedger)
}

// Tool part: the agent holds no grant for send_email. The call is refused, the
// tool never runs, and the run ledger holds the refusal with its reason.
func TestAcceptance_EngineReq1_UngrantedToolIsRefusedAndInTheLedger(t *testing.T) {
	t.Parallel()
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "send_email", Effects: []domain.ToolEffect{domain.EffectWrite, domain.EffectEgressSend}})
	ran := false
	handler := toolHandlerFunc(func(context.Context, domain.ToolCall) ([]byte, error) {
		ran = true
		return []byte(`{"sent":true}`), nil
	})
	led := &req1Ledger{}
	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{
		Registry: reg, Grants: domain.NewInMemoryGrantsStore(), Authz: domain.AllowAllAuthorizer{},
	}, domain.ToolExecutor{Handler: handler, Ledger: led, InlineThreshold: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{ToolExecutor: te, Ledger: &LedgerAccess{Writer: led, Reader: memLedgerReader{}}}

	resp, err := srv.ExecuteTool(ctxWithAgentID("agent-hr"), &pb.ExecuteToolRequest{
		ToolName: "send_email", ArgsJson: `{"to":"x@example.test"}`,
	})
	if err != nil {
		t.Fatalf("ExecuteTool: %v", err)
	}
	if !resp.GetDenied() || ran {
		t.Fatalf("send_email without a grant must be refused and not run: %+v (ran %v)", resp, ran)
	}
	if !led.holdsRefusal(resp.GetDenyReason()) {
		t.Fatalf("the refusal of send_email is not in the run ledger (%d records)", len(led.recs))
	}
}
