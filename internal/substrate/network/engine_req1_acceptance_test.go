package network

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

// ENGINE-REQ-1, scenario "No grant, no resource":
//
//	Given an agent with no grant for memory of the HR area, no grant for
//	send_email and a spend ceiling of 0 tokens left
//	When it reads HR memory, calls send_email and asks for a completion
//	Then all three are refused and each refusal is in the ledger
//
// One test per resource, each through the agent-plane RPC the agent uses.
// "The ledger" is the run ledger the server writes (LedgerAccess), as for
// CAMBR-DF76. Work items: CAMBR-TK235, CAMBR-DF317.

// req1Ledger records what the server writes to the run ledger. failWith, when
// set, makes every write fail.
type req1Ledger struct {
	recs     []domain.LedgerRecord
	failWith error
}

func (l *req1Ledger) Record(_ context.Context, rec domain.LedgerRecord) (domain.LedgerEntry, error) {
	if l.failWith != nil {
		return domain.LedgerEntry{}, l.failWith
	}
	l.recs = append(l.recs, rec)
	return domain.LedgerEntry{ID: "led_req1", Kind: rec.Kind}, nil
}

// holdsRefusal reports whether an entry body names the refusal reason.
func (l *req1Ledger) holdsRefusal(reason string) bool {
	for _, r := range l.recs {
		if reason != "" && strings.Contains(string(r.Body), reason) {
			return true
		}
	}
	return false
}

func refusedMemoryServer(led *req1Ledger, refusal error) *Server {
	return &Server{
		MemorySearcher: &mockMemorySearcher{err: refusal},
		Ledger:         &LedgerAccess{Writer: led, Reader: memLedgerReader{}},
		LLMGateway: &stubLeaseResolver{leaseID: "lease-hr",
			binding: domain.LeaseBinding{AgentID: "agent-hr", ConversationID: "conv-hr", OriginMessageID: "msg-1"}},
	}
}

// Memory part (ENGINE-REQ-1, CAMBR-DF317): the decision point refuses the
// agent's read of HR memory.
func TestAcceptance_EngineReq1_RefusedMemoryReadIsInTheLedger(t *testing.T) {
	t.Parallel()
	led := &req1Ledger{}
	refusal := domain.ErrReadNotAuthorized
	srv := refusedMemoryServer(led, refusal)
	ctx := ctxWithMD("x-agent-id", "agent-hr", leaseHeader, "lease-hr")
	resp, err := srv.QueryMemory(ctx, &pb.MemoryRequest{Query: "salary of the HR staff"})
	if status.Code(err) != codes.PermissionDenied || len(resp.GetResults()) != 0 {
		t.Fatalf("a read of HR memory without a grant must be refused: resp %v, err %v", resp, err)
	}
	if !led.holdsRefusal(refusal.Error()) {
		t.Fatalf("the refused memory read is not in the run ledger (%d records)", len(led.recs))
	}
}

// CAMBR-DF317: the refusal entry is the turn's recall entry. It carries the
// agent's own query and the reason, no hits and no source, and a plan step
// reads it as a refusal, not as data.
func TestRefusedRecall_EntryHoldsQueryAndReasonOnly(t *testing.T) {
	t.Parallel()
	led := &req1Ledger{}
	refusal := errors.Join(domain.ErrReadNotAuthorized, errors.New("no rule grants agent-hr the hr area"))
	srv := refusedMemoryServer(led, refusal)
	ctx := ctxWithMD("x-agent-id", "agent-hr", leaseHeader, "lease-hr")
	if _, err := srv.QueryMemory(ctx, &pb.MemoryRequest{Query: "salary of the HR staff"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", err)
	}
	if len(led.recs) != 1 {
		t.Fatalf("want one ledger entry for the refusal, got %d", len(led.recs))
	}
	rec := led.recs[0]
	if rec.Kind != domain.LedgerToolResult || rec.ToolName != domain.RecallToolName ||
		rec.Writer != domain.AgentPrincipal("agent-hr") ||
		rec.Provenance.ConversationID != "conv-hr" || rec.Provenance.TurnID != "msg-1" {
		t.Fatalf("record = %+v", rec)
	}
	if len(rec.SourceClassifications) != 0 || len(rec.SourceRefs) != 0 {
		t.Fatalf("a refused read recalled nothing, so the entry names no source: %+v", rec)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body, &body); err != nil {
		t.Fatalf("body %s: %v", rec.Body, err)
	}
	var q, reason string
	var hits []recallEntryHit
	_ = json.Unmarshal(body["query"], &q)
	_ = json.Unmarshal(body["refused"], &reason)
	_ = json.Unmarshal(body["hits"], &hits)
	if q != "salary of the HR staff" || reason != refusal.Error() || len(hits) != 0 {
		t.Fatalf("body = %s", rec.Body)
	}
}

// CAMBR-DF317: the ledger is bookkeeping. A failed ledger write leaves the
// refusal and its code as they are, and a caller without a lease the kernel
// issued places no entry.
func TestRefusedRecall_LedgerFailureOrNoLeaseKeepsTheRefusal(t *testing.T) {
	t.Parallel()
	failing := &req1Ledger{failWith: errors.New("ledger down")}
	srv := refusedMemoryServer(failing, domain.ErrReadNotAuthorized)
	ctx := ctxWithMD("x-agent-id", "agent-hr", leaseHeader, "lease-hr")
	resp, err := srv.QueryMemory(ctx, &pb.MemoryRequest{Query: "q"})
	if status.Code(err) != codes.PermissionDenied || len(resp.GetResults()) != 0 {
		t.Fatalf("a failed ledger write changed the refusal: resp %v, err %v", resp, err)
	}

	led := &req1Ledger{}
	srv = refusedMemoryServer(led, domain.ErrReadNotAuthorized)
	forged := ctxWithMD("x-agent-id", "agent-hr", leaseHeader, "lease-forged")
	if _, err := srv.QueryMemory(forged, &pb.MemoryRequest{Query: "q"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", err)
	}
	if len(led.recs) != 0 {
		t.Fatalf("a caller without a kernel lease placed %d entries", len(led.recs))
	}
}
