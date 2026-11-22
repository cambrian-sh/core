package migrate

import (
	"strings"
	"testing"
)

// 0092_typed_row_logical_source.sql (ENG-2651): the logical_source column on
// observations and events, filled from evidence. Not destructive.
func TestLoadMigrations_Includes0092TypedRowLogicalSource(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 92 {
			continue
		}
		if m.name != "typed_row_logical_source" {
			t.Fatalf("migration 92 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0092 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{"ALTER TABLE observations ADD COLUMN IF NOT EXISTS logical_source TEXT",
			"ALTER TABLE events ADD COLUMN IF NOT EXISTS logical_source TEXT",
			"WHERE o.logical_source IS NULL", "WHERE ev.logical_source IS NULL"} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0092 lacks %q", want)
			}
		}
		return
	}
	t.Fatal("migration 0092 not found")
}
