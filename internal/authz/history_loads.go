package authz

import (
	"context"
	"errors"
	"log/slog"

	"github.com/cambrian-sh/core/domain"
)

// HistoryLoadStore is the predicate-taking history-load read
// (objects.Reader.HistoryLoads).
type HistoryLoadStore interface {
	HistoryLoads(ctx context.Context, scope *domain.TagPredicate, q domain.ObjectHistoryLoadQuery) ([]domain.ObjectHistoryLoad, error)
}

// ScopedHistoryLoads is the plugin seam over the history-load read
// (KernelServices.HistoryLoads, ENG-3359): it runs as a principal whose read
// predicate is resolved here, exactly as ScopedObjects resolves it (no
// predicate fails closed). It refuses a missing store or authorizer.
func ScopedHistoryLoads(authorizer domain.Authorizer, store HistoryLoadStore, log *slog.Logger) (domain.ObjectHistoryLoads, error) {
	if authorizer == nil || store == nil {
		return nil, errors.New("authz: the history-load seam needs an authorizer and the reader")
	}
	return scopedHistoryLoads{store: store, authorizer: authorizer, log: log}, nil
}

type scopedHistoryLoads struct {
	store      HistoryLoadStore
	authorizer domain.Authorizer
	log        *slog.Logger
}

func (s scopedHistoryLoads) HistoryLoads(ctx context.Context, principal domain.PrincipalRef, q domain.ObjectHistoryLoadQuery) ([]domain.ObjectHistoryLoad, error) {
	pred, err := readScope(ctx, s.authorizer, principal, s.log, "history loads")
	if err != nil {
		return nil, err
	}
	return s.store.HistoryLoads(ctx, pred, q)
}
