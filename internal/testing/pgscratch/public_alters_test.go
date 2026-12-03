package pgscratch

import (
	"os"
	"path/filepath"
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
	out := withoutPublicAlters(in, map[string]bool{})
	if strings.Contains(out, "knowledge_items") || strings.Contains(out, "ALTER TABLE observations") {
		t.Errorf("public ALTERs kept:\n%s", out)
	}
	if !strings.Contains(out, "ALTER TABLE ontology_declarations") || !strings.Contains(out, "CREATE TABLE IF NOT EXISTS ontology_declarations") ||
		!strings.Contains(out, "-- ALTER TABLE links") {
		t.Errorf("the migration's own DDL or comments lost:\n%s", out)
	}
}

// A follow-up migration altering a table an earlier scratch migration created
// keeps its ALTER: the table is the scratch one, not public.
func TestWithoutPublicAlters_KeepsAltersOfEarlierScratchTables(t *testing.T) {
	created := map[string]bool{}
	_ = withoutPublicAlters("CREATE TABLE IF NOT EXISTS ontology_declarations (\n  id BIGSERIAL\n);\n", created)
	out := withoutPublicAlters("ALTER TABLE ontology_declarations ADD COLUMN IF NOT EXISTS pack TEXT;\n"+
		"ALTER TABLE knowledge_items ADD COLUMN IF NOT EXISTS x INT;\n", created)
	if !strings.Contains(out, "ALTER TABLE ontology_declarations") || strings.Contains(out, "knowledge_items") {
		t.Errorf("want the scratch table's ALTER kept and the public one dropped:\n%s", out)
	}
}

// A test listing a creating migration also gets its follow-ups, once, after
// the list.
func TestWithFollowUps(t *testing.T) {
	got := withFollowUps([]string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"})
	want := []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql", "0089_ontology_declaration_pack.sql",
		"0096_ontology_draft_checks.sql"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Every later migration that alters a table a followUps key creates is listed
// as its follow-up, so no scratch table misses a shipped column.
func TestFollowUpsCoverEveryLaterAlter(t *testing.T) {
	dir := migrationsDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for key, listed := range followUps {
		ddl, err := os.ReadFile(filepath.Join(dir, key))
		if err != nil {
			t.Fatal(err)
		}
		created := map[string]bool{}
		_ = withoutPublicAlters(string(ddl), created)
		want := map[string]bool{}
		for _, l := range listed {
			want[l] = true
		}
		for _, e := range entries {
			name := e.Name()
			if name <= key || !strings.HasSuffix(name, ".sql") {
				continue
			}
			body, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			upper := strings.ToUpper(string(body))
			for tbl := range created {
				if strings.Contains(upper, "ALTER TABLE "+tbl+" ") && !want[name] {
					t.Errorf("%s alters %s (created by %s) but is not in followUps[%q]", name, tbl, key, key)
				}
			}
		}
	}
}
