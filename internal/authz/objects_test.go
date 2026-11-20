package authz

import (
	"context"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

type fakeObjects struct{ got *domain.TagPredicate }

func (f *fakeObjects) List(_ context.Context, scope *domain.TagPredicate, _ domain.ObjectsQuery) (domain.ObjectsResult, error) {
	f.got = scope
	return domain.ObjectsResult{}, nil
}

func (f *fakeObjects) Get(_ context.Context, scope *domain.TagPredicate, _, _ string) (domain.ObjectView, error) {
	f.got = scope
	return domain.ObjectView{}, nil
}

func (f *fakeObjects) GetAsOf(_ context.Context, scope *domain.TagPredicate, _, _ string, _ domain.ObjectAsOf) (domain.ObjectView, error) {
	f.got = scope
	return domain.ObjectView{}, nil
}

func (f *fakeObjects) Series(_ context.Context, scope *domain.TagPredicate, _ domain.ObjectSeriesRequest) (domain.ObjectSeriesResult, error) {
	f.got = scope
	return domain.ObjectSeriesResult{}, nil
}

func (f *fakeObjects) Batch(_ context.Context, scope *domain.TagPredicate, _ domain.ObjectsBatchRequest) (domain.ObjectsBatchResult, error) {
	f.got = scope
	return domain.ObjectsBatchResult{}, nil
}

// ListObjects and GetObject run AS a principal: the predicate comes from the
// authorizer, never from the caller, and no predicate fails closed before the
// store is reached.
func TestScopedObjects_ResolvesScopeAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	f := &fakeObjects{}
	s := ScopedObjects(nil, f, nil)
	if _, err := s.ListObjects(ctx, domain.SystemPrincipal, domain.ObjectsQuery{}); err != nil || f.got == nil {
		t.Fatalf("allow-all list: predicate %v, err %v", f.got, err)
	}
	f.got = nil
	if _, err := s.GetObject(ctx, domain.SystemPrincipal, "", "x/1"); err != nil || f.got == nil {
		t.Fatalf("allow-all get: predicate %v, err %v", f.got, err)
	}
	f.got = nil
	denied := ScopedObjects(denyAll{}, f, nil)
	if _, err := denied.ListObjects(ctx, domain.AgentPrincipal("a"), domain.ObjectsQuery{}); !errors.Is(err, domain.ErrQueryDenied) || f.got != nil {
		t.Fatalf("denied list reached the store (%v) or was not refused: %v", f.got, err)
	}
	if _, err := denied.GetObject(ctx, domain.AgentPrincipal("a"), "", "x/1"); !errors.Is(err, domain.ErrQueryDenied) || f.got != nil {
		t.Fatalf("denied get reached the store (%v) or was not refused: %v", f.got, err)
	}

	// The as-of reads (ADR-0161 D6) resolve the predicate the same way.
	asOf := domain.ObjectAsOf{View: domain.ObjectViewObserved}
	for name, call := range map[string]func(domain.Objects, domain.PrincipalRef) error{
		"get as of": func(o domain.Objects, p domain.PrincipalRef) error {
			_, err := o.GetObjectAsOf(ctx, p, "", "x/1", asOf)
			return err
		},
		"series": func(o domain.Objects, p domain.PrincipalRef) error {
			_, err := o.ReadSeries(ctx, p, domain.ObjectSeriesRequest{})
			return err
		},
		"batch": func(o domain.Objects, p domain.PrincipalRef) error {
			_, err := o.BatchAsOf(ctx, p, domain.ObjectsBatchRequest{})
			return err
		},
	} {
		f.got = nil
		if err := call(s, domain.SystemPrincipal); err != nil || f.got == nil {
			t.Fatalf("allow-all %s: predicate %v, err %v", name, f.got, err)
		}
		f.got = nil
		if err := call(denied, domain.AgentPrincipal("a")); !errors.Is(err, domain.ErrQueryDenied) || f.got != nil {
			t.Fatalf("denied %s reached the store (%v) or was not refused: %v", name, f.got, err)
		}
	}
}
