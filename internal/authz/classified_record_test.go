package authz

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// fixedReadAuthorizer hands every principal the same read predicate.
type fixedReadAuthorizer struct {
	domain.AllowAllAuthorizer
	pred *domain.TagPredicate
}

func (a fixedReadAuthorizer) ReadFilter(context.Context, domain.PrincipalRef, domain.SurfaceRef) (*domain.TagPredicate, domain.AccessDecision) {
	return a.pred, domain.AccessDecision{}
}

// The seam resolves the predicate from the authorizer (never from the caller),
// applies the row fence to the record's tags, and fails closed without a
// predicate.
func TestMayReadClassified_ResolvesScopeAppliesFenceFailsClosed(t *testing.T) {
	ctx := context.Background()
	p := domain.PrincipalRef{Kind: domain.PrincipalUser, ID: "ayse"}

	if !MayReadClassifiedFunc(nil, nil)(ctx, p, []string{"payroll"}) {
		t.Fatal("OSS default (allow-all) refused a classified record")
	}
	if MayReadClassifiedFunc(denyAll{}, nil)(ctx, p, nil) {
		t.Fatal("a principal with no read predicate read a record")
	}
	noPayroll := fixedReadAuthorizer{pred: &domain.TagPredicate{ForbiddenTags: []string{"payroll"}}}
	may := MayReadClassifiedFunc(noPayroll, nil)
	if may(ctx, p, []string{"quality", "payroll"}) {
		t.Fatal("a record tagged payroll was readable under a predicate forbidding payroll")
	}
	if !may(ctx, p, []string{"quality"}) {
		t.Fatal("a record tagged quality was refused under a predicate forbidding only payroll")
	}
	needPayroll := MayReadClassifiedFunc(fixedReadAuthorizer{pred: &domain.TagPredicate{RequiredTags: []string{"payroll"}}}, nil)
	if !needPayroll(ctx, p, []string{"payroll"}) || needPayroll(ctx, p, []string{"quality"}) {
		t.Fatal("RequiredTags not applied to the record's classification")
	}
}
