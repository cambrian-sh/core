package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
)

// scopedRecall stands in for the recall pass read as a principal: like
// MatchesFor, it resolves the principal's predicate from the same authorizer
// and keeps only the rows it admits, and records each call.
type scopedRecall struct {
	auth    domain.Authorizer
	docs    []domain.Document
	gotCtx  context.Context
	queries []string
	who     []domain.PrincipalRef
}

func (s *scopedRecall) MatchesFor(ctx context.Context, p domain.PrincipalRef, query string) ([]domain.SearchResult, error) {
	s.gotCtx = ctx
	s.queries, s.who = append(s.queries, query), append(s.who, p)
	pred, _ := s.auth.ReadFilter(ctx, p, domain.SurfaceFromContext(ctx))
	if pred == nil {
		return nil, nil
	}
	var out []domain.SearchResult
	for _, d := range s.docs {
		if pred.Allows(authz.DocTags(&d)) {
			out = append(out, domain.SearchResult{Document: d, Score: 0.9})
		}
	}
	return out, nil
}

// grantAuthorizer grants each principal id a fixed predicate; others none.
type grantAuthorizer struct {
	domain.AllowAllAuthorizer
	grants map[string]*domain.TagPredicate
}

func (g grantAuthorizer) ReadFilter(_ context.Context, p domain.PrincipalRef, _ domain.SurfaceRef) (*domain.TagPredicate, domain.AccessDecision) {
	if pred, ok := g.grants[p.ID]; ok {
		return pred, domain.AccessDecision{Allowed: true}
	}
	return nil, domain.AccessDecision{Reason: domain.ReasonNoPrincipal}
}

func memorySearchRig(t *testing.T) (*kernelMemorySearch, *scopedRecall) {
	t.Helper()
	auth := grantAuthorizer{grants: map[string]*domain.TagPredicate{
		"ana": {ForbiddenTags: []string{"secret"}},
		"bob": {},
	}}
	recall := &scopedRecall{auth: auth, docs: []domain.Document{
		{ID: "open-1", Text: "catalyst trial, open", Metadata: map[string]interface{}{"tags": []string{"ops"}}},
		{ID: "secret-1", Text: "catalyst trial, restricted", Summary: "restricted trial", Metadata: map[string]interface{}{"tags": []string{"ops", "secret"}}},
	}}
	ms, err := newKernelMemorySearch(recall, auth)
	if err != nil {
		t.Fatal(err)
	}
	return ms, recall
}

func hitIDs(hs []domain.MemoryHit) []string {
	var out []string
	for _, h := range hs {
		out = append(out, h.ID)
	}
	return out
}

// ADR-0182 gate U9: two principals, one store — each sees only what its read
// predicate admits, and the predicate travels on both channels (AGENTS.md
// §2.4), so a by-id follow-up under the same context is scoped the same way.
func TestMemorySearch_EachPrincipalSeesOnlyItsScope(t *testing.T) {
	ms, raw := memorySearchRig(t)
	ctx := context.Background()
	ana, err := ms.Search(ctx, domain.UserPrincipal("ana"), domain.MemorySearchQuery{Text: "catalyst trial"})
	if err != nil {
		t.Fatal(err)
	}
	if got := hitIDs(ana); len(got) != 1 || got[0] != "open-1" {
		t.Fatalf("ana saw %v, want only open-1", got)
	}
	if raw.who[0] != domain.UserPrincipal("ana") {
		t.Fatalf("the recall pass read as %v", raw.who[0])
	}
	if p := domain.PrincipalFromContext(raw.gotCtx); p.ID != "ana" {
		t.Fatalf("the principal is not on the context: %+v", p)
	}
	bob, err := ms.Search(ctx, domain.UserPrincipal("bob"), domain.MemorySearchQuery{Text: "catalyst trial", TopK: 5})
	if err != nil {
		t.Fatal(err)
	}
	if got := hitIDs(bob); len(got) != 2 || bob[1].Text != "restricted trial" {
		t.Fatalf("bob saw %v, want both rows with the summary as surface", bob)
	}
	if one, _ := ms.Search(ctx, domain.UserPrincipal("bob"), domain.MemorySearchQuery{Text: "catalyst trial", TopK: 1}); len(one) != 1 {
		t.Fatalf("top_k 1 returned %d hits", len(one))
	}
	if raw.queries[0] != "catalyst trial" {
		t.Fatalf("queries %v", raw.queries)
	}
	before := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := ms.Search(ctx, domain.UserPrincipal("bob"), domain.MemorySearchQuery{Text: "x", Before: before}); err != nil {
		t.Fatal(err)
	}
	if et, ok := domain.EventTimeQueryFromContext(raw.gotCtx); !ok || !et.EventBefore.Equal(before) {
		t.Fatalf("the before bound did not reach the recall pass: %+v", et)
	}
}

// Fail closed: a zero principal, a principal with no read predicate and the
// system principal without a grant are refused; nothing reads the store.
func TestMemorySearch_RefusesWithoutAResolvedScope(t *testing.T) {
	ms, raw := memorySearchRig(t)
	ctx := context.Background()
	for name, p := range map[string]domain.PrincipalRef{
		"zero":     {},
		"no grant": domain.UserPrincipal("carol"),
		"system":   domain.SystemPrincipal,
	} {
		raw.gotCtx = nil
		if _, err := ms.Search(ctx, p, domain.MemorySearchQuery{Text: "catalyst"}); !errors.Is(err, domain.ErrQueryDenied) {
			t.Errorf("%s: %v, want ErrQueryDenied", name, err)
		}
		if raw.gotCtx != nil {
			t.Errorf("%s: the store was read", name)
		}
	}
	for name, q := range map[string]domain.MemorySearchQuery{
		"empty":    {Text: "  "},
		"top_k":    {Text: "x", TopK: domain.MaxMemorySearchTopK + 1},
		"negative": {Text: "x", TopK: -1},
	} {
		if _, err := ms.Search(ctx, domain.UserPrincipal("bob"), q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// AGENTS.md §2.3: the seam cannot be built without its recall pass or its
// decision point.
func TestMemorySearch_ConstructionNeedsEveryPart(t *testing.T) {
	if ms, err := newKernelMemorySearch(nil, grantAuthorizer{}); err == nil || ms != nil {
		t.Error("built without the recall pass")
	}
	if ms, err := newKernelMemorySearch(&scopedRecall{}, nil); err == nil || ms != nil {
		t.Error("built without the authorizer")
	}
	var b kernelBuild
	if b.memorySearchSeam() != nil {
		t.Error("an unbuilt seam is offered to plugins")
	}
}
