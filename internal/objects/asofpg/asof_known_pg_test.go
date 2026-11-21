package asofpg_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0161 revision 7 (owner decision 2026-11-21, ENG-2603): the `known`
// history view, through the REAL event store and the REAL reader.
//
// The world: a history fill learned at L of order O-1 whose status the source
// recorded at R1 ("a") and R2 ("b"), then cleared at Rc; a live value of O-2
// learned at L2 with no recording time; a history value of O-3 with no
// recording time (event time E3, learned at L). R1 < T1 < R2 < T2 < Rc < L2 < L.

type knownWorld struct {
	e                                 *aoEnv
	ns                                string
	r1, t1, r2, t2, rc, l2, l, e3, t0 time.Time
}

func newKnownWorld(t *testing.T, ns string) *knownWorld {
	e := newAOEnv(t, ns)
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	w := &knownWorld{e: e, ns: ns,
		t0: base.Add(10 * time.Minute), e3: base.Add(30 * time.Minute),
		r1: base.Add(1 * time.Hour), t1: base.Add(90 * time.Minute),
		r2: base.Add(2 * time.Hour), t2: base.Add(150 * time.Minute),
		rc: base.Add(3 * time.Hour), l2: base.Add(5 * time.Hour), l: base.Add(10 * time.Hour)}
	pub := []string{"public"}
	write := func(entity, pred string, v domain.StatementValue, occurred time.Time, recorded *time.Time, ev domain.EvidenceID, ref string) {
		t.Helper()
		v.Predicate = pred
		ob := domain.Observation{NamespaceID: ns, EntityID: entity, Predicate: pred, Value: v, OccurredAt: occurred,
			EvidenceID: ev, SourceRef: ref}
		if recorded != nil {
			ob.SourceRecordedAt = *recorded
		}
		if _, err := e.events.RecordObservation(e.ctx, ob); err != nil {
			t.Fatal(err)
		}
	}
	h1 := e.evidence(ns, ns+"-h1", "erp", pub, w.l)
	h2 := e.evidence(ns, ns+"-h2", "erp", pub, w.l)
	hc := e.evidence(ns, ns+"-hc", "erp", pub, w.l)
	h3 := e.evidence(ns, ns+"-h3", "erp", pub, w.l)
	lv := e.evidence(ns, ns+"-live", "erp", pub, w.l2)
	write(aoOrder+"/O-1", "status", txt("a"), w.r1, &w.r1, h1, "k-o1-status-1")
	write(aoOrder+"/O-1", "qty", num(1), w.r1, &w.r1, h1, "k-o1-qty-1")
	write(aoOrder+"/O-1", "status", txt("b"), w.r2, &w.r2, h2, "k-o1-status-2")
	write(aoOrder+"/O-1", "status", domain.StatementValue{Type: domain.ValueTypeCleared}, w.rc, &w.rc, hc, "k-o1-status-3")
	write(aoOrder+"/O-2", "qty", num(5), w.l2.Add(-time.Minute), nil, lv, "k-o2-qty")
	write(aoOrder+"/O-3", "qty", num(7), w.e3, nil, h3, "k-o3-qty")
	return w
}

func (w *knownWorld) get(t *testing.T, entity string, at time.Time, view, unrecorded string) (domain.ObjectView, bool) {
	t.Helper()
	v, err := w.e.reader.GetAsOf(w.e.ctx, aoReader, w.ns, entity, domain.ObjectAsOf{At: at, View: view, Unrecorded: unrecorded})
	if errors.Is(err, domain.ErrObjectNotFound) {
		return domain.ObjectView{}, false
	}
	if err != nil {
		t.Fatalf("%s @%s %s/%s: %v", entity, at, view, unrecorded, err)
	}
	return v, true
}

func prop(v domain.ObjectView, name string) (domain.ObjectProperty, bool) {
	for _, p := range v.Properties {
		if p.Property == name {
			return p, true
		}
	}
	return domain.ObjectProperty{}, false
}

func sameTime(a *time.Time, b time.Time) bool { return a != nil && a.Equal(b) }

// U17 The known view's candidate rule: known-at = source_recorded_at when
// present, else learned_at; a row counts at T only when its known-at ≤ T; the
// winner among the counted rows is Current's; cleared rows count by the same
// known-at; every returned value carries source_recorded_at (absent when none),
// known_at and its basis (D6).
func TestPg_A1_U17_KnownViewCountsRowsByTheirKnownAt(t *testing.T) {
	// Not parallel: its scratch schema's migration (DDL) beside the parallel
	// R1, I8 and A1 reads and migrations deadlocked them in the commit gate.
	w := newKnownWorld(t, "ao-known17")
	o1 := aoOrder + "/O-1"

	// R1 ≤ T1 < R2: the first value, recorded at R1.
	v, ok := w.get(t, o1, w.t1, domain.ObjectViewKnown, "")
	if !ok {
		t.Fatal("known @T1: O-1 not found; its status was recorded at R1 ≤ T1")
	}
	p, ok := prop(v, "status")
	if !ok || p.Value.Text != "a" || !sameTime(p.SourceRecordedAt, w.r1) || !sameTime(p.KnownAt, w.r1) || p.KnownBasis != domain.KnownBasisRecorded {
		t.Errorf("known @T1 status = %+v, want a recorded at R1 (basis recorded)", p)
	}
	if v.AsOf == nil || v.AsOf.View != domain.ObjectViewKnown || v.AsOf.Unrecorded != domain.ObjectUnrecordedExclude {
		t.Errorf("answer = %+v, want view known, unrecorded exclude", v.AsOf)
	}
	// The other views learned nothing by T1.
	for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
		if _, ok := w.get(t, o1, w.t1, view, ""); ok {
			t.Errorf("%s @T1: O-1 found, but every row was learned at L > T1", view)
		}
	}
	// R2 ≤ T2 < Rc: the second value wins (Current's rule over the counted rows).
	v, _ = w.get(t, o1, w.t2, domain.ObjectViewKnown, "")
	if p, ok := prop(v, "status"); !ok || p.Value.Text != "b" || !sameTime(p.KnownAt, w.r2) {
		t.Errorf("known @T2 status = %+v, want b known at R2", p)
	}
	// After the clear's recording time: no value, the clear shown.
	v, _ = w.get(t, o1, w.l2, domain.ObjectViewKnown, "")
	if p, ok := prop(v, "status"); ok {
		t.Errorf("known after the clear: status = %+v, want no value", p)
	}
	if len(v.Cleared) != 1 || v.Cleared[0].Property != "status" {
		t.Errorf("known after the clear: cleared = %+v, want status", v.Cleared)
	}
	// A live value without a recording time counts from its learned time.
	o2 := aoOrder + "/O-2"
	if _, ok := w.get(t, o2, w.l2.Add(-30*time.Second), domain.ObjectViewKnown, ""); ok {
		t.Error("known before L2: O-2 found; its only time is learned_at L2")
	}
	v, ok = w.get(t, o2, w.l2.Add(time.Minute), domain.ObjectViewKnown, "")
	if p, _ := prop(v, "qty"); !ok || p.SourceRecordedAt != nil || !sameTime(p.KnownAt, w.l2) || p.KnownBasis != domain.KnownBasisLearned {
		t.Errorf("known after L2: qty = %+v, want known at L2 (basis learned, no recording time)", p)
	}
	// Once everything was written and learned, every view agrees on the values.
	now := w.e.boundary()
	for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed, domain.ObjectViewKnown} {
		v, ok := w.get(t, aoOrder+"/O-3", now, view, "")
		p, _ := prop(v, "qty")
		if !ok || p.Value.Number != 7 {
			t.Errorf("%s now: O-3 qty = %+v", view, p)
		}
		if view != domain.ObjectViewKnown && (p.KnownAt != nil || p.KnownBasis != "" || p.SourceRecordedAt != nil) {
			t.Errorf("%s: the known view's clocks leak into another view: %+v", view, p)
		}
	}

	// The list (entity-set bound) and the batch give the same answer.
	res, err := w.e.reader.List(w.e.ctx, aoReader, domain.ObjectsQuery{Namespace: w.ns, Kind: aoOrder, Fields: []string{"qty"},
		AsOf: &domain.ObjectAsOf{At: w.t1, View: domain.ObjectViewKnown, Entities: []string{o1}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || len(res.Rows[0].Values) != 1 || res.Rows[0].Values[0].Value.Number != 1 ||
		res.Rows[0].Values[0].KnownBasis != domain.KnownBasisRecorded || !sameTime(res.Rows[0].Values[0].SourceRecordedAt, w.r1) {
		t.Errorf("known list @T1 = %+v, want O-1 qty 1 recorded at R1", res.Rows)
	}
	b, err := w.e.reader.Batch(w.e.ctx, aoReader, domain.ObjectsBatchRequest{Namespace: w.ns, View: domain.ObjectViewKnown,
		Pairs: []domain.ObjectAsOfPair{{EntityID: o1, At: w.t1}, {EntityID: o1, At: w.t2}}})
	if err != nil {
		t.Fatal(err)
	}
	if b.View != domain.ObjectViewKnown || b.Unrecorded != domain.ObjectUnrecordedExclude || len(b.Items) != 2 {
		t.Fatalf("batch = %+v", b)
	}
	for i, want := range []string{"a", "b"} {
		it := b.Items[i]
		var got domain.ObjectProperty
		for _, p := range it.Properties {
			if p.Property == "status" {
				got = p
			}
		}
		if !it.Found || got.Value.Text != want || got.KnownBasis != domain.KnownBasisRecorded {
			t.Errorf("batch item %d = %+v, want status %s (recorded)", i, it, want)
		}
	}
}

// U18 Rows without a recording time in the known view: option unrecorded =
// exclude (default) drops a row whose only time is a learned_at after T;
// estimate admits it at its event time labelled estimated; admit admits it
// whatever T labelled unrecorded; no option changes another view's answer (D6).
func TestPg_A1_U18_UnrecordedRowsExcludedEstimatedOrAdmitted(t *testing.T) {
	// Not parallel, as U17.
	w := newKnownWorld(t, "ao-known18")
	o3 := aoOrder + "/O-3"
	at := w.t1 // E3 < T1 < L

	for _, opt := range []string{"", domain.ObjectUnrecordedExclude} {
		if _, ok := w.get(t, o3, at, domain.ObjectViewKnown, opt); ok {
			t.Errorf("unrecorded %q: O-3 found at T1; its only time is learned_at L > T1", opt)
		}
	}
	v, ok := w.get(t, o3, at, domain.ObjectViewKnown, domain.ObjectUnrecordedEstimate)
	if p, _ := prop(v, "qty"); !ok || p.Value.Number != 7 || !sameTime(p.KnownAt, w.e3) || p.KnownBasis != domain.KnownBasisEstimated {
		t.Errorf("estimate @T1: qty = %+v, want 7 known at its event time E3 (estimated)", p)
	}
	if _, ok := w.get(t, o3, w.t0, domain.ObjectViewKnown, domain.ObjectUnrecordedEstimate); ok {
		t.Error("estimate before the event time: O-3 found")
	}
	if v.AsOf == nil || v.AsOf.Unrecorded != domain.ObjectUnrecordedEstimate {
		t.Errorf("estimate answer = %+v", v.AsOf)
	}
	for _, at := range []time.Time{w.t0, w.t1} {
		v, ok := w.get(t, o3, at, domain.ObjectViewKnown, domain.ObjectUnrecordedAdmit)
		if p, _ := prop(v, "qty"); !ok || p.Value.Number != 7 || p.KnownBasis != domain.KnownBasisUnrecorded || !sameTime(p.KnownAt, w.l) {
			t.Errorf("admit @%s: qty = %+v, want 7 labelled unrecorded (known_at = learned L)", at, p)
		}
	}
	// A recorded value is the same under every option.
	for _, opt := range []string{domain.ObjectUnrecordedExclude, domain.ObjectUnrecordedEstimate, domain.ObjectUnrecordedAdmit} {
		v, _ := w.get(t, aoOrder+"/O-1", w.t1, domain.ObjectViewKnown, opt)
		if p, ok := prop(v, "status"); !ok || p.Value.Text != "a" || p.KnownBasis != domain.KnownBasisRecorded {
			t.Errorf("unrecorded %q: O-1 status = %+v, want a (recorded)", opt, p)
		}
	}
	// The option belongs to the known view: on another view it is refused, so
	// it can never change that view's answer.
	for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
		_, err := w.e.reader.GetAsOf(w.e.ctx, aoReader, w.ns, o3, domain.ObjectAsOf{At: at, View: view, Unrecorded: domain.ObjectUnrecordedAdmit})
		if !errors.Is(err, domain.ErrObjectsInvalid) {
			t.Errorf("%s with unrecorded=admit: %v, want ErrObjectsInvalid", view, err)
		}
	}
	if _, err := w.e.reader.GetAsOf(w.e.ctx, aoReader, w.ns, o3, domain.ObjectAsOf{At: at, View: domain.ObjectViewKnown, Unrecorded: "maybe"}); !errors.Is(err, domain.ErrObjectsInvalid) {
		t.Errorf("unrecorded=maybe: %v, want ErrObjectsInvalid", err)
	}
}
