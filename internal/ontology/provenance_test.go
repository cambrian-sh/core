package ontology

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

func mustPack(t *testing.T, s string) domain.PackRef {
	t.Helper()
	p, err := domain.ParsePackRef(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func provenanceOf(ps []domain.DeclarationProvenance, subject, name string) (domain.DeclarationProvenance, bool) {
	for _, p := range ps {
		if p.Subject == subject && p.Name == name {
			return p, true
		}
	}
	return domain.DeclarationProvenance{}, false
}

// ADR-0172 D11: each kind and relation in force names the declarations
// version, author and package that last declared it; a later row replacing a
// spec takes its provenance over; another namespace's rows never leak in; a
// replaced base row is not the provenance of anything.
func TestProvenance_NamesTheRowThatLastDeclaredEachSpec(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	v1 := mustPack(t, "mfg-quality@1.0.0")
	v2 := mustPack(t, "mfg-quality@1.1.0")
	inspection := func(extra string) domain.OntologyDoc {
		preds := map[string]domain.ValueSpec{"result": {Type: "text"}}
		if extra != "" {
			preds[extra] = domain.ValueSpec{Type: "text"}
		}
		return domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "inspection", Predicates: preds}},
			Relations: []domain.RelationSpec{{Name: "inspects", Family: domain.LinkFamilyRelation}}}
	}
	base2 := seedDoc()
	base2.Relations = append(base2.Relations, domain.RelationSpec{Name: "ships_to", Family: domain.LinkFamilyRelation})
	o := historyOntology(t, []row{
		{version: 1, namespace: domain.OntologyBaseNamespace, doc: seedDoc(), createdAt: t0, author: BootAuthor},
		{version: 2, namespace: "ns", doc: inspection(""), createdAt: t0.Add(time.Hour), author: "user:op", pack: v1},
		{version: 3, namespace: "other", doc: inspection("leak"), createdAt: t0.Add(2 * time.Hour), author: "user:op", pack: v2},
		{version: 4, namespace: domain.OntologyBaseNamespace, doc: base2, createdAt: t0.Add(3 * time.Hour), author: BootAuthor},
		{version: 5, namespace: "ns", doc: domain.OntologyDoc{Kinds: inspection("lot").Kinds}, createdAt: t0.Add(4 * time.Hour),
			author: "user:approver", pack: v2},
	})
	got := o.Provenance("ns")

	kind, ok := provenanceOf(got, domain.DeclarationKind, "inspection")
	if !ok || kind.Version != 5 || kind.Pack != v2 || kind.Author != "user:approver" || kind.Namespace != "ns" ||
		!kind.DeclaredAt.Equal(t0.Add(4*time.Hour)) {
		t.Fatalf("kind inspection: want version 5 from %s, got %+v", v2, kind)
	}
	rel, ok := provenanceOf(got, domain.DeclarationRelation, "inspects")
	if !ok || rel.Version != 2 || rel.Pack != v1 {
		t.Fatalf("relation inspects was last declared by version 2 (%s), got %+v", v1, rel)
	}
	order, ok := provenanceOf(got, domain.DeclarationKind, "order")
	if !ok || order.Version != 4 || !order.Pack.IsZero() || order.Author != BootAuthor || order.Namespace != domain.OntologyBaseNamespace {
		t.Fatalf("kind order is a boot declaration of the current base row 4, got %+v", order)
	}
	if ships, ok := provenanceOf(got, domain.DeclarationRelation, "ships_to"); !ok || ships.Version != 4 {
		t.Fatalf("relation ships_to comes from base row 4, got %+v", ships)
	}
	// Exactly the specs in force, kinds first, each sorted by name.
	snap := o.Current("ns")
	if len(got) != len(snap.Doc.Kinds)+len(snap.Doc.Relations) {
		t.Fatalf("want one entry per spec in force (%d kinds, %d relations), got %d", len(snap.Doc.Kinds), len(snap.Doc.Relations), len(got))
	}
	for i := 1; i < len(got); i++ {
		a, b := got[i-1], got[i]
		if a.Subject == b.Subject && a.Name > b.Name || a.Subject == domain.DeclarationRelation && b.Subject == domain.DeclarationKind {
			t.Fatalf("order broken at %d: %s %s before %s %s", i, a.Subject, a.Name, b.Subject, b.Name)
		}
	}
	// A namespace with no rows of its own: the base, all boot.
	for _, p := range o.Provenance("empty") {
		if p.Version != 4 || !p.Pack.IsZero() {
			t.Fatalf("an untouched namespace has only boot declarations, got %+v", p)
		}
	}
}

// PackageVersions lists every version a package installed, in any namespace,
// in version order — and only that package's.
func TestPackageVersions_ListsEveryVersionAPackageInstalled(t *testing.T) {
	t.Parallel()
	v1 := mustPack(t, "mfg-quality@1.0.0")
	v2 := mustPack(t, "mfg-quality@1.1.0")
	other := mustPack(t, "mfg-quality-extra@1.0.0")
	doc := func(kind string) domain.OntologyDoc {
		return domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: kind, Predicates: map[string]domain.ValueSpec{"x": {Type: "text"}}}}}
	}
	o := historyOntology(t, []row{
		{version: 1, namespace: domain.OntologyBaseNamespace, doc: seedDoc(), author: BootAuthor},
		{version: 2, namespace: "a", doc: doc("inspection"), author: "user:op", pack: v1},
		{version: 3, namespace: "b", doc: doc("inspection"), author: "user:op", pack: other},
		{version: 4, namespace: "a", doc: doc("lot"), author: "user:op"},
		{version: 5, namespace: "b", doc: doc("defect"), author: "user:op", pack: v2},
	})
	got := o.PackageVersions("mfg-quality")
	if len(got) != 2 || got[0].Version != 2 || got[0].Pack != v1 || got[0].Namespace != "a" ||
		got[1].Version != 5 || got[1].Pack != v2 || got[1].Namespace != "b" || got[1].Doc.Kinds[0].Kind != "defect" {
		t.Fatalf("want versions 2 (%s, a) and 5 (%s, b), got %+v", v1, v2, got)
	}
	if o.PackageVersions("") != nil || len(o.PackageVersions("absent")) != 0 {
		t.Fatal("no package id, or one that installed nothing, lists nothing")
	}
}

// ApplyFromPackage refuses a malformed or zero package reference before it
// classifies anything; a well-formed dry run classifies exactly as Apply does.
func TestApplyFromPackage_RefusesABadPackRef(t *testing.T) {
	t.Parallel()
	o := memOntology(t)
	change := domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "inspection", Predicates: map[string]domain.ValueSpec{"result": {Type: "text"}}}}}
	for _, p := range []domain.PackRef{{}, {ID: "Mfg", Version: "1"}, {ID: "mfg"}} {
		if _, err := o.ApplyFromPackage(context.Background(), "ns", change, "user:op", p, true); !errors.Is(err, domain.ErrOntologyChangeRefused) ||
			!errors.Is(err, domain.ErrInvalidPackRef) {
			t.Fatalf("%+v: want a refusal naming the bad reference, got %v", p, err)
		}
	}
	want, err := o.Apply(context.Background(), "ns", change, "user:op", true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := o.ApplyFromPackage(context.Background(), "ns", change, "user:op", mustPack(t, "mfg-quality@1.0.0"), true)
	if err != nil || got.Class != want.Class || len(got.Changes) != len(want.Changes) || got.Applied {
		t.Fatalf("a dry run from a package classifies like Apply and applies nothing: got %+v (err %v), want %+v", got, err, want)
	}
}
