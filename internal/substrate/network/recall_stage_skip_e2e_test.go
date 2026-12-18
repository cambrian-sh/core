package network

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/memory"
	"google.golang.org/grpc/metadata"
)

type skipEmbedder struct{}

func (skipEmbedder) Embed(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil }

type skipStore struct{ hits []domain.SearchResult }

func (s skipStore) Search(context.Context, []float32, domain.SearchOptions) ([]domain.SearchResult, error) {
	return s.hits, nil
}
func (skipStore) GetByID(context.Context, string) (*domain.Document, error)     { return nil, nil }
func (skipStore) GetBatch(context.Context, []string) ([]domain.Document, error) { return nil, nil }
func (skipStore) QueryByMetadata(context.Context, map[string]string, int) ([]domain.Document, error) {
	return nil, nil
}

type downReranker struct{}

func (downReranker) Rerank(context.Context, string, []string) ([]float64, error) {
	return nil, errors.New("reranker agent not running")
}

// ENGINE-REQ-45, end to end (CAMBR-DF203): an agent's QueryMemory call runs the
// real memory.QueryService with its reranker down. The recall answers from the
// dense stage, and the recall's run-ledger entry names the skipped rerank.
func TestE2E_RerankerDownRecallAnswersAndTheLedgerNotesTheSkip(t *testing.T) {
	t.Parallel()
	qs := memory.NewQueryService(skipEmbedder{}, skipStore{hits: []domain.SearchResult{
		{Document: domain.Document{ID: "c1", Text: "alpha"}, Score: 0.8},
		{Document: domain.Document{ID: "c2", Text: "bravo"}, Score: 0.6},
	}}, nil)
	qs.EnableReranker(downReranker{}, 0, 0.5)
	w := &capturingLedgerWriter{}
	s := &Server{
		MemorySearcher: qs,
		Ledger:         &LedgerAccess{Writer: w, Reader: memLedgerReader{}},
		LLMGateway:     &stubLeaseResolver{leaseID: "lease-turn", binding: domain.LeaseBinding{AgentID: "chat_agent", ConversationID: "conv-1"}},
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-agent-id", "chat_agent", "x-lease-id", "lease-turn"))
	resp, err := s.QueryMemory(ctx, &pb.MemoryRequest{Query: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("recall must answer without the reranker, got %d results", len(resp.Results))
	}
	if len(w.recs) != 1 {
		t.Fatalf("want one recall entry, got %d", len(w.recs))
	}
	var body recallEntryBody
	if err := json.Unmarshal(w.recs[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(body.SkippedStages, domain.RetrievalStageRerank) {
		t.Fatalf("the recall entry does not note the skipped rerank: %s", w.recs[0].Body)
	}
}
