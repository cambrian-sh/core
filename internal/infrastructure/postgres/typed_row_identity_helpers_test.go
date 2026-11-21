package postgres

import "github.com/cambrian-sh/core/internal/objects"

// Test helpers for raw SQL over typed rows since ADR-0147 D17 (ENG-2475): a
// typed row no longer stores source_ref, so a test that selects or filters by
// a ref renders it from the row's parts (objects.SourceRefSQL, the rule the
// events listing uses) or, on the retirement tables, from theirs.

// refSQL renders the typed row aliased alias (a table name, or NEW in a
// trigger) as its source_ref.
func refSQL(alias string) string { return objects.SourceRefSQL(alias) }

// retirementRefSQL renders the retirement-table row aliased alias as the
// source_ref it retires (the non-NULL form: an empty key or text is none).
func retirementRefSQL(alias string) string {
	return "(" + alias + ".base_ref || CASE WHEN " + alias + ".mapping_revision > 0 THEN '@r' || " + alias +
		".mapping_revision || COALESCE('#' || COALESCE(NULLIF(encode(" + alias + ".source_revision_key, 'hex'), ''), NULLIF(" +
		alias + ".source_revision_text, '')), '') ELSE '' END)"
}
