package migrate

import (
	"strings"
	"testing"
)

// 0085_index_review_tables.sql (ENG-2468): drops the redundant idx_entities_id,
// makes the supporting-evidence GIN whole-table and indexes links.evidence_id;
// not destructive, and it leaves idx_observations_learned alone (ADR-0161 D6).
func TestLoadMigrations_Includes0085IndexReviewTables(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 85 {
			continue
		}
		if m.name != "index_review_tables" {
			t.Fatalf("migration 85 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0085 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{
			"DROP INDEX IF EXISTS idx_entities_id;",
			"DROP INDEX IF EXISTS idx_links_supporting_evidence;",
			"CREATE INDEX IF NOT EXISTS idx_links_supporting_evidence ON links USING gin (supporting_evidence);",
			"CREATE INDEX IF NOT EXISTS idx_links_evidence ON links (evidence_id);",
		} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0085 lacks %q", want)
			}
		}
		if strings.Contains(m.sql, "DROP INDEX IF EXISTS idx_observations_learned") {
			t.Error("idx_observations_learned is named by ADR-0161 D6; it must not be dropped without an amendment")
		}
		return
	}
	t.Fatal("0085_index_review_tables is not embedded")
}
