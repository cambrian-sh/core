package authz

import (
	"context"
	"log/slog"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ObjectsStore is the object tables' reader as the kernel holds it
// (internal/objects.Reader): it takes a predicate, which no plugin may choose.
type ObjectsStore interface {
	List(ctx context.Context, scope *domain.TagPredicate, q domain.ObjectsQuery) (domain.ObjectsResult, error)
	Get(ctx context.Context, scope *domain.TagPredicate, namespace, entityID string) (domain.ObjectView, error)
	GetAsOf(ctx context.Context, scope *domain.TagPredicate, namespace, entityID string, asOf domain.ObjectAsOf) (domain.ObjectView, error)
	Series(ctx context.Context, scope *domain.TagPredicate, req domain.ObjectSeriesRequest) (domain.ObjectSeriesResult, error)
	Batch(ctx context.Context, scope *domain.TagPredicate, req domain.ObjectsBatchRequest) (domain.ObjectsBatchResult, error)
}

// ScopedObjects is the plugin seam over the object tables (ADR-0149 D6, D7):
// ListObjects and GetObject run AS a principal, its read predicate resolved here
// exactly as the query, catalog and ontology seams resolve theirs (readScope —
// no predicate fails closed with ErrQueryDenied).
func ScopedObjects(authorizer domain.Authorizer, store ObjectsStore, log *slog.Logger) domain.Objects {
	if authorizer == nil {
		authorizer = domain.AllowAllAuthorizer{}
	}
	return scopedObjects{store: store, authorizer: authorizer, log: log}
}

type scopedObjects struct {
	store      ObjectsStore
	authorizer domain.Authorizer
	log        *slog.Logger
}

func (s scopedObjects) ListObjects(ctx context.Context, principal domain.PrincipalRef, q domain.ObjectsQuery) (domain.ObjectsResult, error) {
	pred, err := readScope(ctx, s.authorizer, principal, s.log, "list objects")
	if err != nil {
		return domain.ObjectsResult{}, err
	}
	res, err := s.store.List(ctx, pred, q)
	if err == nil {
		domain.CiteRead(ctx, domain.ObjectsResultCitation(q, res, time.Now()))
	}
	return res, err
}

func (s scopedObjects) GetObject(ctx context.Context, principal domain.PrincipalRef, namespace, entityID string) (domain.ObjectView, error) {
	pred, err := readScope(ctx, s.authorizer, principal, s.log, "get object")
	if err != nil {
		return domain.ObjectView{}, err
	}
	v, err := s.store.Get(ctx, pred, namespace, entityID)
	if err == nil {
		domain.CiteRead(ctx, domain.ObjectViewCitation(namespace, v, time.Now()))
	}
	return v, err
}

// GetObjectAsOf, ReadSeries and BatchAsOf are the as-of reads (ADR-0161 D6),
// resolved exactly as GetObject: the principal's predicate, never the caller's.
//
// Every answer this seam gives is cited into the caller's ReadCitations
// collector when the context carries one (ADR-0161 D10): the ToolExecutor's
// around a tool call, a producer's around the reads its ledger entry rests on.
// The seam is the one place, so no read path can skip its citation.
func (s scopedObjects) GetObjectAsOf(ctx context.Context, principal domain.PrincipalRef, namespace, entityID string, asOf domain.ObjectAsOf) (domain.ObjectView, error) {
	pred, err := readScope(ctx, s.authorizer, principal, s.log, "get object as of")
	if err != nil {
		return domain.ObjectView{}, err
	}
	v, err := s.store.GetAsOf(ctx, pred, namespace, entityID, asOf)
	if err == nil {
		domain.CiteRead(ctx, domain.ObjectViewCitation(namespace, v, time.Now()))
	}
	return v, err
}

func (s scopedObjects) ReadSeries(ctx context.Context, principal domain.PrincipalRef, req domain.ObjectSeriesRequest) (domain.ObjectSeriesResult, error) {
	pred, err := readScope(ctx, s.authorizer, principal, s.log, "read series")
	if err != nil {
		return domain.ObjectSeriesResult{}, err
	}
	res, err := s.store.Series(ctx, pred, req)
	if err == nil {
		domain.CiteRead(ctx, domain.SeriesCitation(req, res, time.Now()))
	}
	return res, err
}

func (s scopedObjects) BatchAsOf(ctx context.Context, principal domain.PrincipalRef, req domain.ObjectsBatchRequest) (domain.ObjectsBatchResult, error) {
	pred, err := readScope(ctx, s.authorizer, principal, s.log, "batch as of")
	if err != nil {
		return domain.ObjectsBatchResult{}, err
	}
	// A read limited to scope tags (an approved area, ADR-2110): the tags
	// narrow the principal's own predicate here, never in the caller.
	if pred, err = RequireTags(pred, req.RequireTags); err != nil {
		return domain.ObjectsBatchResult{}, err
	}
	res, err := s.store.Batch(ctx, pred, req)
	if err == nil {
		domain.CiteRead(ctx, domain.BatchCitation(req, res, time.Now()))
	}
	return res, err
}
