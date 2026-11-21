package ontology

import (
	"sort"

	"github.com/cambrian-sh/core/domain"
)

// Package provenance reads (ADR-0172 D11, ENG-2559). Both answer from this
// process's loaded generation, as Current does: the rows are append-only, so
// what a package installed stays readable after the package is removed.

// Provenance implements domain.OntologyPackages: every kind and relation in
// force in namespace, with the declarations version that last declared it. It
// replays the rows the snapshot was built from (build): the current base row,
// then the namespace's own rows in version order, each spec replacing the
// earlier one of the same name.
func (o *Ontology) Provenance(namespace string) []domain.DeclarationProvenance {
	ns := orDefault(namespace)
	st := o.cur.Load()
	snap := o.Current(ns)

	type key struct{ subject, name string }
	from := map[key]*row{}
	note := func(r *row) {
		for _, k := range r.doc.Kinds {
			from[key{domain.DeclarationKind, k.Kind}] = r
		}
		for _, rel := range r.doc.Relations {
			from[key{domain.DeclarationRelation, rel.Name}] = r
		}
	}
	for i := range st.rows {
		r := &st.rows[i]
		if r.namespace == domain.OntologyBaseNamespace && r.version == st.base.Version {
			note(r)
		}
	}
	if ns != domain.OntologyBaseNamespace {
		for i := range st.rows {
			if r := &st.rows[i]; r.namespace == ns {
				note(r)
			}
		}
	}

	entry := func(subject, name string) domain.DeclarationProvenance {
		p := domain.DeclarationProvenance{Subject: subject, Name: name}
		r, ok := from[key{subject, name}]
		if !ok {
			// No loaded row declares it (a generation not built by Load):
			// it can only be a boot declaration.
			p.Namespace, p.Version, p.Author = domain.OntologyBaseNamespace, st.base.Version, BootAuthor
			return p
		}
		p.Namespace, p.Version, p.Author, p.Pack, p.DeclaredAt = r.namespace, r.version, r.author, r.pack, r.createdAt
		return p
	}
	var kinds, rels []domain.DeclarationProvenance
	for _, k := range snap.Doc.Kinds {
		kinds = append(kinds, entry(domain.DeclarationKind, k.Kind))
	}
	for _, rel := range snap.Doc.Relations {
		rels = append(rels, entry(domain.DeclarationRelation, rel.Name))
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].Name < kinds[j].Name })
	sort.Slice(rels, func(i, j int) bool { return rels[i].Name < rels[j].Name })
	return append(kinds, rels...)
}

// PackageVersions implements domain.OntologyPackages: every declarations
// version installed from any version of package packageID, in version order.
func (o *Ontology) PackageVersions(packageID string) []domain.PackageDeclarationVersion {
	var out []domain.PackageDeclarationVersion
	if packageID == "" {
		return nil
	}
	for _, r := range o.cur.Load().rows {
		if r.pack.ID != packageID {
			continue
		}
		out = append(out, domain.PackageDeclarationVersion{Namespace: r.namespace, Version: r.version,
			Pack: r.pack, Author: r.author, Doc: r.doc, DeclaredAt: r.createdAt})
	}
	return out
}
