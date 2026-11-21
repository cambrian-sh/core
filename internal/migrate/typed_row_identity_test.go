package migrate

import (
	"strings"
	"testing"
)

// 0078_typed_row_identity_columns.sql (ADR-0147 D17 step 1, ENG-2472):
// additive columns, a progress table and an insert trigger; not destructive,
// no backfill in the file (0079 fills and verifies the rows, ENG-2475).
func TestLoadMigrations_Includes0078TypedRowIdentityColumns(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 78 {
			continue
		}
		if m.name != "typed_row_identity_columns" {
			t.Fatalf("migration 78 is %q", m.name)
		}
		if IsDestructive(m.sql) {
			t.Error("0078 only adds columns, a table and a trigger: it must not carry the destructive marker")
		}
		if !strings.Contains(m.sql, NotDestructiveMarker+" adds nullable columns") {
			t.Error("0078 must carry the not-destructive marker naming what it adds")
		}
		for _, line := range strings.Split(m.sql, "\n") {
			l := strings.ToUpper(strings.TrimSpace(line))
			if strings.HasPrefix(l, "--") {
				continue
			}
			if strings.Contains(l, "DELETE ") || strings.Contains(l, "UPDATE ") ||
				(strings.Contains(l, "DROP ") && !strings.HasPrefix(l, "DROP TRIGGER IF EXISTS")) {
				t.Errorf("0078 must be additive with no in-file backfill: %q", line)
			}
		}
		for _, want := range []string{"base_ref", "source_revision_key", "identity_backfill_pending",
			"typed_row_identity_backfill", "BEFORE INSERT ON observations", "BEFORE INSERT ON events"} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0078 lacks %q", want)
			}
		}
		return
	}
	t.Fatal("0078_typed_row_identity_columns is not embedded")
}
