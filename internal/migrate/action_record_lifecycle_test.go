package migrate

import (
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// 0088_action_record_lifecycle.sql (ADR-0169 D5, ENG-2528): widens the
// action_records state CHECK to exactly the domain's state set. Not destructive.
func TestLoadMigrations_Includes0088ActionRecordLifecycle(t *testing.T) {
	migs, err := loadMigrations(4)
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migs {
		if m.version != 88 {
			continue
		}
		if m.name != "action_record_lifecycle" {
			t.Fatalf("migration 88 is %q", m.name)
		}
		if IsDestructive(m.sql) || !strings.Contains(m.sql, NotDestructiveMarker) {
			t.Error("0088 must carry the not-destructive marker and no destructive one")
		}
		var check string
		for _, line := range strings.Split(m.sql, "\n") {
			if l := strings.TrimSpace(line); !strings.HasPrefix(l, "--") {
				check += l
			}
		}
		for _, s := range domain.ActionStates {
			if !strings.Contains(check, "'"+string(s)+"'") {
				t.Errorf("0088's CHECK lacks state %q", s)
			}
		}
		if n := strings.Count(check, "','") + 1; n != len(domain.ActionStates) {
			t.Errorf("0088's CHECK lists %d states; the domain has %d", n, len(domain.ActionStates))
		}
		return
	}
	t.Fatal("0088_action_record_lifecycle is not embedded")
}
