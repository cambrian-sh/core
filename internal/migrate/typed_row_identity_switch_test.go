package migrate

import (
	"strings"
	"testing"
)

// ADR-0147 D17 step 2 (ENG-2475): 0079 fills and verifies the identity parts
// and is not destructive; 0080 moves the identity onto them and drops
// source_ref, so it carries the destructive marker (the runner snapshots a
// database with history before it, AGENTS.md §2.8).
func TestLoadMigrations_TypedRowIdentitySwitch(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	byVersion := map[int64]migration{}
	for _, m := range migs {
		byVersion[m.version] = m
	}
	fill, ok := byVersion[79]
	if !ok || fill.name != "typed_row_identity_fill" {
		t.Fatalf("migration 79 = %+v, want typed_row_identity_fill", fill)
	}
	if fill.destructive {
		t.Error("0079 only fills NULL columns from each row's own ref: it must not be destructive")
	}
	if !strings.Contains(fill.sql, NotDestructiveMarker+" fills NULL identity") {
		t.Error("0079 must carry the not-destructive marker naming what it fills")
	}
	for _, want := range []string{
		"CREATE OR REPLACE FUNCTION typed_row_identity_parts",
		"RAISE EXCEPTION",                                    // the verification refuses
		"INSERT INTO typed_row_clock_backfill",               // the clock walker is marked done
		"DISABLE TRIGGER typed_row_retirement_log_no_update", // the append-only log, for the fill only
		"ENABLE TRIGGER typed_row_retirement_log_no_update",
		"ALTER TABLE typed_row_retirements ADD COLUMN IF NOT EXISTS source_revision_text",
	} {
		if !strings.Contains(fill.sql, want) {
			t.Errorf("0079 lacks %q", want)
		}
	}
	for _, line := range strings.Split(fill.sql, "\n") {
		l := strings.ToUpper(strings.TrimSpace(line))
		if strings.HasPrefix(l, "--") {
			continue
		}
		if strings.Contains(l, "DROP ") || strings.Contains(l, "DELETE ") || strings.Contains(l, "TRUNCATE") {
			t.Errorf("0079 must drop and delete nothing: %q", line)
		}
	}

	sw, ok := byVersion[80]
	if !ok || sw.name != "typed_row_identity_switch" {
		t.Fatalf("migration 80 = %+v, want typed_row_identity_switch", sw)
	}
	if !sw.destructive || !IsDestructive(sw.sql) {
		t.Error("0080 drops source_ref: it must carry the destructive marker")
	}
	for _, want := range []string{
		"ALTER TABLE observations DROP COLUMN IF EXISTS source_ref",
		"ALTER TABLE events DROP COLUMN IF EXISTS source_ref",
		"ALTER TABLE typed_row_retirements DROP COLUMN IF EXISTS source_ref",
		"ALTER TABLE typed_row_retirement_log DROP COLUMN IF EXISTS source_ref",
		"CREATE UNIQUE INDEX IF NOT EXISTS observations_identity_uniq",
		"CREATE UNIQUE INDEX IF NOT EXISTS events_identity_uniq",
		"PRIMARY KEY (namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text)",
		"DROP TRIGGER IF EXISTS typed_row_identity_split ON observations",
		"DROP FUNCTION IF EXISTS typed_row_identity_parts(text)",
	} {
		if !strings.Contains(sw.sql, want) {
			t.Errorf("0080 lacks %q", want)
		}
	}
	// The new unique index exists before the old one is dropped.
	if strings.Index(sw.sql, "CREATE UNIQUE INDEX IF NOT EXISTS observations_identity_uniq") > strings.Index(sw.sql, "DROP INDEX IF EXISTS observations_source_ref_uniq") {
		t.Error("0080 must build observations_identity_uniq before dropping observations_source_ref_uniq")
	}
}
