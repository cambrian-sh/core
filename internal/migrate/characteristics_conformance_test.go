package migrate

import (
	"strings"
	"testing"
)

// 0074_characteristics_conformance.sql (ADR-0161 D3, ENG-2327): two new
// append-only tables, not destructive.
func TestLoadMigrations_Includes0074CharacteristicsConformance(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 74 {
			continue
		}
		if m.name != "characteristics_conformance" {
			t.Fatalf("migration 74 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0074 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{
			"CREATE TABLE IF NOT EXISTS characteristics (",
			"PRIMARY KEY (id, version)",
			"CREATE TABLE IF NOT EXISTS conformance_evaluations (",
			"idx_conformance_evaluations_evidence",
		} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0074 lacks %q", want)
			}
		}
		return
	}
	t.Fatal("0074_characteristics_conformance is not embedded")
}
