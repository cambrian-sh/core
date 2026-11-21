package pgscratch

import (
	"strings"
	"testing"
)

// A shadowed migration keeps its own tables' DDL and drops the ALTERs of
// public tables it does not create (they would only lock public, ENG-2603).
func TestWithoutPublicAlters(t *testing.T) {
	in := "CREATE TABLE IF NOT EXISTS ontology_declarations (\n  id BIGSERIAL\n);\n" +
		"ALTER TABLE ontology_declarations ADD COLUMN IF NOT EXISTS x INT;\n" +
		"ALTER TABLE knowledge_items ADD COLUMN IF NOT EXISTS decl_version BIGINT;\n" +
		"-- ALTER TABLE links DROP COLUMN decl_version;\n" +
		"ALTER TABLE observations ADD COLUMN IF NOT EXISTS decl_version BIGINT;\n"
	out := withoutPublicAlters(in)
	if strings.Contains(out, "knowledge_items") || strings.Contains(out, "ALTER TABLE observations") {
		t.Errorf("public ALTERs kept:\n%s", out)
	}
	if !strings.Contains(out, "ALTER TABLE ontology_declarations") || !strings.Contains(out, "CREATE TABLE IF NOT EXISTS ontology_declarations") ||
		!strings.Contains(out, "-- ALTER TABLE links") {
		t.Errorf("the migration's own DDL or comments lost:\n%s", out)
	}
}
