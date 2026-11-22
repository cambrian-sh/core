package asofpg_test

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2642, through the REAL event store and the REAL reader: a scheduled
// change known before T but taking effect after T (event time E+2d, learned
// and recorded at E-1h) must not be the value at T=E. Every view, in the point
// read and the batched read alike, answers the older value valid at E; at a
// time after the change takes effect it answers the change. The known view's
// admit option counts a row whatever T (ADR-0161 D6 revision 7, U18), so it is
// the one view without the bound; datasets never read it.
func TestPg_AsOfIgnoresAValueWhoseEventIsAfterT(t *testing.T) {
	ns := "ao-evbound"
	e := newAOEnv(t, ns)
	// E lies ahead of the database clock so the observed view (created_at <= T) counts both rows.
	cut := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Second)
	o := aoOrder + "/O-EB"
	pub := []string{"public"}
	write := func(v float64, occurred, recorded time.Time, ev domain.EvidenceID, ref string) {
		t.Helper()
		val := num(v)
		val.Predicate = "qty"
		ob := domain.Observation{NamespaceID: ns, EntityID: o, Predicate: "qty", Value: val, OccurredAt: occurred, EvidenceID: ev, SourceRef: ref}
		ob.SourceRecordedAt = recorded
		if _, err := e.events.RecordObservation(e.ctx, ob); err != nil {
			t.Fatal(err)
		}
	}
	day := 24 * time.Hour
	write(1, cut.Add(-day), cut.Add(-day), e.evidence(ns, ns+"-v1", "erp", pub, cut.Add(-day)), "k-eb-1")
	write(2, cut.Add(2*day), cut.Add(-time.Hour), e.evidence(ns, ns+"-v2", "erp", pub, cut.Add(-time.Hour)), "k-eb-2")

	views := []struct{ view, unrecorded string }{
		{domain.ObjectViewObserved, ""}, {domain.ObjectViewReconstructed, ""},
		{domain.ObjectViewKnown, ""}, {domain.ObjectViewKnown, domain.ObjectUnrecordedEstimate},
	}
	for _, c := range []struct {
		at   time.Time
		want float64
	}{{cut, 1}, {cut.Add(3 * day), 2}} {
		for _, v := range views {
			got, err := e.reader.GetAsOf(e.ctx, aoReader, ns, o, domain.ObjectAsOf{At: c.at, View: v.view, Unrecorded: v.unrecorded})
			if err != nil {
				t.Fatalf("%s/%s @%s: %v", v.view, v.unrecorded, c.at, err)
			}
			if p, ok := prop(got, "qty"); !ok || p.Value.Number != c.want || p.At.After(c.at) {
				t.Errorf("point %s/%s @%s: qty = %+v, want %v with event time by T", v.view, v.unrecorded, c.at, p, c.want)
			}
			res, err := e.reader.Batch(e.ctx, aoReader, domain.ObjectsBatchRequest{Namespace: ns, View: v.view, Unrecorded: v.unrecorded,
				Pairs: []domain.ObjectAsOfPair{{EntityID: o, At: c.at}}})
			if err != nil {
				t.Fatalf("batch %s/%s: %v", v.view, v.unrecorded, err)
			}
			var bq float64
			for _, p := range res.Items[0].Properties {
				if p.Property == "qty" {
					bq = p.Value.Number
				}
			}
			if !res.Items[0].Found || bq != c.want {
				t.Errorf("batch %s/%s @%s: qty = %v (found %v), want %v", v.view, v.unrecorded, c.at, bq, res.Items[0].Found, c.want)
			}
		}
	}
	// admit: no bound, the scheduled change counts at E.
	got, err := e.reader.GetAsOf(e.ctx, aoReader, ns, o, domain.ObjectAsOf{At: cut, View: domain.ObjectViewKnown, Unrecorded: domain.ObjectUnrecordedAdmit})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := prop(got, "qty"); p.Value.Number != 2 {
		t.Errorf("known/admit @E: qty = %+v, want 2 (admit counts a row whatever T)", p)
	}
}
