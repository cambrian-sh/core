package authz

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz/rowfence"
)

// ModelValuedObjects is the object reader with model values (ADR-0165 D13,
// ENG-2637): every read runs on store first — the store applies the reader's
// predicate, so what comes back is exactly what the reader may see — and only
// then asks values for the model answers about THOSE objects, handing it the
// reader's row fence as a Readable test. It is the one place model values join
// an object read: the plugin seam (ScopedObjects over this) and the kernel's
// company_records tool both read through it, for point, list, batch and as-of
// reads alike.
//
// values is a required constructor argument (AGENTS.md §2.3); the OSS default
// is domain.NoObjectModelValues, which this decorator skips without a call.
//
// A source error leaves the answer without model values and is logged: the
// object read itself is a retrieval read and fails open (AGENTS.md §3.2); a
// rule reading a model use then sees the value missing and binds unknown.
func ModelValuedObjects(store ObjectsStore, values domain.ObjectModelValueSource, log *slog.Logger) (ObjectsStore, error) {
	if store == nil {
		return nil, errors.New("authz: model-valued objects need the object reader")
	}
	if values == nil {
		return nil, errors.New("authz: model-valued objects need a model-value source (domain.NoObjectModelValues for none)")
	}
	if _, none := values.(domain.NoObjectModelValues); none {
		return store, nil
	}
	if log == nil {
		log = slog.Default()
	}
	return modelValuedObjects{store: store, values: values, log: log, now: time.Now}, nil
}

type modelValuedObjects struct {
	store  ObjectsStore
	values domain.ObjectModelValueSource
	log    *slog.Logger
	now    func() time.Time
}

// readable is the reader's row fence over a classification: the one in-memory
// row test (rowfence), never re-implemented by the source.
func readable(scope *domain.TagPredicate) func([]string) bool {
	return func(c []string) bool {
		if scope.Unfiltered() {
			return true
		}
		return rowfence.Readable(scope, rowfence.Classification{Tags: c})
	}
}

// fetch asks the source for subjects' values; nil on error (logged).
func (m modelValuedObjects) fetch(ctx context.Context, scope *domain.TagPredicate, namespace string, asOf bool, subjects []domain.ObjectModelSubject) [][]domain.ObjectModelValue {
	if len(subjects) == 0 || scope == nil {
		return nil
	}
	out, err := m.values.ObjectModelValues(ctx, domain.ObjectModelValuesRequest{Namespace: namespace, Subjects: subjects, AsOf: asOf,
		Readable: readable(scope)})
	if err != nil {
		m.log.Warn("ENG-2637: model values unavailable for an object read; answered without them",
			"event", "object_model_values_failed", "subjects", len(subjects), "err", err)
		return nil
	}
	return out
}

func valuesAt(vs [][]domain.ObjectModelValue, i int) []domain.ObjectModelValue {
	if i < len(vs) && len(vs[i]) > 0 {
		return vs[i]
	}
	return nil
}

func (m modelValuedObjects) List(ctx context.Context, scope *domain.TagPredicate, q domain.ObjectsQuery) (domain.ObjectsResult, error) {
	res, err := m.store.List(ctx, scope, q)
	if err != nil || len(res.Rows) == 0 {
		return res, err
	}
	at, asOf := m.now(), false
	if q.AsOf != nil {
		at, asOf = q.AsOf.At, true
	}
	subjects := make([]domain.ObjectModelSubject, len(res.Rows))
	for i, r := range res.Rows {
		subjects[i] = domain.ObjectModelSubject{EntityID: r.EntityID, Kind: res.Kind, At: at}
	}
	vs := m.fetch(ctx, scope, q.Namespace, asOf, subjects)
	for i := range res.Rows {
		res.Rows[i].ModelValues = valuesAt(vs, i)
	}
	return res, nil
}

func (m modelValuedObjects) view(ctx context.Context, scope *domain.TagPredicate, namespace string, v domain.ObjectView, at time.Time, asOf bool) domain.ObjectView {
	vs := m.fetch(ctx, scope, namespace, asOf, []domain.ObjectModelSubject{{EntityID: v.EntityID, Kind: v.Kind, At: at}})
	v.ModelValues = valuesAt(vs, 0)
	return v
}

func (m modelValuedObjects) Get(ctx context.Context, scope *domain.TagPredicate, namespace, entityID string) (domain.ObjectView, error) {
	v, err := m.store.Get(ctx, scope, namespace, entityID)
	if err != nil {
		return v, err
	}
	return m.view(ctx, scope, namespace, v, m.now(), false), nil
}

func (m modelValuedObjects) GetAsOf(ctx context.Context, scope *domain.TagPredicate, namespace, entityID string, asOf domain.ObjectAsOf) (domain.ObjectView, error) {
	v, err := m.store.GetAsOf(ctx, scope, namespace, entityID, asOf)
	if err != nil {
		return v, err
	}
	return m.view(ctx, scope, namespace, v, asOf.At, true), nil
}

// Series reads one series window: no object answer to attach values to.
func (m modelValuedObjects) Series(ctx context.Context, scope *domain.TagPredicate, req domain.ObjectSeriesRequest) (domain.ObjectSeriesResult, error) {
	return m.store.Series(ctx, scope, req)
}

func (m modelValuedObjects) Batch(ctx context.Context, scope *domain.TagPredicate, req domain.ObjectsBatchRequest) (domain.ObjectsBatchResult, error) {
	res, err := m.store.Batch(ctx, scope, req)
	if err != nil || len(res.Items) == 0 {
		return res, err
	}
	var subjects []domain.ObjectModelSubject
	var idx []int
	for i, it := range res.Items {
		if !it.Found {
			continue
		}
		subjects = append(subjects, domain.ObjectModelSubject{EntityID: it.EntityID, Kind: it.Kind, At: it.At})
		idx = append(idx, i)
	}
	vs := m.fetch(ctx, scope, req.Namespace, true, subjects)
	for k, i := range idx {
		res.Items[i].ModelValues = valuesAt(vs, k)
	}
	return res, nil
}
