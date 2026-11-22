package asofpg_test

import (
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2666, through the REAL event store and the REAL reader: a source logged
// two changes of one field in the same second (Odoo's change log has second
// precision) and Cambrian stored the later change first. Every view, and the
// current read, must answer the later change — the source's change id orders
// same-second rows, not the insert order. A record read of the same time
// joining later must not change the answer.
func TestPg_SameSecondChangesFollowTheSourceChangeOrder(t *testing.T) {
	ns := "ao-samesec"
	e := newAOEnv(t, ns)
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	r1, r2 := base, base.Add(time.Second) // the second and third change share r2
	learned, learnedRecord := base.Add(2*time.Hour), base.Add(20*time.Hour)
	o := aoOrder + "/O-SS"
	pub := []string{"public"}
	ev1 := e.evidence(ns, ns+"-c101", "odoo", pub, learned)
	ev2 := e.evidence(ns, ns+"-c102", "odoo", pub, learned)
	ev3 := e.evidence(ns, ns+"-c103", "odoo", pub, learned)
	evRec := e.evidence(ns, ns+"-rec", "odoo", pub, learnedRecord)
	write := func(v string, at time.Time, recorded *time.Time, ev domain.EvidenceID, ref string) {
		t.Helper()
		val := txt(v)
		val.Predicate = "status"
		ob := domain.Observation{NamespaceID: ns, EntityID: o, Predicate: "status", Value: val, OccurredAt: at, EvidenceID: ev, SourceRef: ref}
		if recorded != nil {
			ob.SourceRecordedAt = *recorded
		}
		if _, err := e.events.RecordObservation(e.ctx, ob); err != nil {
			t.Fatal(err)
		}
	}
	write("jan-25", r1, &r1, ev1, "odoo:change_log:101:status@r1#101")
	// Stored out of the source's order: change 103 first, so 102 gets the larger insert id.
	write("feb-01", r2, &r2, ev3, "odoo:change_log:103:status@r1#103")
	write("jan-28", r2, &r2, ev2, "odoo:change_log:102:status@r1#102")

	status := func(at time.Time, view string) string {
		t.Helper()
		v, err := e.reader.GetAsOf(e.ctx, aoReader, ns, o, domain.ObjectAsOf{At: at, View: view})
		if err != nil {
			t.Fatalf("%s @%s: %v", view, at, err)
		}
		p, _ := prop(v, "status")
		return p.Value.Text
	}
	afterChanges := r2.Add(time.Hour)
	afterFill := time.Now().UTC().Add(time.Hour) // the observed view also needs the rows written (created_at) by T
	if got := status(afterChanges, domain.ObjectViewKnown); got != "feb-01" {
		t.Errorf("known after the third change = %q, want feb-01 (change 103)", got)
	}
	for _, view := range []string{domain.ObjectViewKnown, domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
		if got := status(afterFill, view); got != "feb-01" {
			t.Errorf("%s after the fill = %q, want feb-01", view, got)
		}
	}
	cur, err := e.reader.Get(e.ctx, aoReader, ns, o)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := prop(cur, "status"); p.Value.Text != "feb-01" {
		t.Errorf("current = %q, want feb-01", p.Value.Text)
	}

	// A record read (digest revision, no change id) of the same time, learned later.
	write("feb-01", r2, nil, evRec, "odoo:rec:SS@r1#"+strings.Repeat("ab", 32))
	for _, at := range []time.Time{afterChanges, learnedRecord.Add(time.Hour)} {
		if got := status(at, domain.ObjectViewKnown); got != "feb-01" {
			t.Errorf("known @%s with the record read = %q, want feb-01", at, got)
		}
	}
}
