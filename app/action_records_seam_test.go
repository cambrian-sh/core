package app

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// KernelServices.ActionRecords (ADR-0154 D1, ADR-0169 D13): premium's action
// executor reaches the one durable action record through it. Without a
// database there is none, and the field stays nil rather than a store of the
// plugin's own.
func TestNewActionRecordStore_NilWithoutPool(t *testing.T) {
	if s := NewActionRecordStore(context.Background(), nil); s != nil {
		t.Fatalf("a store without a pool: %T", s)
	}
}

// On a migrated database the seam is the Postgres record the hub and the tool
// plane use: a record written through it reads back through a second store
// over the same pool, and the D5 lifecycle is enforced. Needs PG_TEST_DSN
// naming a disposable database (migrated by the test).
func TestPg_NewActionRecordStore_IsTheSharedDurableRecord(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t) // skips without PG_TEST_DSN; migrates it to HEAD
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	a := NewActionRecordStore(ctx, pool)
	if a == nil {
		t.Fatal("a migrated database gave no action record store")
	}
	const key = "action:seam-test:1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM action_records WHERE key = $1`, key) // test-only cleanup of its own row
	})
	if _, _, err := a.Record(ctx, domain.DurableAction{Key: key, Tool: "action:expedite_order@1", ArgsHash: "sha256:x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Advance(ctx, key, domain.ActionStateApproved, domain.ActionUpdate{}); err != nil {
		t.Fatal(err)
	}
	b := NewActionRecordStore(ctx, pool)
	got, err := b.Get(ctx, key)
	if err != nil || got.State != domain.ActionStateApproved {
		t.Fatalf("read back through a second store: %+v (%v)", got, err)
	}
	if _, err := b.Advance(ctx, key, domain.ActionStateConfirmed, domain.ActionUpdate{}); err == nil {
		t.Fatal("approved -> confirmed was allowed; the D5 lifecycle must be enforced")
	}
}
