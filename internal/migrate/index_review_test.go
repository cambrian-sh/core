package migrate

import (
	"strings"
	"testing"
)

// 0077_index_review.sql (ENG-2446): drops the redundant idx_evidence_source and
// adds the evidence_id indexes erasure's cascade reads; not destructive.
func TestLoadMigrations_Includes0077IndexReview(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 77 {
			continue
		}
		if m.name != "index_review" {
			t.Fatalf("migration 77 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0077 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{
			"DROP INDEX IF EXISTS idx_evidence_source;",
			"CREATE INDEX IF NOT EXISTS idx_observations_evidence ON observations (evidence_id);",
			"CREATE INDEX IF NOT EXISTS idx_events_evidence ON events (evidence_id);",
		} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0077 lacks %q", want)
			}
		}
		if strings.Contains(m.sql, "DROP INDEX IF EXISTS idx_observations_learned") {
			t.Error("idx_observations_learned is named by ADR-0161 D6; it must not be dropped without an amendment")
		}
		return
	}
	t.Fatal("0077_index_review is not embedded")
}
