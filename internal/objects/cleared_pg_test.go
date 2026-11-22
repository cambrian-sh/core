package objects_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

func clearedV() domain.StatementValue { return domain.StatementValue{Type: domain.ValueTypeCleared} }

func (e *lpEnv) clearRows(entity, pred string) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1 AND entity_id = $2
		AND predicate = $3 AND value_type = 'cleared'`, e.ns, entity, pred).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// dbNow is the database clock. Typed rows are stamped with it (created_at),
// so an as-of time taken from the test's own clock can fall before a row
// written just earlier when the container's clock runs ahead (ENG-2618: the
// commit gate saw it fail that way).
func (e *lpEnv) dbNow() time.Time {
	e.t.Helper()
	var at time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
		e.t.Fatal(err)
	}
	return at.UTC()
}

func findProp(v domain.ObjectView, name string) *domain.ObjectProperty {
	for i := range v.Properties {
		if v.Properties[i].Property == name {
			return &v.Properties[i]
		}
	}
	return nil
}

// U16 write side + U15 read side through the real store and reader (ADR-0161
// D5/D6, ENG-2424): a clear lands only when the same source's current value
// is a value; a second empty delivery and a retry write nothing; GetObject
// shows no value and "cleared at T (source S)" only to a reader who may read
// the clearing row; ListObjects sees no value (is_null); another source's
// value is untouched; the timeline shows set and cleared; an as-of read
// before the clear shows the value; a later value wins again.
func TestPg_A1_U15U16_ClearedValueThroughTheStore(t *testing.T) {
	e := newLPEnv(t, "lptest-cleared")
	e.seedEvidence("clr-")
	south, north := fixtureEvidenceID("clr-south"), fixtureEvidenceID("clr-north")
	o := lpOrder + "/c1"

	// Always empty: nothing to clear, nothing written.
	if err := e.observe(o, "status", clearedV(), 0, south, "c1-status-r0"); !errors.Is(err, domain.ErrNothingToClear) {
		t.Fatalf("always empty: %v, want ErrNothingToClear", err)
	}
	if n := e.clearRows(o, "status"); n != 0 {
		t.Fatalf("a property that never had a value took %d cleared rows", n)
	}
	e.mustObserve(o, "status", txt("open"), time.Hour, south, "c1-status-r1")
	e.mustObserve(o, "total", num(5), time.Hour, north, "c1-total-n1") // another source
	e.mustObserve(o, "total", num(7), time.Hour, south, "c1-total-s1") // south's total
	beforeClear := e.dbNow()
	e.mustObserve(o, "status", clearedV(), 2*time.Hour, south, "c1-status-r2")
	e.mustObserve(o, "total", clearedV(), 2*time.Hour, south, "c1-total-s2")
	if n := e.clearRows(o, "status"); n != 1 {
		t.Fatalf("one clear after a value, got %d", n)
	}
	// Retry (same identity): already stored. A second empty delivery: nothing to clear.
	e.mustObserve(o, "status", clearedV(), 2*time.Hour, south, "c1-status-r2")
	if err := e.observe(o, "status", clearedV(), 3*time.Hour, south, "c1-status-r3"); !errors.Is(err, domain.ErrNothingToClear) {
		t.Fatalf("second empty delivery: %v, want ErrNothingToClear", err)
	}
	if n := e.clearRows(o, "status"); n != 1 {
		t.Fatalf("retry / second empty delivery wrote a clear: %d", n)
	}

	v, err := e.reader.Get(e.ctx, domain.ScopeMaintenance, e.ns, o)
	if err != nil {
		t.Fatal(err)
	}
	if p := findProp(v, "status"); p != nil {
		t.Fatalf("a cleared property has no value: %+v", p)
	}
	if p := findProp(v, "total"); p == nil || p.Value.Number != 5 || p.Source != "crm" || p.Conflict {
		t.Fatalf("south's clear leaves north's total standing, with no conflict: %+v", p)
	}
	var cl *domain.ObjectCleared
	for i := range v.Cleared {
		if v.Cleared[i].Property == "status" {
			cl = &v.Cleared[i]
		}
	}
	if cl == nil || cl.Source != "erp" || !cl.At.Equal(base.Add(2*time.Hour)) || cl.EvidenceID != string(south) {
		t.Fatalf("cleared at T (source S): %+v", v.Cleared)
	}
	sawSet, sawClear := false, false
	for _, x := range v.Timeline {
		if x.Property == "status" && x.Value.Type == "text" {
			sawSet = true
		}
		if x.Property == "status" && x.Value.Type == domain.ValueTypeCleared {
			sawClear = true
		}
	}
	if !sawSet || !sawClear {
		t.Fatalf("history shows set and cleared: %+v", v.Timeline)
	}
	// North may not read south's clearing row: no marker.
	if vn, err := e.reader.Get(e.ctx, northOnly, e.ns, o); err == nil {
		for _, c := range vn.Cleared {
			t.Fatalf("north sees south's clear: %+v", c)
		}
	}
	// ListObjects: no value.
	res := e.list(t, domain.ScopeMaintenance, domain.ObjectsQuery{Kind: lpOrder,
		Where: []domain.ObjectCondition{{Property: "status", Op: domain.ObjectOpIsNull}}})
	if len(res.Rows) != 1 || res.Rows[0].EntityID != o {
		t.Fatalf("is_null matches the cleared property: %+v", res.Rows)
	}
	// As of before the clear: the value. As of now: no value, cleared.
	av, err := e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, e.ns, o, domain.ObjectAsOf{At: beforeClear, View: domain.ObjectViewObserved})
	if err != nil {
		t.Fatal(err)
	}
	if p := findProp(av, "status"); p == nil || p.Value.Text != "open" || len(av.Cleared) != 0 {
		t.Fatalf("as of before the clear: %+v cleared %+v", p, av.Cleared)
	}
	for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
		av, err = e.reader.GetAsOf(e.ctx, domain.ScopeMaintenance, e.ns, o, domain.ObjectAsOf{At: e.dbNow(), View: view})
		if err != nil {
			t.Fatal(err)
		}
		if p := findProp(av, "status"); p != nil || len(av.Cleared) == 0 {
			t.Fatalf("%s as of now: no value, cleared: %+v %+v", view, p, av.Cleared)
		}
	}
	// Re-set: a later value wins over the clear.
	e.mustObserve(o, "status", txt("shipped"), 4*time.Hour, south, "c1-status-r4")
	v, err = e.reader.Get(e.ctx, domain.ScopeMaintenance, e.ns, o)
	if err != nil {
		t.Fatal(err)
	}
	if p := findProp(v, "status"); p == nil || p.Value.Text != "shipped" {
		t.Fatalf("re-set: %+v", p)
	}
	for _, c := range v.Cleared {
		if c.Property == "status" {
			t.Fatalf("re-set still marked cleared: %+v", c)
		}
	}
}

// U16 in the bulk merge: one chunk holding set, clear, clear of one property
// (an entity's revisions share a chunk) writes exactly the rows the per-row
// path writes — the second clear finds the first and writes nothing, and a
// clear of a property that never had a value writes nothing.
func TestPg_A1_U16_BulkMergeClearsLikeRowByRow(t *testing.T) {
	e := newLPEnv(t, "lptest-cleared-bulk")
	e.seedEvidence("clrb-")
	south := fixtureEvidenceID("clrb-south")
	mk := func(entity string, v domain.StatementValue, at time.Duration, ref string) domain.TypedRow {
		v.Predicate = "status"
		return domain.TypedRow{Observation: &domain.Observation{NamespaceID: e.ns, EntityID: entity, Predicate: "status",
			Value: v, OccurredAt: base.Add(at), EvidenceID: south, SourceRef: ref}}
	}
	rows := []domain.TypedRow{
		mk(lpOrder+"/b0", clearedV(), 0, "b0-r0"), // never had a value
		mk(lpOrder+"/b1", txt("open"), time.Hour, "b1-r1"),
		mk(lpOrder+"/b1", clearedV(), 2*time.Hour, "b1-r2"),
		mk(lpOrder+"/b1", clearedV(), 3*time.Hour, "b1-r3"),
	}
	merge := func() domain.ChunkMerge {
		var m domain.ChunkMerge
		err := e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
			for i, v := range tx.CheckTypedRows(ctx, rows) {
				if v != nil {
					return fmt.Errorf("row %d: %w", i, v)
				}
			}
			var err error
			m, err = tx.MergeChunk(ctx, rows, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := merge()
	if fmt.Sprint(m.Inserted) != "[false true true false]" || fmt.Sprint(m.Skipped) != "[true false false true]" {
		t.Fatalf("inserted %v skipped %v, want [false true true false] / [true false false true]", m.Inserted, m.Skipped)
	}
	// The same chunk again (a retry): nothing new; the stored clear is
	// already stored, not skipped.
	m = merge()
	if fmt.Sprint(m.Inserted) != "[false false false false]" || fmt.Sprint(m.Skipped) != "[true false false true]" {
		t.Fatalf("retry: inserted %v skipped %v", m.Inserted, m.Skipped)
	}
	v, err := e.reader.Get(e.ctx, domain.ScopeMaintenance, e.ns, lpOrder+"/b1")
	if err != nil {
		t.Fatal(err)
	}
	if findProp(v, "status") != nil || len(v.Cleared) != 1 {
		t.Fatalf("bulk-merged clear reads as no value: %+v %+v", v.Properties, v.Cleared)
	}
}
