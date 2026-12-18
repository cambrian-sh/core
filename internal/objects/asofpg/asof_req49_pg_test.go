package asofpg_test

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENGINE-REQ-49: the engine shall return an object's state as of a given time.
//
// Given an order whose status changed on 1 March
// When an agent reads the order as of 28 February
// Then it gets the status before the change
//
// Real path: the typed object reader's as-of read (objects.Reader.GetAsOf, the
// read behind GetObject with an as-of time) over a migrated Postgres. The two
// status values arrive from the source with the times the source recorded
// them, and the read uses the "known" view: what was known by that time.
//
// Scenario: ENGINE-REQ-49 As-of read
func TestPg_AsOfReadReturnsTheStatusBeforeTheChange(t *testing.T) {
	const ns = "req49"
	e := newAOEnv(t, ns)
	pub := []string{"public"}
	feb15 := time.Date(2026, 2, 15, 9, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	learned := time.Now().UTC().Truncate(time.Second)
	for i, w := range []struct {
		at     time.Time
		status string
	}{{feb15, "open"}, {mar1, "shipped"}} {
		ev := e.evidence(ns, ns+"-ev"+string(rune('a'+i)), "erp", pub, learned)
		v := txt(w.status)
		v.Predicate = "status"
		ob := domain.Observation{NamespaceID: ns, EntityID: aoOrder + "/PO-7", Predicate: "status", Value: v,
			OccurredAt: w.at, EvidenceID: ev, SourceRef: "req49-status-" + w.status}
		ob.SourceRecordedAt = w.at
		if _, err := e.events.RecordObservation(e.ctx, ob); err != nil {
			t.Fatal(err)
		}
	}
	status := func(at time.Time) string {
		t.Helper()
		v, err := e.reader.GetAsOf(e.ctx, aoReader, ns, aoOrder+"/PO-7", domain.ObjectAsOf{At: at, View: domain.ObjectViewKnown})
		if err != nil {
			t.Fatalf("as of %s: %v", at, err)
		}
		p, ok := prop(v, "status")
		if !ok {
			t.Fatalf("as of %s: no status in %+v", at, v.Properties)
		}
		return p.Value.Text
	}
	if got := status(time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC)); got != "open" {
		t.Fatalf("status as of 28 February = %q, want the status before the change (open)", got)
	}
	if got := status(time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)); got != "shipped" {
		t.Fatalf("status as of 2 March = %q, want shipped", got)
	}
}
