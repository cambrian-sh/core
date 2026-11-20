package migrate

import (
	"strings"
	"testing"
)

// 0069_source_history_coverage.sql (ADR-0161 D7, ENG-2326): one new table, not
// destructive.
func TestLoadMigrations_Includes0069SourceHistoryCoverage(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 69 {
			continue
		}
		if m.name != "source_history_coverage" {
			t.Fatalf("migration 69 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0069 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{
			"CREATE TABLE IF NOT EXISTS source_history_coverage (",
			"PRIMARY KEY (source_id, kind, property)",
		} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0069 lacks %q", want)
			}
		}
		return
	}
	t.Fatal("0069_source_history_coverage is not embedded")
}
