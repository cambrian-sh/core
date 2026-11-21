package migrate

import (
	"strings"
	"testing"
)

// 0090_action_authority.sql (ADR-0169 D3, ENG-2529): the approval-binding and
// mandate columns and the reservations table. Not destructive.
func TestLoadMigrations_Includes0090ActionAuthority(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 90 {
			continue
		}
		if m.name != "action_authority" {
			t.Fatalf("migration 90 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0090 must carry the not-destructive marker and no destructive one")
		}
		for _, want := range []string{"approvals ADD COLUMN IF NOT EXISTS binding", "standing_approvals ADD COLUMN IF NOT EXISTS mandate",
			"CREATE TABLE IF NOT EXISTS standing_reservations", "PRIMARY KEY (standing_id, action_key)"} {
			if !strings.Contains(m.sql, want) {
				t.Errorf("0090 lacks %q", want)
			}
		}
		return
	}
	t.Fatal("migration 0090 not found")
}
