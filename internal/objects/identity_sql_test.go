package objects

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

// ADR-0147 D17 step 2 (ENG-2475): an ON CONFLICT target infers its arbiter by
// matching the unique index's expressions, so the conflict targets the store
// writes and the indexes migration 0080 builds must be the same expressions.
// A drift would make every typed-row insert fail ("no unique or exclusion
// constraint matching the ON CONFLICT specification").
func TestMigration0080_IndexesMatchTheConflictTargets(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "migrate", "migrations", "0080_typed_row_identity_switch.sql"))
	if err != nil {
		t.Fatal(err)
	}
	sql := squash(string(raw))
	for _, tc := range []struct {
		table, index string
		withAt       bool
	}{
		{"observations", "observations_identity_uniq", true},
		{"events", "events_identity_uniq", false},
	} {
		target := IdentityConflictTarget(tc.withAt)
		want := squash("CREATE UNIQUE INDEX IF NOT EXISTS " + tc.index + " ON " + tc.table + " " + target)
		if !strings.Contains(sql, want) {
			t.Errorf("0080 does not build %s as the store's conflict target:\nwant %s", tc.index, want)
		}
	}
}

// The retirement predicates key on all five identity columns in their
// non-NULL forms, so a digest row written before D17 (hex text beside its key)
// and one written after (key only) are the same identity.
func TestRetirementMatches_UsesTheNonNullForms(t *testing.T) {
	got := RetirementMatches("rt", "o")
	for _, want := range []string{
		"rt.namespace_id = o.namespace_id",
		"rt.base_ref = o.base_ref",
		"rt.mapping_revision = COALESCE(o.mapping_revision, 0)",
		"rt.source_revision_key = COALESCE(o.source_revision_key, ''::bytea)",
		"rt.source_revision_text = CASE WHEN o.source_revision_key IS NULL THEN COALESCE(o.source_revision, '') ELSE '' END",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("RetirementMatches lacks %q:\n%s", want, got)
		}
	}
	for _, pred := range []string{NotRetired("o"), NotRetiredAt("o", "$1"), neverRetired("o")} {
		if strings.Contains(pred, "source_ref") {
			t.Errorf("a retirement predicate still names source_ref: %s", pred)
		}
	}
	if IdentityRevision("") != "COALESCE(mapping_revision, 0)" {
		t.Errorf("bare IdentityRevision = %q", IdentityRevision(""))
	}
}
