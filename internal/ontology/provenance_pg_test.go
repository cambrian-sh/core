package ontology

import (
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0172 D11 over real Postgres (migration 0089): a change installed from a
// package records its pack@version on the declarations row; an operator's
// change records none; a reload reads the provenance back; a dry run writes
// nothing; the column refuses a malformed value; and the row cannot be
// rewritten or deleted, so "removing" a package leaves its provenance. This is
// the core half the ADR-0172 I1 and I2 tests (M11-T4, M11-T5) assert on.
func TestPg_ApplyFromPackage_RecordsPackVersionAndKeepsIt(t *testing.T) {
	pool, ctx := pgPool(t)
	o, err := Load(ctx, pool, seedDoc(), authorities())
	if err != nil {
		t.Fatal(err)
	}
	v1 := mustPack(t, "mfg-quality@1.0.0")
	v2 := mustPack(t, "mfg-quality@1.1.0")
	inspection := func(preds ...string) domain.OntologyDoc {
		m := map[string]domain.ValueSpec{}
		for _, p := range preds {
			m[p] = domain.ValueSpec{Type: "text"}
		}
		return domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "inspection", Predicates: m}},
			Relations: []domain.RelationSpec{{Name: "inspects", Family: domain.LinkFamilyRelation}}}
	}

	// A dry run classifies and writes nothing.
	before := countRows(t, ctx, pool)
	if res, err := o.ApplyFromPackage(ctx, "plant-a", inspection("result"), "user:approver", v1, true); err != nil || res.Applied {
		t.Fatalf("dry run: %+v, %v", res, err)
	}
	if countRows(t, ctx, pool) != before {
		t.Fatal("a dry run wrote a row")
	}

	// Install v1, then v2 adds a property; an operator then adds a kind of their own.
	r1, err := o.ApplyFromPackage(ctx, "plant-a", inspection("result"), "user:approver", v1, false)
	if err != nil || !r1.Applied {
		t.Fatalf("install v1: %+v, %v", r1, err)
	}
	r2, err := o.ApplyFromPackage(ctx, "plant-a", inspection("result", "lot"), "user:approver", v2, false)
	if err != nil || !r2.Applied {
		t.Fatalf("install v2: %+v, %v", r2, err)
	}
	r3, err := o.Apply(ctx, "plant-a", domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "shift",
		Predicates: map[string]domain.ValueSpec{"name": {Type: "text"}}}}}, "user:op", false)
	if err != nil || !r3.Applied {
		t.Fatalf("operator change: %+v, %v", r3, err)
	}

	// The column holds exactly what was installed; NULL for the operator's row.
	stored := func(version int64) (pack *string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT pack FROM ontology_declarations WHERE version = $1`, version).Scan(&pack); err != nil {
			t.Fatal(err)
		}
		return pack
	}
	if p := stored(r1.Version); p == nil || *p != v1.String() {
		t.Fatalf("version %d: want pack %s, got %v", r1.Version, v1, p)
	}
	if p := stored(r2.Version); p == nil || *p != v2.String() {
		t.Fatalf("version %d: want pack %s, got %v", r2.Version, v2, p)
	}
	if p := stored(r3.Version); p != nil {
		t.Fatalf("an operator's change is not from a package, got pack %q", *p)
	}

	// Live and after a reload from the table, provenance says the same.
	check := func(label string, onto *Ontology) {
		t.Helper()
		ps := onto.Provenance("plant-a")
		if k, ok := provenanceOf(ps, domain.DeclarationKind, "inspection"); !ok || k.Pack != v2 || k.Version != r2.Version || k.Author != "user:approver" {
			t.Fatalf("%s: kind inspection: want %s at version %d, got %+v", label, v2, r2.Version, k)
		}
		if r, ok := provenanceOf(ps, domain.DeclarationRelation, "inspects"); !ok || r.Pack != v2 {
			t.Fatalf("%s: relation inspects was redeclared by %s, got %+v", label, v2, r)
		}
		if k, ok := provenanceOf(ps, domain.DeclarationKind, "shift"); !ok || !k.Pack.IsZero() || k.Author != "user:op" {
			t.Fatalf("%s: kind shift is the operator's, got %+v", label, k)
		}
		if k, ok := provenanceOf(ps, domain.DeclarationKind, "order"); !ok || !k.Pack.IsZero() || k.Author != BootAuthor {
			t.Fatalf("%s: kind order is a boot declaration, got %+v", label, k)
		}
		vs := onto.PackageVersions("mfg-quality")
		if len(vs) != 2 || vs[0].Version != r1.Version || vs[0].Pack != v1 || vs[1].Version != r2.Version || vs[1].Pack != v2 {
			t.Fatalf("%s: package versions: got %+v", label, vs)
		}
	}
	check("live", o)
	reloaded, err := Load(ctx, pool, seedDoc(), authorities())
	if err != nil {
		t.Fatal(err)
	}
	check("reloaded", reloaded)

	// The declarations rows are append-only: provenance cannot be cleared or
	// the row deleted, so removing a package (premium) keeps it.
	if _, err := pool.Exec(ctx, `UPDATE ontology_declarations SET pack = NULL WHERE version = $1`, r1.Version); err == nil {
		t.Fatal("a declarations row's provenance was rewritten")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM ontology_declarations WHERE version = $1`, r1.Version); err == nil {
		t.Fatal("a package's declarations row was deleted")
	}
	// The column refuses what ParsePackRef refuses.
	if _, err := pool.Exec(ctx, `INSERT INTO ontology_declarations (version, namespace, declarations, author, pack)
		VALUES (999999, 'plant-a', '{}', 'x', 'Not A Pack')`); err == nil {
		t.Fatal("the pack column accepted a malformed value")
	}
	// A bad reference is refused before anything is written.
	before = countRows(t, ctx, pool)
	if _, err := o.ApplyFromPackage(ctx, "plant-a", inspection("result", "lot", "line"), "user:approver",
		domain.PackRef{ID: "mfg-quality"}, false); !errors.Is(err, domain.ErrInvalidPackRef) {
		t.Fatalf("want ErrInvalidPackRef, got %v", err)
	}
	if countRows(t, ctx, pool) != before {
		t.Fatal("a refused install wrote a row")
	}
}
