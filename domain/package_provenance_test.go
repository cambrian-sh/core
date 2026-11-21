package domain

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestParsePackRef(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"mfg-quality@1.2.0", "a@1", "dk.process_kinds@2.0.0-rc.1+build.7"} {
		p, err := ParsePackRef(s)
		if err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		if p.String() != s || p.IsZero() {
			t.Fatalf("%q round-trips as %q", s, p.String())
		}
	}
	for _, s := range []string{"", "mfg", "@1", "mfg@", "Mfg@1", "mfg@1@2", "mfg q@1", "mfg@1 0", "-mfg@1", "mfg@.1",
		"mfg@" + strings.Repeat("1", 65), strings.Repeat("a", 129) + "@1"} {
		if _, err := ParsePackRef(s); !errors.Is(err, ErrInvalidPackRef) {
			t.Fatalf("%q: want ErrInvalidPackRef, got %v", s, err)
		}
	}
	if (PackRef{}).String() != "" || !(PackRef{}).IsZero() {
		t.Fatal("the zero PackRef is \"not from a package\"")
	}
	if err := (PackRef{}).Validate(); !errors.Is(err, ErrInvalidPackRef) {
		t.Fatal("the zero PackRef must not validate as a package version")
	}
}

// The Go parser and the migration 0089 column check accept the same shape: a
// value the kernel writes is never refused by the database, and the database
// never holds a value the kernel cannot read back.
func TestPackRefShapeMatchesTheColumnCheck(t *testing.T) {
	t.Parallel()
	ddl, err := os.ReadFile(filepath.Join("..", "internal", "migrate", "migrations", "0089_ontology_declaration_pack.sql"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`pack ~ '([^']+)'`).FindSubmatch(ddl)
	if m == nil {
		t.Fatal("migration 0089 has no pack format check")
	}
	column := regexp.MustCompile(string(m[1]))
	for _, s := range []string{"mfg-quality@1.2.0", "a@1", "Mfg@1", "mfg@1@2", "mfg@", "x@" + strings.Repeat("9", 64),
		"x@" + strings.Repeat("9", 65), "mfg@v1_beta", "mfg@-1"} {
		_, err := ParsePackRef(s)
		if (err == nil) != column.MatchString(s) {
			t.Fatalf("%q: parser ok=%v, column check ok=%v", s, err == nil, column.MatchString(s))
		}
	}
}
