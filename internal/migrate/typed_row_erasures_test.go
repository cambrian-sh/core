package migrate

import (
	"strings"
	"testing"
)

// 0076_typed_row_erasures.sql (ADR-0161 D12, ENG-2336): one new content-free
// table, not destructive.
func TestLoadMigrations_Includes0076TypedRowErasures(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 76 {
			continue
		}
		if m.name != "typed_row_erasures" {
			t.Fatalf("migration 76 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0076 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{
			"CREATE TABLE IF NOT EXISTS typed_row_erasures (",
			"learned_at       TIMESTAMPTZ NOT NULL",
			"idx_typed_row_erasures_entity",
		} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0076 lacks %q", want)
			}
		}
		return
	}
	t.Fatal("0076_typed_row_erasures is not embedded")
}
