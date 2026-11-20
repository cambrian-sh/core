package objects_test

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ADR-0161 D2 (ENG-2411): GetObject shows the unit of each shown value — a
// count-like property keeps each source's unit ("3 box" vs "12 pcs"), a
// property with a storage unit shows it even on rows that state none, and
// ListObjects values carry the declared unit.
func TestPg_ObjectReadsShowTheStoredUnit(t *testing.T) {
	const kind = "unitinv"
	e := newEnv(t, "unit-test", []string{kind}, domain.KindSpec{Kind: kind, Table: true, Predicates: map[string]domain.ValueSpec{
		"qty":    {Type: "number", Quantity: &domain.Quantity{Kind: "count"}},
		"weight": {Type: "number", Quantity: &domain.Quantity{Kind: "mass", Unit: "kg"}},
	}})
	erp, wms := e.evidence("ev-unit-erp", "erp"), e.evidence("ev-unit-wms", "wms")
	rec := func(entity, pred string, v float64, unit string, at time.Duration, ev domain.EvidenceID, ref string) {
		t.Helper()
		if _, err := e.events.RecordObservation(e.ctx, domain.Observation{NamespaceID: e.ns, EntityID: entity, Predicate: pred,
			Value: domain.StatementValue{Predicate: pred, Type: "number", Number: v}, OccurredAt: base.Add(at),
			EvidenceID: ev, SourceRef: ref, Unit: unit}); err != nil {
			t.Fatal(err)
		}
	}
	rec(kind+"/L-1", "qty", 3, "box", 0, erp, "u1")
	rec(kind+"/L-1", "qty", 12, "pcs", time.Minute, wms, "u2") // newer, other source: wins, conflict
	rec(kind+"/L-1", "weight", 7.5, "", 0, erp, "u3")          // a row stating no unit

	r := objects.NewReader(e.pool, e.onto, e.onto)
	view, err := r.Get(e.ctx, domain.ScopeMaintenance, e.ns, kind+"/L-1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]domain.ObjectProperty{}
	for _, p := range view.Properties {
		got[p.Property] = p
	}
	q := got["qty"]
	if q.Value.Number != 12 || q.Unit != "pcs" || !q.Conflict || len(q.Alternatives) != 1 ||
		q.Alternatives[0].Value.Number != 3 || q.Alternatives[0].Unit != "box" {
		t.Fatalf("qty = %+v, want 12 pcs with the alternative 3 box", q)
	}
	if w := got["weight"]; w.Value.Number != 7.5 || w.Unit != "kg" {
		t.Fatalf("weight = %+v, want 7.5 kg (the declared unit stands in)", w)
	}
	res, err := r.List(e.ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: e.ns, Kind: kind, Fields: []string{"qty", "weight"}})
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("list: %+v %v", res, err)
	}
	units := map[string]string{}
	for _, v := range res.Rows[0].Values {
		units[v.Property] = v.Unit
	}
	if units["weight"] != "kg" || units["qty"] != "" {
		t.Fatalf("list units = %v, want weight kg and no declared unit for the count-like qty", units)
	}
}
