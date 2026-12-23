package authz

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// fixedRead gives every principal the same read predicate.
type fixedRead struct {
	domain.AllowAllAuthorizer
	pred *domain.TagPredicate
}

func (f fixedRead) ReadFilter(_ context.Context, p domain.PrincipalRef, s domain.SurfaceRef) (*domain.TagPredicate, domain.AccessDecision) {
	return f.pred, domain.AccessDecision{Principal: p, Surface: s}
}

// CAMBR-TK327, ADR-2110: a read limited to scope tags admits only rows that
// carry them, and never a row the principal's own predicate refused.
func TestRequireTags_OnlyNarrows(t *testing.T) {
	preds := map[string]*domain.TagPredicate{
		"system":      {Bypass: true, Owners: []string{"o1"}},
		"maintenance": {Bypass: true, AllOwners: true},
		"any-of":      {AnyOfClauses: [][]string{{"r:north", "r:south"}}},
		"forbidden":   {ForbiddenTags: []string{"cls:restricted"}},
		"required":    {RequiredTags: []string{"r:north"}},
	}
	rows := [][]string{
		{"r:north"}, {"r:south"}, {"r:north", "cls:restricted"}, {"r:global"}, {},
		{"r:north", "owner:o1"}, {"r:north", "owner:o2"}, {"r:south", "owner:o1"},
	}
	for name, p := range preds {
		before := *p
		n, err := RequireTags(p, []string{"r:north"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n.Bypass || n.AllOwners || n.LedgerRuns != nil || !slices.Contains(n.RequiredTags, "r:north") {
			t.Errorf("%s: narrowed predicate %+v", name, n)
		}
		if p.Bypass != before.Bypass || len(p.RequiredTags) != len(before.RequiredTags) {
			t.Errorf("%s: the input predicate changed: %+v", name, p)
		}
		for _, tags := range rows {
			got, was := n.Allows(tags), p.Allows(tags)
			if got && !was {
				t.Errorf("%s: row %v admitted after narrowing but not before", name, tags)
			}
			if got && !slices.Contains(tags, "r:north") {
				t.Errorf("%s: row %v outside the area admitted", name, tags)
			}
		}
	}
	// A row of the area that the predicate admitted stays admitted.
	if n, _ := RequireTags(preds["any-of"], []string{"r:north"}); !n.Allows([]string{"r:north"}) {
		t.Error("an admitted row of the area was dropped")
	}
}

func TestRequireTags_OwnRowsAndRefusals(t *testing.T) {
	p := &domain.TagPredicate{RequiredTags: []string{"r:x"}, Owners: []string{"o1"},
		OwnRows: &domain.TagPredicate{Owners: []string{"o1"}}}
	n, err := RequireTags(p, []string{"r:north", "r:x"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(n.RequiredTags, []string{"r:x", "r:north"}) {
		t.Errorf("required tags %v", n.RequiredTags)
	}
	if n.OwnRows == nil || !slices.Contains(n.OwnRows.RequiredTags, "r:north") || p.OwnRows.RequiredTags != nil {
		t.Errorf("own-rows exemption not narrowed, or the input changed: %+v / %+v", n.OwnRows, p.OwnRows)
	}
	if same, _ := RequireTags(p, nil); same != p {
		t.Error("no tags changed the predicate")
	}
	if _, err := RequireTags(p, []string{"r:north", " "}); !errors.Is(err, domain.ErrObjectsInvalid) {
		t.Errorf("an empty tag: %v", err)
	}
}

// The seam narrows the principal's own predicate before the store reads, and
// refuses a bad tag before the store is reached.
func TestScopedObjects_BatchAsOfRequireTags(t *testing.T) {
	ctx := context.Background()
	f := &fakeObjects{}
	s := ScopedObjects(fixedRead{pred: &domain.TagPredicate{AnyOfClauses: [][]string{{"r:north", "r:south"}}}}, f, nil)
	if _, err := s.BatchAsOf(ctx, domain.AgentPrincipal("a"), domain.ObjectsBatchRequest{RequireTags: []string{"r:north"}}); err != nil {
		t.Fatal(err)
	}
	if f.got == nil || !slices.Contains(f.got.RequiredTags, "r:north") || !f.got.Allows([]string{"r:north"}) || f.got.Allows([]string{"r:south"}) {
		t.Fatalf("store got %+v", f.got)
	}
	f.got = nil
	if _, err := s.BatchAsOf(ctx, domain.AgentPrincipal("a"), domain.ObjectsBatchRequest{RequireTags: []string{""}}); !errors.Is(err, domain.ErrObjectsInvalid) || f.got != nil {
		t.Fatalf("an empty tag reached the store (%v): %v", f.got, err)
	}
	// Without tags the predicate reaches the store unchanged.
	if _, err := s.BatchAsOf(ctx, domain.AgentPrincipal("a"), domain.ObjectsBatchRequest{}); err != nil || len(f.got.RequiredTags) != 0 {
		t.Fatalf("unlimited read: %+v, %v", f.got, err)
	}
}
