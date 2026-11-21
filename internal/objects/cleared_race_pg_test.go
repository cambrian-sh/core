package objects_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// X4 (ADR-0161 D6, ENG-2424): a clear (the live lane: one RecordObservation)
// and a new value (the history lane: a chunk merge) of the same property,
// delivered concurrently: every object row afterwards is the one a replay of
// its history computes (exactly one winner by the D6 rule, the same on
// replay), and a retried clear creates nothing new. Meaningful under -race.
func TestPg_A1_X4_ConcurrentClearAndValue(t *testing.T) {
	e := newLPEnv(t, "lptest-cleared-x4")
	e.seedEvidence("clrx-")
	south := fixtureEvidenceID("clrx-south")
	const n = 24
	ent := func(i int) string { return fmt.Sprintf("%s/x4-%02d", lpOrder, i) }
	for i := 0; i < n; i++ {
		e.mustObserve(ent(i), "status", txt("open"), 0, south, fmt.Sprintf("x4-%d-r0", i))
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2*n)
	for i := 0; i < n; i++ {
		wg.Add(2)
		clearAt, valueAt := time.Hour, 2*time.Hour
		if i%2 == 1 { // half the races the clear happened later
			clearAt, valueAt = 2*time.Hour, time.Hour
		}
		go func(i int) {
			defer wg.Done()
			if err := e.observe(ent(i), "status", clearedV(), clearAt, south, fmt.Sprintf("x4-%d-clear", i)); err != nil &&
				!errors.Is(err, domain.ErrNothingToClear) {
				errs <- err
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			v := txt("shipped")
			v.Predicate = "status"
			row := domain.TypedRow{Observation: &domain.Observation{NamespaceID: e.ns, EntityID: ent(i), Predicate: "status",
				Value: v, OccurredAt: base.Add(valueAt), EvidenceID: south, SourceRef: fmt.Sprintf("x4-%d-value", i)}}
			errs <- e.events.InTypedRowTx(e.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
				_, err := tx.MergeChunk(ctx, []domain.TypedRow{row}, nil)
				return err
			})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i++ {
		v, err := e.reader.Get(e.ctx, domain.ScopeMaintenance, e.ns, ent(i))
		if err != nil {
			t.Fatal(err)
		}
		p := findProp(v, "status")
		if i%2 == 0 && (p == nil || p.Value.Text != "shipped") {
			t.Fatalf("%s: the later value wins over the earlier clear: %+v", ent(i), p)
		}
		if i%2 == 1 && p != nil {
			t.Fatalf("%s: the later clear wins: %+v", ent(i), p)
		}
	}
	// The same on replay.
	before := e.rows(lpOrder)
	if _, err := e.pool.Exec(e.ctx, `DELETE FROM objects_lporder WHERE namespace_id = $1`, e.ns); err != nil {
		t.Fatal(err)
	}
	var tbl objects.Table
	for _, tb := range objects.PlanTables([]*domain.OntologySnapshot{e.onto.Current(e.ns)}) {
		if tb.Kind == lpOrder {
			tbl = tb
		}
	}
	if _, err := objects.Rebuild(e.ctx, e.pool, e.onto, tbl); err != nil {
		t.Fatal(err)
	}
	if after := e.rows(lpOrder); !reflect.DeepEqual(after, before) {
		t.Fatalf("replay differs from the concurrent result:\nbefore %v\nafter  %v", before, after)
	}
	// A retried clear creates nothing new.
	count := func() int {
		var c int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1 AND value_type = 'cleared'`, e.ns).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c0 := count()
	for i := 0; i < n; i++ {
		clearAt := time.Hour
		if i%2 == 1 {
			clearAt = 2 * time.Hour
		}
		if err := e.observe(ent(i), "status", clearedV(), clearAt, south, fmt.Sprintf("x4-%d-clear", i)); err != nil && !errors.Is(err, domain.ErrNothingToClear) {
			t.Fatal(err)
		}
	}
	if c := count(); c != c0 {
		t.Fatalf("retried clears wrote %d new rows", c-c0)
	}
}
