package objects_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
)

// readAs gives every principal one fixed read predicate.
type readAs struct {
	domain.AllowAllAuthorizer
	pred *domain.TagPredicate
}

func (r readAs) ReadFilter(_ context.Context, p domain.PrincipalRef, s domain.SurfaceRef) (*domain.TagPredicate, domain.AccessDecision) {
	return r.pred, domain.AccessDecision{Principal: p, Surface: s}
}

// CAMBR-TK327 (ADR-2110, owner answer CAMBR-QN33): a batched as-of read
// limited to one area's scope tag returns only that area's rows, through the
// enforcing seam and the real SQL push-down. A principal who cannot read the
// area gets nothing from it, a store call that skips the seam is refused, and
// the page token and the citation carry the limit.
func TestPg_BatchAsOf_RequireTagsLimitsTheReadToOneArea(t *testing.T) {
	e := newLPEnv(t, "lptest-requiretags")
	e.seedEvidence("rt-")
	e.mustObserve("lporder/o1", "status", txt("open"), 0, fixtureEvidenceID("rt-north"), "n1")
	e.mustObserve("lporder/o2", "status", txt("held"), 0, fixtureEvidenceID("rt-south"), "s1")
	at := time.Now().UTC().Add(time.Hour)
	pairs := []domain.ObjectAsOfPair{{EntityID: "lporder/o1", At: at}, {EntityID: "lporder/o2", At: at}}
	req := func(tags ...string) domain.ObjectsBatchRequest {
		return domain.ObjectsBatchRequest{Namespace: e.ns, View: domain.ObjectViewObserved, Pairs: pairs, RequireTags: tags}
	}
	found := func(res domain.ObjectsBatchResult) []string {
		var out []string
		for _, it := range res.Items {
			if it.Found && len(it.Properties) > 0 {
				out = append(out, it.EntityID)
			}
		}
		return out
	}

	both := authz.ScopedObjects(readAs{pred: &domain.TagPredicate{AnyOfClauses: [][]string{{"r:north", "r:south"}}}}, e.reader, nil)
	all, err := both.BatchAsOf(e.ctx, domain.AgentPrincipal("analyst"), req())
	if err != nil {
		t.Fatal(err)
	}
	if got := found(all); !slices.Equal(got, []string{"lporder/o1", "lporder/o2"}) {
		t.Fatalf("unlimited read found %v, want both orders", got)
	}

	ctx, cites := domain.WithReadCitations(e.ctx)
	north, err := both.BatchAsOf(ctx, domain.AgentPrincipal("analyst"), req("r:north"))
	if err != nil {
		t.Fatal(err)
	}
	if got := found(north); !slices.Equal(got, []string{"lporder/o1"}) {
		t.Fatalf("read limited to r:north found %v, want only the north order", got)
	}
	if cs := cites.Citations(); len(cs) != 1 || !slices.Equal(cs[0].RequireTags, []string{"r:north"}) {
		t.Fatalf("citation does not carry the limit: %+v", cs)
	}

	// The system scope is limited too.
	system := authz.ScopedObjects(readAs{pred: domain.ScopeSystem}, e.reader, nil)
	if res, err := system.BatchAsOf(e.ctx, domain.SystemPrincipal, req("r:south")); err != nil || !slices.Equal(found(res), []string{"lporder/o2"}) {
		t.Fatalf("system read limited to r:south: %v, %v", found(res), err)
	}

	// Never wider: a principal who reads only the south area gets nothing
	// from the north area.
	southOnly := authz.ScopedObjects(readAs{pred: &domain.TagPredicate{AnyOfClauses: [][]string{{"r:south"}}}}, e.reader, nil)
	if res, err := southOnly.BatchAsOf(e.ctx, domain.AgentPrincipal("analyst"), req("r:north")); err != nil || len(found(res)) != 0 {
		t.Fatalf("a south-only reader limited to r:north: %v, %v", found(res), err)
	}

	// The store refuses a limit its scope does not carry: a caller that
	// skips the seam fails closed.
	if _, err := e.reader.Batch(e.ctx, domain.ScopeMaintenance, req("r:north")); !errors.Is(err, domain.ErrObjectsInvalid) {
		t.Fatalf("store read with an un-narrowed scope: %v, want ErrObjectsInvalid", err)
	}

	// The page token is bound to the limit.
	paged := req("r:north")
	paged.PageSize = 1
	first, err := both.BatchAsOf(e.ctx, domain.AgentPrincipal("analyst"), paged)
	if err != nil || first.NextPageToken == "" {
		t.Fatalf("first page: token %q, %v", first.NextPageToken, err)
	}
	other := req("r:south")
	other.PageSize, other.PageToken = 1, first.NextPageToken
	if _, err := both.BatchAsOf(e.ctx, domain.AgentPrincipal("analyst"), other); !errors.Is(err, domain.ErrObjectsInvalid) {
		t.Fatalf("a page token reused with other tags: %v", err)
	}
}
