package chat

import (
	"context"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/metadata"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/substrate/network"
)

// twoPassageMemory answers every search with the same two passages.
type twoPassageMemory struct{}

func (twoPassageMemory) Search(context.Context, string, string) ([]domain.SearchResult, error) {
	return []domain.SearchResult{
		{Score: 0.9, Document: domain.Document{ID: "chunk-leave-1", Text: "Annual leave is 25 working days.",
			Metadata: map[string]interface{}{"tags": []string{"hr"}, "document_id": "doc-handbook"}}},
		{Score: 0.8, Document: domain.Document{ID: "chunk-leave-2", Text: "Unused leave carries over until 31 March.",
			Metadata: map[string]interface{}{"tags": []string{"hr"}, "document_id": "doc-handbook"}}},
	}, nil
}

func (twoPassageMemory) SearchProcedures(context.Context, string, string) ([]domain.SearchResult, error) {
	return nil, nil
}

// recallingAgent is the chat worker: it searches memory on its turn lease through
// the agent-plane QueryMemory RPC, as the SDK does, and answers from the passages.
type recallingAgent struct{ srv *network.Server }

func (a recallingAgent) Dispatch(_ context.Context, h *domain.Handoff) (*domain.Handoff, error) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"x-agent-id", "chat_agent", "x-lease-id", h.Context["_session_token_id"]))
	resp, err := a.srv.QueryMemory(ctx, &pb.MemoryRequest{Query: "annual leave"})
	if err != nil {
		return nil, err
	}
	var parts []string
	for _, r := range resp.GetResults() {
		parts = append(parts, r.GetText())
	}
	return &domain.Handoff{Payload: &domain.Payload{Data: []byte(strings.Join(parts, " "))}}, nil
}

// Scenario: ENGINE-REQ-7 Run has steps and citations
// Given an agent answers a question from two memory passages
// When the run ends
// Then the ledger lists each step and cites the two passages
//
// Real path: the chat TurnService, the real LLM gateway's turn lease and the
// agent-plane QueryMemory RPC, which records the recall in the run ledger. Memory
// and the ledger store are in-memory.
func TestAcceptance_EngineReq7_RunHasStepsAndCitations(t *testing.T) {
	gw := newGateway()
	ledger := &memLedger{}
	srv := &network.Server{LLMGateway: gw, MemorySearcher: twoPassageMemory{},
		Ledger: &network.LedgerAccess{Writer: ledger, Reader: ledger}}
	svc := inflightService(t, gw, recallingAgent{srv: srv})
	svc.SetLedger(ledger, ledger)

	reply, err := svc.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "How much annual leave do I have?"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Content, "25 working days") || !strings.Contains(reply.Content, "31 March") {
		t.Fatalf("the reply does not answer from the two passages: %q", reply.Content)
	}

	msgs, _ := svc.store.ListMessages(context.Background(), "c1", 0, 0)
	turn := ""
	for _, m := range msgs {
		if m.Role == domain.MessageRoleUser {
			turn = m.ID
		}
	}
	var steps []domain.LedgerEntry
	ledger.mu.Lock()
	for _, e := range ledger.entries {
		if e.ConversationID == "c1" && e.TurnID == turn {
			steps = append(steps, e)
		}
	}
	ledger.mu.Unlock()
	recalled := slices.IndexFunc(steps, func(e domain.LedgerEntry) bool { return e.ToolName == domain.RecallToolName })
	if recalled < 0 {
		t.Fatalf("the run's ledger lists no memory step: %+v", steps)
	}
	for _, chunk := range []string{"chunk-leave-1", "chunk-leave-2"} {
		if !slices.Contains(steps[recalled].SourceRefs, chunk) {
			t.Errorf("the recall step does not cite %s: %v", chunk, steps[recalled].SourceRefs)
		}
		if !slices.Contains(reply.SourceRefs, chunk) {
			t.Errorf("the reply does not cite %s: %v", chunk, reply.SourceRefs)
		}
	}
}
