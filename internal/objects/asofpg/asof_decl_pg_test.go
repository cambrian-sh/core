package asofpg_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
)

// ENG-2417, ADR-0161 D6: an as-of answer is computed under "the ontology
// declaration version, characteristic versions and unit catalogue in force at
// T" — a property declared after T is not part of it, a freshness change made
// after T does not apply to it, the answer states the version in force at T,
// and a characteristic evaluation recorded after T is not shown. Through the
// real ontology (ontology_declarations history), stores and reader.
func TestPg_AsOfUsesTheDeclarationsInForceAtT(t *testing.T) {
	const ns = "ao-decl"
	e := newAOEnv(t, ns)
	bg := context.Background()
	_, _ = e.pool.Exec(bg, `DELETE FROM conformance_evaluations WHERE namespace_id = $1`, ns)
	t.Cleanup(func() {
		_, _ = e.pool.Exec(bg, `DELETE FROM conformance_evaluations WHERE namespace_id = $1`, ns)
	})
	order := aoOrder + "/d1"
	early := e.boundary().Add(-time.Hour)
	ev := e.evidence(ns, "decl-a", "erp", nil, early)
	e.observe(ns, order, "status", txt("open"), early, ev, "decl-status", nil)
	e.observe(ns, order, "qty", num(3), early, ev, "decl-qty", nil)
	store := postgres.NewPgConformanceStore(e.pool)
	judge := func(ver int, verdict domain.ConformanceVerdict, at time.Time) {
		t.Helper()
		if _, err := store.RecordEvaluation(e.ctx, domain.ConformanceEvaluation{Namespace: ns, EntityID: order, Kind: aoOrder,
			Property: "qty", ObservationRef: "decl-qty", EvidenceID: ev, Value: "3", ObservedAt: early, Verdict: verdict,
			Characteristic: domain.CharacteristicRef{ID: "chr_qty", Version: ver, Label: "qty"}, EvaluatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	judge(1, domain.VerdictInSpec, e.boundary())
	t1 := e.boundary()
	v1 := e.onto.Current(ns).Version

	// After T1: a new property, and status' freshness widened (additive).
	kinds := aoKinds()
	k := kinds[0]
	preds := map[string]domain.ValueSpec{}
	for p, vs := range k.Predicates {
		preds[p] = vs
	}
	st := preds["status"]
	st.Freshness = "1000h"
	preds["status"] = st
	preds["carrier"] = domain.ValueSpec{Type: "text"}
	k.Predicates = preds
	res, err := e.onto.Apply(e.ctx, ns, domain.OntologyDoc{Kinds: []domain.KindSpec{k}}, "user:test", false)
	if err != nil || !res.Applied {
		t.Fatalf("apply: %+v %v", res, err)
	}
	e.observe(ns, order, "carrier", txt("dhl"), e.boundary(), ev, "decl-carrier", nil)
	judge(2, domain.VerdictOutOfSpec, e.boundary())
	t2 := e.boundary()
	v2 := e.onto.Current(ns).Version
	if v2 <= v1 {
		t.Fatalf("versions %d -> %d", v1, v2)
	}
	asOf := func(at time.Time) domain.ObjectAsOf {
		return domain.ObjectAsOf{At: at, View: domain.ObjectViewObserved}
	}
	listAt := func(at time.Time) *domain.ObjectAsOf {
		a := asOf(at)
		a.Entities = []string{order}
		return &a
	}
	prop := func(v domain.ObjectView, name string) *domain.ObjectProperty {
		for i := range v.Properties {
			if v.Properties[i].Property == name {
				return &v.Properties[i]
			}
		}
		return nil
	}

	// GetObject as of T1: the declarations of T1.
	v, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, order, asOf(t1))
	if err != nil {
		t.Fatal(err)
	}
	if v.DeclVersion != v1 {
		t.Fatalf("as of T1: DeclVersion %d, want %d (in force at T1)", v.DeclVersion, v1)
	}
	if s := prop(v, "status"); s == nil || !s.Stale {
		t.Fatalf("as of T1 status is judged by the freshness of T1 (150ms): %+v", s)
	}
	if q := prop(v, "qty"); q == nil || q.Conformance == nil || q.Conformance.Characteristic.Version != 1 {
		t.Fatalf("as of T1 qty shows the evaluation recorded by T1: %+v", q)
	}
	// As of T2: the declarations of T2.
	v, err = e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, order, asOf(t2))
	if err != nil {
		t.Fatal(err)
	}
	if v.DeclVersion != v2 || prop(v, "carrier") == nil {
		t.Fatalf("as of T2: DeclVersion %d carrier %+v", v.DeclVersion, prop(v, "carrier"))
	}
	if s := prop(v, "status"); s == nil || s.Stale {
		t.Fatalf("as of T2 status is judged by the freshness of T2 (1000h): %+v", s)
	}
	if q := prop(v, "qty"); q == nil || q.Conformance == nil || q.Conformance.Characteristic.Version != 2 {
		t.Fatalf("as of T2 qty shows the latest evaluation: %+v", q)
	}

	// An as-of list at T1 cannot name a property declared after T1.
	_, err = e.reader.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: ns, Kind: aoOrder,
		Where:        []domain.ObjectCondition{{Property: "carrier", Op: domain.ObjectOpEq, Values: []domain.StatementValue{txt("dhl")}}},
		AsOf:         listAt(t1),
		IncludeStale: true})
	if !errors.Is(err, domain.ErrObjectsInvalid) {
		t.Fatalf("as-of list at T1 filtering on carrier: %v", err)
	}
	lr, err := e.reader.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: ns, Kind: aoOrder,
		AsOf: listAt(t1), IncludeStale: true})
	if err != nil || lr.DeclVersion != v1 {
		t.Fatalf("as-of list at T1: DeclVersion %d err %v", lr.DeclVersion, err)
	}

	// The batched read answers each pair under its own T's declarations.
	br, err := e.reader.Batch(e.ctx, domain.ScopeMaintenance, domain.ObjectsBatchRequest{Namespace: ns,
		View: domain.ObjectViewObserved, Pairs: []domain.ObjectAsOfPair{{EntityID: order, At: t1}, {EntityID: order, At: t2}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(br.Items) != 2 || br.Items[0].DeclVersion != v1 || br.Items[1].DeclVersion != v2 {
		t.Fatalf("batch decl versions: %+v", br.Items)
	}
	has := func(ps []domain.ObjectProperty, name string) bool {
		for _, p := range ps {
			if p.Property == name {
				return true
			}
		}
		return false
	}
	if has(br.Items[0].Properties, "carrier") || !has(br.Items[1].Properties, "carrier") {
		t.Fatalf("batch carrier: at T1 %v, at T2 %v", has(br.Items[0].Properties, "carrier"), has(br.Items[1].Properties, "carrier"))
	}
}
