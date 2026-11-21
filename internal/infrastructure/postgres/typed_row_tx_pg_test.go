package postgres

// PgEventStore.InTypedRowTx (ADR-0161 D5, ENG-2322): typed-row writes, retirements
// and the caller's own statements commit together or not at all, and a refused
// write inside the transaction undoes only itself (savepoint). Reuses the value
// identity fixture (vi-l0 refs); the file name sorts before
// migration_guard_test.go for the same reason.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

func (f *viFixture) obs(ev domain.EvidenceID, ref, entity string, v float64) domain.Observation {
	return domain.Observation{
		NamespaceID: "default", EntityID: entity, Predicate: "ship_days",
		Value: domain.StatementValue{Type: "number", Number: v}, OccurredAt: f.at,
		Confidence: 1, EvidenceID: ev, SourceRef: ref, TimeBasis: domain.TimeBasisEvent,
	}
}

func TestPg_TypedRowTx_WritesAndRetirementsCommitTogether(t *testing.T) {
	f := newValueIdentityFixture(t)
	const entity = "vi-l0/order-tx1"
	ev := f.evidenceRow(t, "SO-TX1", "rev-a")
	oldRef := viPrefix + ":SO-TX1:" + entity + ":ship_days@r1#rev-a"
	newRef := viPrefix + ":SO-TX1:" + entity + ":ship_days@r2#rev-a"
	f.observe(t, ev, oldRef, entity, 5, domain.TimeBasisEvent)

	err := f.events.InTypedRowTx(f.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		if ins, err := tx.RecordObservation(ctx, f.obs(ev, newRef, entity, 6)); err != nil || !ins {
			t.Fatalf("record in tx: %v %v", ins, err)
		}
		if n, err := tx.RetireRows(ctx, "default", []string{oldRef}, domain.RetireSuperseded, "mapping_revision:2"); err != nil || n != 1 {
			t.Fatalf("retire in tx: %d %v", n, err)
		}
		// The caller's own statement and query in the same transaction see
		// the uncommitted rows.
		var seen int
		if err := tx.Query(ctx, `SELECT count(*) FROM observations WHERE `+refSQL("observations")+` = $1`, []any{newRef},
			func(scan func(...any) error) error { return scan(&seen) }); err != nil || seen != 1 {
			t.Fatalf("query in tx: %d %v", seen, err)
		}
		if n, err := tx.Exec(ctx, `SELECT 1`); err != nil || n != 1 {
			t.Fatalf("exec in tx: %d %v", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.count(t, entity); got != 1 {
		t.Fatalf("counted rows after the committed swap = %v, want 1 (the new revision)", got)
	}
	if n := scalarInt(t, f.pool, f.ctx, `SELECT count(*) FROM typed_row_retirement_log l WHERE `+retirementRefSQL("l")+` = $1 AND kind = 'retire'`, oldRef); n != 1 {
		t.Fatalf("log entries for the retired ref = %d, want 1", n)
	}
}

func TestPg_TypedRowTx_AnErrorRollsEverythingBack(t *testing.T) {
	f := newValueIdentityFixture(t)
	const entity = "vi-l0/order-tx2"
	ev := f.evidenceRow(t, "SO-TX2", "rev-a")
	oldRef := viPrefix + ":SO-TX2:" + entity + ":ship_days@r1#rev-a"
	newRef := viPrefix + ":SO-TX2:" + entity + ":ship_days@r2#rev-a"
	f.observe(t, ev, oldRef, entity, 5, domain.TimeBasisEvent)

	boom := errors.New("interrupted between the write and the retirement")
	err := f.events.InTypedRowTx(f.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		if _, err := tx.RecordObservation(ctx, f.obs(ev, newRef, entity, 6)); err != nil {
			return err
		}
		if _, err := tx.RetireRows(ctx, "default", []string{oldRef}, domain.RetireSuperseded, "mapping_revision:2"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("InTypedRowTx = %v, want the callback's error", err)
	}
	if n := scalarInt(t, f.pool, f.ctx, `SELECT count(*) FROM observations WHERE `+refSQL("observations")+` = $1`, newRef); n != 0 {
		t.Fatalf("new-revision rows after the rollback = %d, want 0", n)
	}
	if n := scalarInt(t, f.pool, f.ctx, `SELECT count(*) FROM typed_row_retirement_log l WHERE `+retirementRefSQL("l")+` = $1`, oldRef); n != 0 {
		t.Fatalf("log entries after the rollback = %d, want 0", n)
	}
	if got := f.count(t, entity); got != 1 {
		t.Fatalf("counted rows after the rollback = %v, want the old revision's 1", got)
	}
}

// A refused write inside the transaction (here: an unknown retirement reason,
// and a failing statement) undoes itself only; the transaction goes on and
// commits what came before and after.
func TestPg_TypedRowTx_ARefusedWriteUndoesOnlyItself(t *testing.T) {
	f := newValueIdentityFixture(t)
	const entity = "vi-l0/order-tx3"
	ev := f.evidenceRow(t, "SO-TX3", "rev-a")
	ref1 := viPrefix + ":SO-TX3:" + entity + ":ship_days@r1#rev-a"
	ref2 := viPrefix + ":SO-TX3:" + entity + ":ship_days@r1#rev-b"
	err := f.events.InTypedRowTx(f.ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		if _, err := tx.RecordObservation(ctx, f.obs(ev, ref1, entity, 1)); err != nil {
			return err
		}
		if _, err := tx.RetireRows(ctx, "default", []string{ref1}, "bogus", "x"); err == nil ||
			!strings.Contains(err.Error(), "unknown reason") {
			t.Fatalf("an unknown reason must be refused, got %v", err)
		}
		bad := f.obs(fixtureEvidenceID("ev-does-not-exist"), ref2, entity, 2)
		bad.Value = domain.StatementValue{Type: "nonsense"}
		if _, err := tx.RecordObservation(ctx, bad); err == nil {
			t.Fatal("an unknown value type must be refused")
		}
		_, err := tx.RecordObservation(ctx, f.obs(ev, ref2, entity, 2))
		return err
	})
	if err != nil {
		t.Fatalf("the transaction must survive refused writes: %v", err)
	}
	if got := f.count(t, entity); got != 2 {
		t.Fatalf("counted rows = %v, want both good writes", got)
	}
}
