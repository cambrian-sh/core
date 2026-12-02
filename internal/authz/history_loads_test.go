package authz

import (
	"context"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

type fakeHistoryLoads struct{ got *domain.TagPredicate }

func (f *fakeHistoryLoads) HistoryLoads(_ context.Context, scope *domain.TagPredicate, _ domain.ObjectHistoryLoadQuery) ([]domain.ObjectHistoryLoad, error) {
	f.got = scope
	return []domain.ObjectHistoryLoad{{Source: "s", Property: "p", Values: 1}}, nil
}

// ENG-3359: the history-load read runs AS a principal, its predicate from the
// authorizer; no predicate fails closed before the store is reached, and a
// missing part is refused at construction.
func TestScopedHistoryLoads_ResolvesScopeAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	f := &fakeHistoryLoads{}
	s, err := ScopedHistoryLoads(domain.AllowAllAuthorizer{}, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.HistoryLoads(ctx, domain.SystemPrincipal, domain.ObjectHistoryLoadQuery{}); err != nil || f.got == nil || len(got) != 1 {
		t.Fatalf("allow-all: predicate %v, %v, err %v", f.got, got, err)
	}
	f.got = nil
	denied, err := ScopedHistoryLoads(denyAll{}, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := denied.HistoryLoads(ctx, domain.AgentPrincipal("a"), domain.ObjectHistoryLoadQuery{}); !errors.Is(err, domain.ErrQueryDenied) || f.got != nil {
		t.Fatalf("denied read reached the store (%v) or was not refused: %v", f.got, err)
	}
	if _, err := ScopedHistoryLoads(nil, f, nil); err == nil {
		t.Fatal("a seam without an authorizer was built")
	}
	if _, err := ScopedHistoryLoads(domain.AllowAllAuthorizer{}, nil, nil); err == nil {
		t.Fatal("a seam without a reader was built")
	}
}
