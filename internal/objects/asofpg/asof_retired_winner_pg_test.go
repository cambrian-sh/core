package asofpg_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2715, through the REAL event store and the REAL reader: the as-of
// observations read ranks a group's rows first and probes the retirement
// tables for the first row only, reading the group again with the whole view
// when that row is retired. Whatever the retirements, every view must answer
// the latest row it admits that the reader may read: the next row down when
// the latest is retired, the next readable one when that is hidden from the
// reader, nothing when none is left; and the observed view, which takes a
// retirement from its time, still the latest row before it.
func TestPg_AsOfSkipsARetiredLatestRow(t *testing.T) {
	ns := "ao-retwin"
	e := newAOEnv(t, ns)
	o := aoOrder + "/O-RW"
	day := 24 * time.Hour
	base := time.Now().UTC().Add(-10 * day).Truncate(time.Second)
	pub, secret := []string{"public"}, []string{"secret"}
	tags := [][]string{pub, secret, pub, pub} // v1 is hidden from aoReader
	refs := []string{"k-rw-0", "k-rw-1", "k-rw-2", "k-rw-3"}
	for i := range refs {
		at := base.Add(time.Duration(i) * day)
		val := num(float64(i))
		val.Predicate = "qty"
		ob := domain.Observation{NamespaceID: ns, EntityID: o, Predicate: "qty", Value: val, OccurredAt: at,
			EvidenceID: e.evidence(ns, refs[i], "erp", tags[i], at.Add(time.Hour)), SourceRef: refs[i]}
		ob.SourceRecordedAt = at
		if _, err := e.events.RecordObservation(e.ctx, ob); err != nil {
			t.Fatal(err)
		}
	}
	written := e.boundary()
	all := &domain.TagPredicate{Bypass: true}
	views := []struct{ view, unrecorded string }{
		{domain.ObjectViewObserved, ""}, {domain.ObjectViewReconstructed, ""},
		{domain.ObjectViewKnown, ""}, {domain.ObjectViewKnown, domain.ObjectUnrecordedEstimate},
	}
	// check reads qty at T in every view, point and batch; want -1 is absent
	// (the point read then finds no object, the batch item no qty).
	check := func(step string, reader *domain.TagPredicate, at time.Time, want float64, only string) {
		t.Helper()
		for _, v := range views {
			if only != "" && v.view != only {
				continue
			}
			got, err := e.reader.GetAsOf(e.ctx, reader, ns, o, domain.ObjectAsOf{At: at, View: v.view, Unrecorded: v.unrecorded})
			pv := -1.0
			switch {
			case errors.Is(err, domain.ErrObjectNotFound): // no value left: the object did not exist at T
			case err != nil:
				t.Fatalf("%s %s/%s: %v", step, v.view, v.unrecorded, err)
			default:
				if p, ok := prop(got, "qty"); ok {
					pv = p.Value.Number
				}
			}
			res, err := e.reader.Batch(e.ctx, reader, domain.ObjectsBatchRequest{Namespace: ns, View: v.view, Unrecorded: v.unrecorded,
				Pairs: []domain.ObjectAsOfPair{{EntityID: o, At: at}}})
			if err != nil {
				t.Fatalf("%s batch %s/%s: %v", step, v.view, v.unrecorded, err)
			}
			bv := -1.0
			for _, p := range res.Items[0].Properties {
				if p.Property == "qty" {
					bv = p.Value.Number
				}
			}
			if pv != want || bv != want {
				t.Errorf("%s %s/%s: point qty = %v, batch qty = %v, want %v", step, v.view, v.unrecorded, pv, bv, want)
			}
		}
	}
	later := time.Now().UTC().Add(time.Hour)
	check("no retirement", all, later, 3, "")
	check("no retirement", aoReader, later, 3, "")

	e.retire(ns, refs[3], domain.RetireSuperseded)
	check("latest superseded", all, later, 2, "")
	check("latest superseded", aoReader, later, 2, "")
	// The observed view takes the retirement from its time: before it, v3 held.
	check("observed before the retirement", aoReader, written, 3, domain.ObjectViewObserved)

	e.retire(ns, refs[2], domain.RetireSourceDeleted)
	check("two retired", all, later, 1, "")
	check("two retired, v1 hidden", aoReader, later, 0, "")

	e.retire(ns, refs[0], domain.RetireSourceDeleted)
	check("three retired", all, later, 1, "")
	check("three retired, v1 hidden", aoReader, later, -1, "")

	e.reinstate(ns, refs[2])
	check("reinstated", aoReader, later, 2, "")
}
