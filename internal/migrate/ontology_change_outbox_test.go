package migrate

import (
	"strings"
	"testing"
)

// 0087_ontology_change_outbox.sql (ADR-0168 D1, ENG-2513): additive, one
// table keyed by the deterministic event key, the origin vocabulary checked
// by the database, not destructive.
func TestLoadMigrations_Includes0087OntologyChangeOutbox(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 87 {
			continue
		}
		if m.name != "ontology_change_outbox" {
			t.Fatalf("migration 87 is %q", m.name)
		}
		if IsDestructive(m.sql) {
			t.Error("0087 only creates a table: it must not carry the destructive marker")
		}
		for _, s := range []string{"CREATE TABLE IF NOT EXISTS ontology_change_outbox", "event_key          TEXT NOT NULL UNIQUE",
			"CHECK (origin IN ('live', 'fill', 'repair'))"} {
			if !strings.Contains(m.sql, s) {
				t.Errorf("0087 lacks %q", s)
			}
		}
		for _, line := range strings.Split(m.sql, "\n") {
			l := strings.ToUpper(strings.TrimSpace(line))
			if !strings.HasPrefix(l, "--") && (strings.Contains(l, "DROP ") || strings.Contains(l, "DELETE ")) {
				t.Errorf("0087 must be additive: %q", line)
			}
		}
		return
	}
	t.Fatal("0087_ontology_change_outbox is not embedded")
}
