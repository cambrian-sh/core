package migrate

import (
	"strings"
	"testing"
)

// 0070_typed_row_retirement_log.sql (ADR-0161 D5, D11; ENG-2322): an additive log
// table, not destructive.
func TestLoadMigrations_Includes0070TypedRowRetirementLog(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 70 {
			continue
		}
		if m.name != "typed_row_retirement_log" {
			t.Fatalf("migration 70 is %q", m.name)
		}
		if IsDestructive(m.sql) {
			t.Error("0070 only adds a table and copies rows into it: it must not carry the destructive marker")
		}
		if !strings.Contains(m.sql, NotDestructiveMarker+" adds a log table") {
			t.Error("0070 must carry the not-destructive marker naming what it adds")
		}
		return
	}
	t.Fatal("0070_typed_row_retirement_log is not embedded")
}

// On a database holding 0037 retirements, 0070 turns each into log entries — a
// retire, plus a reinstate where reinstated_at is set — leaves
// typed_row_retirements as it was, refuses an UPDATE of an entry, and is
// idempotent.
func TestTypedRowRetirementLog0070_ExistingRetirementsBecomeEntries_Pg(t *testing.T) {
	ctx, pool, _ := guardPool(t)
	applyThrough(ctx, t, pool, 69)
	if _, err := pool.Exec(ctx, `INSERT INTO typed_row_retirements (source_ref, reason, retired_by, retired_at, reinstated_at) VALUES
		('r-reinstated', 'superseded', 'mapping_revision:4', '2026-03-05T11:00:00Z', '2026-03-05T12:00:00Z'),
		('r-retired', 'source_deleted', 'ev-tomb', '2026-03-05T11:00:00Z', NULL)`); err != nil {
		t.Fatal(err)
	}

	applyThrough(ctx, t, pool, 70)

	want := map[string]int{
		`SELECT count(*) FROM typed_row_retirement_log WHERE source_ref = 'r-reinstated' AND kind = 'retire'
			AND reason = 'superseded' AND retired_by = 'mapping_revision:4' AND at = '2026-03-05T11:00:00Z'`: 1,
		`SELECT count(*) FROM typed_row_retirement_log WHERE source_ref = 'r-reinstated' AND kind = 'reinstate'
			AND at = '2026-03-05T12:00:00Z'`: 1,
		`SELECT count(*) FROM typed_row_retirement_log WHERE source_ref = 'r-retired' AND kind = 'retire'
			AND reason = 'source_deleted' AND retired_by = 'ev-tomb'`: 1,
		`SELECT count(*) FROM typed_row_retirement_log WHERE source_ref = 'r-retired' AND kind = 'reinstate'`: 0,
		`SELECT count(*) FROM typed_row_retirements`:                                                          2,
	}
	for q, n := range want {
		if got := count(ctx, t, pool, q); got != n {
			t.Errorf("%s = %d, want %d", q, got, n)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE typed_row_retirement_log SET reason = 'x'`); err == nil ||
		!strings.Contains(err.Error(), "append-only") {
		t.Errorf("UPDATE of a log entry = %v, want the append-only refusal", err)
	}

	migs, err := loadMigrations(splitTestDim)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version == 70 {
			if _, err := pool.Exec(ctx, m.sql); err != nil {
				t.Fatalf("0070 is not idempotent: %v", err)
			}
		}
	}
	if got := count(ctx, t, pool, `SELECT count(*) FROM typed_row_retirement_log`); got != 3 {
		t.Errorf("log entries after re-running 0070 = %d, want 3", got)
	}
}
