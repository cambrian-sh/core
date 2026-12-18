package memory

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

type unreachableDecisionPoint struct{ domain.AllowAllAuthorizer }

func (unreachableDecisionPoint) ReadFilter(_ context.Context, p domain.PrincipalRef, s domain.SurfaceRef) (*domain.TagPredicate, domain.AccessDecision) {
	return nil, domain.AccessDecision{Principal: p, Surface: s, Reason: domain.ReasonNotAuthorized,
		Detail: "policy decision point unreachable"}
}

// Scenario: ENGINE-REQ-2 Read fails closed
func TestAcceptance_EngineReq2_ReadFailsClosed(t *testing.T) {
	q := NewQueryService(&fakeEmbedder{}, corpus(), unreachableDecisionPoint{})
	res, err := q.Search(context.Background(), "launch codes", "analyst")
	if len(res) != 0 {
		t.Fatalf("a read with no decision returned %d passages", len(res))
	}
	if err == nil {
		t.Fatal("a read with no decision returned no access error")
	}
}
