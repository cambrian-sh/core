package migrate

import (
	"strings"
	"testing"
)

// 0075_ledger_read_citations.sql (ADR-0161 D10, ENG-2335): nullable columns and
// one new table that cascades with its entry, not destructive.
func TestLoadMigrations_Includes0075LedgerReadCitations(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 75 {
			continue
		}
		if m.name != "ledger_read_citations" {
			t.Fatalf("migration 75 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0075 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{
			"ADD COLUMN IF NOT EXISTS citations JSONB",
			"ADD COLUMN IF NOT EXISTS inputs_repaired_at TIMESTAMPTZ",
			"CREATE TABLE IF NOT EXISTS ledger_cited_revisions (",
			"REFERENCES ledger_entries(id) ON DELETE CASCADE",
			"idx_ledger_cited_revisions_revision",
		} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0075 lacks %q", want)
			}
		}
		return
	}
	t.Fatal("0075_ledger_read_citations is not embedded")
}
