package postgres

// The typed-row clock backfill on a database migrated to HEAD (ENG-2580).
// Migration 0080 drops source_ref, which the backfill's batch statement parses;
// 0079 fills every clock first and marks both tables done. These tests pin that
// a kernel booting on a post-0080 schema never runs that statement: not on a
// fresh database (0079's progress rows), and not when the progress rows are
// missing either (nothing is pending, so the backfill finishes at once).

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

func requireNoSourceRef(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	for _, table := range clockBackfillTables {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 AND column_name = 'source_ref'`, table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("public.%s still has source_ref: this test needs a schema at or past 0080", table)
		}
	}
}

// A fresh database at HEAD: the backfill finishes without an error and leaves
// both progress rows done.
func TestPg_TypedRowClockBackfill_FreshHeadDatabaseFinishes(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	requireNoSourceRef(t, pool)

	if err := NewPgTypedRowClockBackfill(pool, nil).RunToCompletion(ctx); err != nil {
		t.Fatalf("backfill on a database at HEAD: %v", err)
	}
	for _, table := range clockBackfillTables {
		var done bool
		if err := pool.QueryRow(ctx, `SELECT done_at IS NOT NULL FROM typed_row_clock_backfill
			WHERE table_name = $1`, table).Scan(&done); err != nil {
			t.Fatalf("%s progress row: %v", table, err)
		}
		if !done {
			t.Fatalf("%s progress row not done after the backfill", table)
		}
	}
}

// A database at HEAD whose progress rows are missing (an empty progress table
// shadows the migrated one; observations and events stay the migrated,
// post-0080 tables): nothing is pending, so the backfill marks both tables done
// without parsing source_ref.
func TestPg_TypedRowClockBackfill_MissingProgressRowsNeverReadSourceRef(t *testing.T) {
	pool, ctx := pgscratch.Pool(t, "clock_backfill_head", pgscratch.Options{Shadow: true})
	requireNoSourceRef(t, pool)
	if _, err := pool.Exec(ctx, `CREATE TABLE clock_backfill_head.typed_row_clock_backfill
		(LIKE public.typed_row_clock_backfill INCLUDING ALL)`); err != nil {
		t.Fatal(err)
	}
	for _, table := range clockBackfillTables {
		var pending int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.`+table+` WHERE clocks_backfill_pending`).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending != 0 {
			t.Fatalf("public.%s has %d pending rows after 0079", table, pending)
		}
	}

	b := NewPgTypedRowClockBackfill(pool, nil)
	for _, table := range clockBackfillTables {
		step, err := b.Step(ctx, table)
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if !step.Done || !step.Finished || step.Scanned != 0 || step.Filled != 0 {
			t.Fatalf("%s step = %+v, want done at once, nothing scanned", table, step)
		}
	}
	var done int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM clock_backfill_head.typed_row_clock_backfill
		WHERE done_at IS NOT NULL`).Scan(&done); err != nil {
		t.Fatal(err)
	}
	if done != len(clockBackfillTables) {
		t.Fatalf("done progress rows = %d, want %d", done, len(clockBackfillTables))
	}
}
