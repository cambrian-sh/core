package migrate

import (
	"strings"
	"testing"
)

// 0091_action_types.sql (ADR-0169 D1, ENG-2609): the append-only table of
// declared action types. Not destructive.
func TestLoadMigrations_Includes0091ActionTypes(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 91 {
			continue
		}
		if m.name != "action_types" {
			t.Fatalf("migration 91 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0091 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{"CREATE TABLE IF NOT EXISTS action_types", "PRIMARY KEY (namespace_id, type_id, version)",
			"action_types_pack_format", "BEFORE UPDATE OR DELETE ON action_types"} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0091 lacks %q", want)
			}
		}
		return
	}
	t.Fatal("migration 0091 not found")
}
