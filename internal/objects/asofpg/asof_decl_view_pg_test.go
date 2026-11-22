package asofpg_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0161 I13 (revision 8, owner decision 2026-11-22 on ENG-2618): a company
// declares a kind today and fills history older than it. The known and
// reconstructed views read that history under today's declarations; the
// observed view keeps the declarations in force at T, under which the kind
// did not exist. Through the REAL live ontology (its declaration history),
// event store and reader: point, batch and bounded list reads alike.
func TestPg_I13_BackfillOlderThanTheKindIsReadUnderTodaysDeclarations(t *testing.T) {
	const ns = "ao-backfill"
	const late = "aolate"
	e := newAOEnv(t, ns)
	bg := context.Background()
	cleanLate := func() {
		_, _ = e.pool.Exec(bg, `DELETE FROM objects_`+late+` WHERE namespace_id = $1`, ns) // best-effort test cleanup; the table may not exist yet
	}
	cleanLate()
	t.Cleanup(cleanLate)

	// The kind is declared now, through the live ontology.
	res, err := e.onto.Apply(e.ctx, ns, domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: late, Table: true,
		Predicates: map[string]domain.ValueSpec{"status": {Type: "text"}}}}}, "user:test", false)
	if err != nil {
		t.Fatalf("declare %s: %+v %v", late, res, err)
	}
	today := e.onto.Current(ns).Version

	// A history fill: the source recorded the value at R, Cambrian learned it
	// at R+1h, both 30 days ago — long before the kind was declared.
	r := time.Now().UTC().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	at := r.Add(2 * time.Hour)
	if _, ok := e.onto.DeclarationsAt(ns, at).Kinds.ObjectKind(late + "/x"); ok {
		t.Fatalf("precondition: %s must not be declared at T", late)
	}
	entity := late + "/B-1"
	ev := e.evidence(ns, ns+"-fill", "erp", []string{"public"}, r.Add(time.Hour))
	v := txt("shipped")
	v.Predicate = "status"
	ob := domain.Observation{NamespaceID: ns, EntityID: entity, Predicate: "status",
		Value: v, OccurredAt: r, EvidenceID: ev, SourceRef: "bf-status"}
	ob.SourceRecordedAt = r
	if _, err := e.events.RecordObservation(e.ctx, ob); err != nil {
		t.Fatal(err)
	}

	status := func(ps []domain.ObjectProperty) string {
		for _, p := range ps {
			if p.Property == "status" {
				return p.Value.Text
			}
		}
		return ""
	}
	for _, view := range []string{domain.ObjectViewKnown, domain.ObjectViewReconstructed} {
		got, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, entity, domain.ObjectAsOf{At: at, View: view})
		if err != nil {
			t.Fatalf("%s point read: %v", view, err)
		}
		if got.DeclVersion != today || status(got.Properties) != "shipped" {
			t.Fatalf("%s point read: DeclVersion %d (want today's %d) status %q", view, got.DeclVersion, today, status(got.Properties))
		}
		br, err := e.reader.Batch(e.ctx, domain.ScopeMaintenance, domain.ObjectsBatchRequest{Namespace: ns, View: view,
			Pairs: []domain.ObjectAsOfPair{{EntityID: entity, At: at}}})
		if err != nil {
			t.Fatalf("%s batch: %v", view, err)
		}
		if len(br.Items) != 1 || br.Items[0].DeclVersion != today || status(br.Items[0].Properties) != "shipped" {
			t.Fatalf("%s batch: %+v", view, br.Items)
		}
		lr, err := e.reader.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: ns, Kind: late,
			AsOf: &domain.ObjectAsOf{At: at, View: view, Entities: []string{entity}}})
		if err != nil {
			t.Fatalf("%s list: %v", view, err)
		}
		if lr.DeclVersion != today || len(lr.Rows) != 1 {
			t.Fatalf("%s list: DeclVersion %d rows %d", view, lr.DeclVersion, len(lr.Rows))
		}
	}

	// The observed view: what Cambrian held at T, under the declarations of T.
	if _, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, entity,
		domain.ObjectAsOf{At: at, View: domain.ObjectViewObserved}); !errors.Is(err, domain.ErrObjectNotFound) {
		t.Fatalf("observed point read before the kind was declared: %v, want not found", err)
	}
	if _, err := e.reader.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: ns, Kind: late,
		AsOf: &domain.ObjectAsOf{At: at, View: domain.ObjectViewObserved, Entities: []string{entity}}}); err == nil {
		t.Fatal("observed list of a kind not declared at T was answered")
	}
}

// ADR-0161 U19 (revision 8): with a property declared after T1, the
// reconstructed view at T1 reads under today's declarations — the property
// is part of the answer and filterable — while the observed view at T1 is
// unchanged (TestPg_AsOfUsesTheDeclarationsInForceAtT).
func TestPg_U19_ReconstructedViewUsesTodaysDeclarations(t *testing.T) {
	const ns = "ao-decl-view"
	e := newAOEnv(t, ns)
	order := aoOrder + "/dv1"
	early := e.boundary().Add(-time.Hour)
	ev := e.evidence(ns, "declv-a", "erp", nil, early)
	e.observe(ns, order, "status", txt("open"), early, ev, "declv-status", nil)
	t1 := e.boundary()
	v1 := e.onto.Current(ns).Version

	k := aoKinds()[0]
	preds := map[string]domain.ValueSpec{}
	for p, vs := range k.Predicates {
		preds[p] = vs
	}
	preds["carrier"] = domain.ValueSpec{Type: "text"}
	k.Predicates = preds
	res, err := e.onto.Apply(e.ctx, ns, domain.OntologyDoc{Kinds: []domain.KindSpec{k}}, "user:test", false)
	if err != nil || !res.Applied {
		t.Fatalf("apply: %+v %v", res, err)
	}
	today := e.onto.Current(ns).Version
	if today <= v1 {
		t.Fatalf("versions %d -> %d", v1, today)
	}

	got, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, order, domain.ObjectAsOf{At: t1, View: domain.ObjectViewReconstructed})
	if err != nil || got.DeclVersion != today {
		t.Fatalf("reconstructed at T1: DeclVersion %d (want today's %d) err %v", got.DeclVersion, today, err)
	}
	obs, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, ns, order, domain.ObjectAsOf{At: t1, View: domain.ObjectViewObserved})
	if err != nil || obs.DeclVersion != v1 {
		t.Fatalf("observed at T1: DeclVersion %d (want %d, in force at T1) err %v", obs.DeclVersion, v1, err)
	}
	// A list at T1 may filter on carrier in the reconstructed view, not in the observed one.
	where := []domain.ObjectCondition{{Property: "carrier", Op: domain.ObjectOpEq, Values: []domain.StatementValue{txt("dhl")}}}
	if _, err := e.reader.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: ns, Kind: aoOrder, Where: where,
		AsOf: &domain.ObjectAsOf{At: t1, View: domain.ObjectViewReconstructed, Entities: []string{order}}, IncludeStale: true}); err != nil {
		t.Fatalf("reconstructed list at T1 filtering on carrier: %v", err)
	}
	if _, err := e.reader.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: ns, Kind: aoOrder, Where: where,
		AsOf: &domain.ObjectAsOf{At: t1, View: domain.ObjectViewObserved, Entities: []string{order}}, IncludeStale: true}); !errors.Is(err, domain.ErrObjectsInvalid) {
		t.Fatalf("observed list at T1 filtering on carrier: %v, want invalid", err)
	}
	br, err := e.reader.Batch(e.ctx, domain.ScopeMaintenance, domain.ObjectsBatchRequest{Namespace: ns,
		View: domain.ObjectViewReconstructed, Pairs: []domain.ObjectAsOfPair{{EntityID: order, At: t1}}})
	if err != nil || len(br.Items) != 1 || br.Items[0].DeclVersion != today {
		t.Fatalf("reconstructed batch at T1: %+v %v", br.Items, err)
	}
}
