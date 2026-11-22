package authz

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0165 D13 (ENG-2637): model values join object reads after the fence,
// for the objects the reader may see only, with the reader's row fence.

// fencedStore answers only the objects whose tag the scope admits, as the
// object reader does per property.
type fencedStore struct {
	objects map[string]string // entity id -> its tag
	kind    string
}

func (f fencedStore) visible(scope *domain.TagPredicate, id string) bool {
	tag, ok := f.objects[id]
	return ok && readable(scope)([]string{tag})
}

func (f fencedStore) List(_ context.Context, scope *domain.TagPredicate, _ domain.ObjectsQuery) (domain.ObjectsResult, error) {
	res := domain.ObjectsResult{Kind: f.kind}
	for _, id := range []string{"customer/1", "customer/2", "customer/3"} {
		if f.visible(scope, id) {
			res.Rows = append(res.Rows, domain.ObjectRow{EntityID: id})
		}
	}
	return res, nil
}

func (f fencedStore) Get(_ context.Context, scope *domain.TagPredicate, _, id string) (domain.ObjectView, error) {
	if !f.visible(scope, id) {
		return domain.ObjectView{}, domain.ErrObjectNotFound
	}
	return domain.ObjectView{EntityID: id, Kind: f.kind}, nil
}

func (f fencedStore) GetAsOf(ctx context.Context, scope *domain.TagPredicate, ns, id string, _ domain.ObjectAsOf) (domain.ObjectView, error) {
	return f.Get(ctx, scope, ns, id)
}

func (f fencedStore) Series(context.Context, *domain.TagPredicate, domain.ObjectSeriesRequest) (domain.ObjectSeriesResult, error) {
	return domain.ObjectSeriesResult{}, nil
}

func (f fencedStore) Batch(_ context.Context, scope *domain.TagPredicate, req domain.ObjectsBatchRequest) (domain.ObjectsBatchResult, error) {
	var res domain.ObjectsBatchResult
	for _, p := range req.Pairs {
		it := domain.ObjectsBatchItem{EntityID: p.EntityID, At: p.At}
		if f.visible(scope, p.EntityID) {
			it.Found, it.Kind = true, f.kind
		}
		res.Items = append(res.Items, it)
	}
	return res, nil
}

// recordingSource answers one value per subject, readable only when the
// model's classification passes the reader's fence, and records what it was
// asked.
type recordingSource struct {
	asked []domain.ObjectModelValuesRequest
	class []string
	err   error
}

func (s *recordingSource) ObjectModelValues(_ context.Context, req domain.ObjectModelValuesRequest) ([][]domain.ObjectModelValue, error) {
	s.asked = append(s.asked, req)
	if s.err != nil {
		return nil, s.err
	}
	out := make([][]domain.ObjectModelValue, len(req.Subjects))
	if req.Readable == nil || !req.Readable(s.class) {
		return out, nil
	}
	for i, sub := range req.Subjects {
		score := 0.8
		out[i] = []domain.ObjectModelValue{{Use: "churn-risk", Ref: "churn@1", Mode: domain.ObjectModelModeModel, Score: &score, ScoredAt: sub.At}}
	}
	return out, nil
}

func newModelValued(t *testing.T, src domain.ObjectModelValueSource) ObjectsStore {
	t.Helper()
	store := fencedStore{kind: "customer", objects: map[string]string{"customer/1": "team:sales", "customer/2": "team:sales", "customer/3": "team:hr"}}
	m, err := ModelValuedObjects(store, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestModelValuedObjects_RefusesMissingPartsAndSkipsTheOSSDefault(t *testing.T) {
	if _, err := ModelValuedObjects(nil, domain.NoObjectModelValues{}, nil); err == nil {
		t.Fatal("a nil reader must be refused")
	}
	if _, err := ModelValuedObjects(fencedStore{}, nil, nil); err == nil {
		t.Fatal("a nil source must be refused (constructor-injected, AGENTS.md 2.3)")
	}
	m, err := ModelValuedObjects(fencedStore{kind: "k"}, domain.NoObjectModelValues{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, wrapped := m.(modelValuedObjects); wrapped {
		t.Fatal("the OSS default must not wrap the reader")
	}
}

func TestModelValuedObjects_AsksOnlyForVisibleObjectsAfterTheFence(t *testing.T) {
	src := &recordingSource{class: []string{"team:sales"}}
	m := newModelValued(t, src)
	sales := &domain.TagPredicate{AnyOfClauses: [][]string{{"team:sales"}}}
	ctx := context.Background()

	res, err := m.List(ctx, sales, domain.ObjectsQuery{Kind: "customer"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("rows = %d, want the 2 sales customers", len(res.Rows))
	}
	for _, r := range res.Rows {
		if len(r.ModelValues) != 1 || r.ModelValues[0].Score == nil || *r.ModelValues[0].Score != 0.8 {
			t.Fatalf("row %s model values = %+v", r.EntityID, r.ModelValues)
		}
	}
	got := src.asked[0]
	if len(got.Subjects) != 2 || got.AsOf {
		t.Fatalf("asked %+v: want the 2 visible objects, current read", got)
	}
	for _, s := range got.Subjects {
		if s.EntityID == "customer/3" {
			t.Fatal("a hidden object reached the model-value source")
		}
		if s.Kind != "customer" || s.At.IsZero() {
			t.Fatalf("subject %+v: want kind and evaluation time", s)
		}
	}
	// The fence handed to the source is the reader's own.
	if got.Readable([]string{"team:hr"}) || !got.Readable([]string{"team:sales"}) {
		t.Fatal("the source's Readable is not the reader's row fence")
	}

	// A hidden object reads as not found, and the source is not asked.
	n := len(src.asked)
	if _, err := m.Get(ctx, sales, "", "customer/3"); !errors.Is(err, domain.ErrObjectNotFound) {
		t.Fatalf("hidden get err = %v", err)
	}
	if len(src.asked) != n {
		t.Fatal("the source was asked about an object the reader may not see")
	}
}

func TestModelValuedObjects_PointAsOfAndBatchCarryTheirTimes(t *testing.T) {
	src := &recordingSource{class: []string{"team:sales"}}
	m := newModelValued(t, src)
	sales := &domain.TagPredicate{AnyOfClauses: [][]string{{"team:sales"}}}
	ctx := context.Background()
	t1 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	t2 := t1.Add(24 * time.Hour)

	v, err := m.Get(ctx, sales, "", "customer/1")
	if err != nil || len(v.ModelValues) != 1 {
		t.Fatalf("get: %v %+v", err, v.ModelValues)
	}
	v, err = m.GetAsOf(ctx, sales, "", "customer/1", domain.ObjectAsOf{At: t1, View: domain.ObjectViewObserved})
	if err != nil || len(v.ModelValues) != 1 || !v.ModelValues[0].ScoredAt.Equal(t1) {
		t.Fatalf("as-of get: %v %+v", err, v.ModelValues)
	}
	if last := src.asked[len(src.asked)-1]; !last.AsOf || !last.Subjects[0].At.Equal(t1) {
		t.Fatalf("as-of get asked %+v: want AsOf at T", last)
	}
	res, err := m.Batch(ctx, sales, domain.ObjectsBatchRequest{Pairs: []domain.ObjectAsOfPair{
		{EntityID: "customer/1", At: t1}, {EntityID: "customer/3", At: t1}, {EntityID: "customer/1", At: t2}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items[1].ModelValues) != 0 {
		t.Fatal("a not-found batch item got model values")
	}
	if !res.Items[0].ModelValues[0].ScoredAt.Equal(t1) || !res.Items[2].ModelValues[0].ScoredAt.Equal(t2) {
		t.Fatalf("batch items must be evaluated at their own T: %+v / %+v", res.Items[0].ModelValues, res.Items[2].ModelValues)
	}
	if last := src.asked[len(src.asked)-1]; len(last.Subjects) != 2 || !last.AsOf {
		t.Fatalf("batch asked %+v: want the 2 found pairs, as of", last)
	}
}

func TestModelValuedObjects_NoReadableModelNoValueAndSourceErrorFailsOpen(t *testing.T) {
	ctx := context.Background()
	sales := &domain.TagPredicate{AnyOfClauses: [][]string{{"team:sales"}}}
	// The model is classified finance: a sales reader sees the customer, not the value.
	m := newModelValued(t, &recordingSource{class: []string{"team:finance"}})
	v, err := m.Get(ctx, sales, "", "customer/1")
	if err != nil || v.ModelValues != nil {
		t.Fatalf("unreadable model: err %v values %+v; want the object with no value", err, v.ModelValues)
	}
	m = newModelValued(t, &recordingSource{err: errors.New("db down")})
	v, err = m.Get(ctx, sales, "", "customer/1")
	if err != nil || v.EntityID != "customer/1" || v.ModelValues != nil {
		t.Fatalf("source error: err %v view %+v; want the object read without values", err, v)
	}
}
