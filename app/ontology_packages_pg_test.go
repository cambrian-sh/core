package app

import (
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ADR-0172 D11: the composition the kernel boots with (LoadOntology, what
// KernelServices.OntologyPackages is set from) hands the package manager the
// live ontology — an install through it is the same declarations version the
// plugin seam and the stores see, with its pack@version provenance.
func TestPg_LoadOntology_PackagesInstallIsTheLiveDeclarations(t *testing.T) {
	pool, ctx := pgscratch.Pool(t, "app_ontology_packages", pgscratch.Options{Shadow: true,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
	seed := domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "order",
		Predicates: map[string]domain.ValueSpec{"status": {Type: "text"}}}}}
	onto, err := LoadOntology(ctx, pool, seed, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if onto.Packages == nil {
		t.Fatal("LoadOntology must expose the package surface")
	}
	pack, err := domain.ParsePackRef("mfg-quality@1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	res, err := onto.Packages.ApplyFromPackage(ctx, "plant-a", domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "inspection",
		Predicates: map[string]domain.ValueSpec{"result": {Type: "text"}}}}}, "user:approver", pack, false)
	if err != nil || !res.Applied {
		t.Fatalf("install: %+v, %v", res, err)
	}
	if v := onto.Seam.Current("plant-a").Version; v != res.Version {
		t.Fatalf("the plugin seam sees version %d, the install wrote %d", v, res.Version)
	}
	if _, ok := onto.Seam.Current("plant-a").Kinds.Spec("inspection"); !ok {
		t.Fatal("the installed kind is not in force for the plugin seam")
	}
	var found bool
	for _, p := range onto.Packages.Provenance("plant-a") {
		if p.Subject == domain.DeclarationKind && p.Name == "inspection" {
			found = p.Pack == pack && p.Version == res.Version
		}
	}
	if !found {
		t.Fatalf("provenance of inspection does not name %s at version %d", pack, res.Version)
	}
}
