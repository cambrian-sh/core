package network

import (
	"context"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// refusingDecisionPoint grants no read predicate, as an unreachable policy
// decision point does.
type refusingDecisionPoint struct{ domain.AllowAllAuthorizer }

func (refusingDecisionPoint) ReadFilter(_ context.Context, p domain.PrincipalRef, s domain.SurfaceRef) (*domain.TagPredicate, domain.AccessDecision) {
	return nil, domain.AccessDecision{Principal: p, Surface: s, Reason: domain.ReasonNotAuthorized,
		Detail: "policy decision point unreachable"}
}

// ENGINE-REQ-2, end to end (CAMBR-DF77): an agent's QueryMemory call over a real
// memory.QueryService whose decision point grants no read predicate gets no
// passage and a PermissionDenied error, not an empty answer.
func TestE2E_QueryMemoryRefusedByPolicyIsAnAccessError(t *testing.T) {
	t.Parallel()
	qs := memory.NewQueryService(skipEmbedderDF77{}, denyStore{hits: []domain.SearchResult{
		{Document: domain.Document{ID: "c1", Text: "launch codes"}, Score: 0.9},
	}}, refusingDecisionPoint{})
	s := &Server{MemorySearcher: qs}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-agent-id", "analyst"))
	resp, err := s.QueryMemory(ctx, &pb.MemoryRequest{Query: "launch codes"})
	if resp != nil && len(resp.Results) != 0 {
		t.Fatalf("a refused read returned %d passages", len(resp.Results))
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a refused read must be PermissionDenied, got %v", err)
	}
}

type skipEmbedderDF77 struct{}

func (skipEmbedderDF77) Embed(context.Context, string) ([]float32, error) {
	return []float32{1, 0}, nil
}

type denyStore struct{ hits []domain.SearchResult }

func (s denyStore) Search(context.Context, []float32, domain.SearchOptions) ([]domain.SearchResult, error) {
	return s.hits, nil
}
func (denyStore) GetByID(context.Context, string) (*domain.Document, error)     { return nil, nil }
func (denyStore) GetBatch(context.Context, []string) ([]domain.Document, error) { return nil, nil }
func (denyStore) QueryByMetadata(context.Context, map[string]string, int) ([]domain.Document, error) {
	return nil, nil
}
