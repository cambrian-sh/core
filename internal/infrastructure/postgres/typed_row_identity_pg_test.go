package postgres

import (
	"context"
	"encoding/hex"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0147 D17 step 2 (ENG-2475), through the real store on a migrated
// database (PG_TEST_DSN, migrations through 0080): a typed row's identity is
// stored as its parts and every external form is unchanged — every ref shape
// a writer sends reads back byte for byte (point, history, events, the
// catalog's listing), a replay is a no-op on the row-at-a-time path and on
// the chunk merge (I1b), retire/reinstate by ref find their rows, and a digest
// source revision is stored once, as 32 bytes.
func TestPg_D17_TypedRowIdentityRoundTripsThroughTheStore(t *testing.T) {
	f := newValueIdentityFixture(t)
	digest := strings.Repeat("c3", 32)
	type shape struct{ name, entity, ref string }
	shapes := []shape{
		{"digest", "vi-l0/d17-1", viPrefix + ":SO-D1:vi-l0/d17-1:ship_days@r3#" + digest},
		{"change-log id", "vi-l0/d17-2", viPrefix + ":SO-D2:vi-l0/d17-2:ship_days@r4#chg-42"},
		{"legacy", "vi-l0/d17-3", viPrefix + ":SO-D3:vi-l0/d17-3:ship_days@r2"},
		{"direct", "vi-l0/d17-4", viPrefix + ":direct-d4"},
		{"@r in the base", "vi-l0/d17-5", viPrefix + ":bob@rambler.ru:vi-l0/d17-5:ship_days@r1#" + digest},
		{"non-canonical", "vi-l0/d17-6", viPrefix + ":SO-D6@r007"},
	}
	ev := f.evidenceRow(t, "SO-D17", "rev-d17")
	obsOf := func(s shape, v float64) domain.Observation {
		id := domain.SplitTypedRowRef(s.ref)
		return domain.Observation{
			NamespaceID: "default", EntityID: s.entity, Predicate: "ship_days",
			Value: domain.StatementValue{Type: "number", Number: v}, OccurredAt: f.at, Confidence: 1,
			EvidenceID: ev, SourceRef: s.ref, TimeBasis: domain.TimeBasisEvent,
			// The clocks a mapping writer gives: the ref's own parts.
			TypedRowClocks: domain.TypedRowClocks{MappingRevision: id.MappingRevision, SourceRevision: id.SourceRevision()},
		}
	}
	for _, s := range shapes {
		if ins, err := f.events.RecordObservation(f.ctx, obsOf(s, 1)); err != nil || !ins {
			t.Fatalf("%s: inserted=%v err=%v", s.name, ins, err)
		}
	}
	for _, s := range shapes {
		ob, err := f.events.PointLookup(f.ctx, "default", s.entity, "ship_days")
		if err != nil || ob == nil {
			t.Fatalf("%s: point = %v, %v", s.name, ob, err)
		}
		want := domain.SplitTypedRowRef(s.ref)
		if ob.SourceRef != s.ref || ob.MappingRevision != want.MappingRevision || ob.SourceRevision != want.SourceRevision() {
			t.Errorf("%s: read back (%q, %d, %q), want (%q, %d, %q)", s.name, ob.SourceRef, ob.MappingRevision, ob.SourceRevision,
				s.ref, want.MappingRevision, want.SourceRevision())
		}
		hist, err := f.events.History(f.ctx, "default", s.entity, "ship_days", f.at.Add(-time.Hour), f.at.Add(time.Hour))
		if err != nil || len(hist) != 1 || hist[0].SourceRef != s.ref {
			t.Errorf("%s: history = %+v, %v", s.name, hist, err)
		}
		// A replay, row at a time: a no-op.
		if ins, err := f.events.RecordObservation(f.ctx, obsOf(s, 2)); err != nil || ins {
			t.Errorf("%s: replay inserted=%v err=%v, want a no-op", s.name, ins, err)
		}
	}
	// The digest is stored once, as its 32 bytes; no text beside it.
	var key []byte
	var text *string
	if err := f.pool.QueryRow(f.ctx, `SELECT source_revision_key, source_revision FROM observations WHERE entity_id = $1`,
		shapes[0].entity).Scan(&key, &text); err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(key) != digest || text != nil {
		t.Errorf("digest row stores key %x / text %v, want the 32 bytes and no text", key, text)
	}

	// I1b: the chunk merge sees the same identities — every row a replay —
	// and a new revision lands.
	edited := shape{"digest, new revision", shapes[0].entity, viPrefix + ":SO-D1:vi-l0/d17-1:ship_days@r3#" + strings.Repeat("d4", 32)}
	var rows []domain.TypedRow
	for _, s := range append(append([]shape{}, shapes...), edited) {
		ob := obsOf(s, 3)
		rows = append(rows, domain.TypedRow{Observation: &ob})
	}
	var inserted []bool
	if err := f.events.InTypedRowTx(f.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		var err error
		inserted, err = tx.MergeTypedRows(ctx, rows)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for i, ins := range inserted {
		if want := i == len(rows)-1; ins != want {
			t.Errorf("merge row %d (%s): inserted=%v, want %v", i, rows[i].Observation.SourceRef, ins, want)
		}
	}

	// Events: replay returns the first row's id; the listing renders the ref
	// and filters on it past the base.
	evRef := viPrefix + ":SO-D1@r3#" + digest
	event := domain.Event{NamespaceID: "default", Type: "d17_shipped", OccurredAt: f.at, EvidenceID: ev, SourceRef: evRef,
		Roles: []domain.EventRole{{Role: "order", EntityID: shapes[0].entity}}, TimeBasis: domain.TimeBasisEvent}
	id1, ins, err := f.events.RecordEvent(f.ctx, event)
	if err != nil || !ins {
		t.Fatalf("event: %v %v", ins, err)
	}
	id2, ins, err := f.events.RecordEvent(f.ctx, event)
	if err != nil || ins || id2 != id1 {
		t.Fatalf("event replay = (%s, %v, %v), want (%s, false, nil)", id2, ins, err, id1)
	}
	page, err := f.plane.Catalog(viScope).Events(f.ctx, domain.EventListFilter{Namespace: "default", SourceRefPrefix: viPrefix + ":SO-D1@r3#c3c3"})
	if err != nil || len(page.Events) != 1 || page.Events[0].SourceRef != evRef {
		t.Fatalf("events by a prefix reaching into the revision = %+v, %v", page.Events, err)
	}
	page, err = f.plane.Catalog(viScope).Events(f.ctx, domain.EventListFilter{Namespace: "default", SourceRefPrefix: viPrefix + ":SO-D1@r4"})
	if err != nil || len(page.Events) != 0 {
		t.Fatalf("events by another revision's prefix = %+v, %v; want none", page.Events, err)
	}

	// Retire / reinstate by ref, each shape.
	for _, s := range shapes {
		if s.entity == shapes[0].entity {
			continue // two revisions stored; covered by the edit above
		}
		if n, err := f.events.RetireRows(f.ctx, "default", []string{s.ref}, domain.RetireSuperseded, "mapping_revision:9"); err != nil || n != 1 {
			t.Fatalf("%s: retire = %d, %v", s.name, n, err)
		}
		if ob, err := f.events.PointLookup(f.ctx, "default", s.entity, "ship_days"); err != nil || ob != nil {
			t.Errorf("%s: a retired row still answers point (%v, %v)", s.name, ob, err)
		}
		if n, err := f.events.ReinstateRows(f.ctx, "default", []string{s.ref}); err != nil || n != 1 {
			t.Fatalf("%s: reinstate = %d, %v", s.name, n, err)
		}
		if ob, err := f.events.PointLookup(f.ctx, "default", s.entity, "ship_days"); err != nil || ob == nil || ob.SourceRef != s.ref {
			t.Errorf("%s: the reinstated row does not answer point (%v, %v)", s.name, ob, err)
		}
	}
	// The retirement rows render back to the refs they were called with.
	var logged []string
	r, err := f.pool.Query(f.ctx, `SELECT DISTINCT `+retirementRefSQL("l")+` FROM typed_row_retirement_log l WHERE base_ref LIKE 'vi-l0:%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var s string
		if err := r.Scan(&s); err != nil {
			t.Fatal(err)
		}
		logged = append(logged, s)
	}
	r.Close()
	if len(logged) != len(shapes)-1 {
		t.Errorf("retirement log refs = %v, want the %d retired refs", logged, len(shapes)-1)
	}
}

// Value identity under concurrent writers: many row-at-a-time writers and
// chunk merges racing on one identity store exactly one row, and exactly one
// of them reports it inserted.
func TestPg_D17_ConcurrentWritersStoreOneRowPerIdentity(t *testing.T) {
	f := newValueIdentityFixture(t)
	const entity = "vi-l0/d17-race"
	ref := viPrefix + ":SO-RACE:" + entity + ":ship_days@r2#" + strings.Repeat("e5", 32)
	ev := f.evidenceRow(t, "SO-RACE", "rev-race")
	ob := domain.Observation{NamespaceID: "default", EntityID: entity, Predicate: "ship_days",
		Value: domain.StatementValue{Type: "number", Number: 4}, OccurredAt: f.at, Confidence: 1,
		EvidenceID: ev, SourceRef: ref, TimeBasis: domain.TimeBasisEvent}
	const writers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	insertedCount := 0
	errs := make(chan error, 2*writers)
	for i := 0; i < writers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ins, err := f.events.RecordObservation(f.ctx, ob)
			if err != nil {
				errs <- err
				return
			}
			if ins {
				mu.Lock()
				insertedCount++
				mu.Unlock()
			}
		}()
		go func() {
			defer wg.Done()
			o := ob
			err := f.events.InTypedRowTx(f.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
				ins, err := tx.MergeTypedRows(ctx, []domain.TypedRow{{Observation: &o}})
				if err == nil && ins[0] {
					mu.Lock()
					insertedCount++
					mu.Unlock()
				}
				return err
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("writer: %v", err)
	}
	if insertedCount != 1 {
		t.Errorf("%d writers report inserting the identity, want exactly 1", insertedCount)
	}
	if n := scalarInt(t, f.pool, f.ctx, `SELECT count(*) FROM observations o WHERE `+refSQL("o")+` = $1`, ref); n != 1 {
		t.Errorf("%d rows stored for one identity, want 1", n)
	}
}
