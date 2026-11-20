package migrate

import (
	"strings"
	"testing"
)

// 0068_typed_row_clocks.sql (ADR-0161 D5, D11; ENG-2319): additive columns and a
// progress table, not destructive, no backfill in the file (the kernel's
// background backfill owns that, postgres.PgTypedRowClockBackfill).
func TestLoadMigrations_Includes0068TypedRowClocks(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 68 {
			continue
		}
		if m.name != "typed_row_clocks" {
			t.Fatalf("migration 68 is %q", m.name)
		}
		if IsDestructive(m.sql) {
			t.Error("0068 only adds columns and a table: it must not carry the destructive marker")
		}
		if !strings.Contains(m.sql, NotDestructiveMarker+" adds columns") {
			t.Error("0068 must carry the not-destructive marker naming what it adds")
		}
		for _, line := range strings.Split(m.sql, "\n") {
			l := strings.ToUpper(strings.TrimSpace(line))
			if !strings.HasPrefix(l, "--") && (strings.Contains(l, "DROP ") || strings.Contains(l, "DELETE ") || strings.Contains(l, "UPDATE ")) {
				t.Errorf("0068 must be additive with no in-file backfill: %q", line)
			}
		}
		return
	}
	t.Fatal("0068_typed_row_clocks is not embedded")
}

// On a database that already holds typed rows, 0068 leaves every row in place with
// its clocks NULL (unknown) and marks it clocks_backfill_pending, in the
// observations partitions too; a row inserted afterwards is NOT pending (the
// default flips to false), and the migration is idempotent.
func TestTypedRowClocks0068_ExistingRowsArePendingNewRowsAreNot_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 67)
	for _, q := range []string{
		`INSERT INTO evidence (id, source_id, source_key, source_revision, content_hash) VALUES ('ev-1', 's', 'k', '1', 'h1')`,
		`INSERT INTO events (id, event_type, occurred_at, evidence_id, source_ref) VALUES ('evt-1', 'transfer', now(), 'ev-1', 'r1@r2#1')`,
		`INSERT INTO observations (entity_id, predicate, value_type, value_text, occurred_at, evidence_id, source_ref)
			VALUES ('customer/c1', 'status', 'text', 'gold', now(), 'ev-1', 'r1@r2#1')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}

	applyThrough(ctx, t, pool, 68)

	for _, q := range []string{
		`SELECT count(*) FROM events WHERE id = 'evt-1' AND clocks_backfill_pending
			AND mapping_revision IS NULL AND source_revision IS NULL AND learned_at IS NULL AND source_recorded_at IS NULL`,
		`SELECT count(*) FROM observations_default WHERE entity_id = 'customer/c1' AND clocks_backfill_pending
			AND mapping_revision IS NULL AND source_revision IS NULL AND unit IS NULL AND learned_at IS NULL AND source_recorded_at IS NULL`,
	} {
		if n := count(ctx, t, pool, q); n != 1 {
			t.Errorf("%s = %d, want 1 (existing rows keep NULL clocks and are owed a backfill)", q, n)
		}
	}
	for _, q := range []string{
		`INSERT INTO events (id, event_type, occurred_at, source_ref) VALUES ('evt-2', 'transfer', now(), 'r2')`,
		`INSERT INTO observations (entity_id, predicate, value_type, value_text, occurred_at, source_ref)
			VALUES ('customer/c2', 'status', 'text', 'gold', now(), 'r2')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`SELECT count(*) FROM events WHERE id = 'evt-2' AND NOT clocks_backfill_pending`,
		`SELECT count(*) FROM observations WHERE entity_id = 'customer/c2' AND NOT clocks_backfill_pending`,
	} {
		if n := count(ctx, t, pool, q); n != 1 {
			t.Errorf("%s = %d, want 1 (a row written after 0068 is never pending)", q, n)
		}
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM typed_row_clock_backfill`); n != 0 {
		t.Errorf("typed_row_clock_backfill has %d rows straight after the migration, want 0", n)
	}
	migs, err := loadMigrations(splitTestDim)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version == 68 {
			if _, err := pool.Exec(ctx, m.sql); err != nil {
				t.Fatalf("0068 is not idempotent: %v", err)
			}
		}
	}
	if n := count(ctx, t, pool, `SELECT count(*) FROM events WHERE id = 'evt-1' AND clocks_backfill_pending`); n != 1 {
		t.Error("re-running 0068 changed an existing row's pending mark")
	}
}
