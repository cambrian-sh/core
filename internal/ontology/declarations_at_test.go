package ontology

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// historyOntology builds an Ontology over explicit rows (no database): the
// generation Load would hold after reading them.
func historyOntology(t *testing.T, rows []row) *Ontology {
	t.Helper()
	var nsRows []row
	var baseVersion int64
	var seed domain.OntologyDoc
	for _, r := range rows {
		if r.namespace == domain.OntologyBaseNamespace {
			baseVersion, seed = r.version, r.doc
		} else {
			nsRows = append(nsRows, r)
		}
	}
	st, err := build(seed, baseVersion, nsRows, authorities())
	if err != nil {
		t.Fatal(err)
	}
	st.rows = rows
	o := &Ontology{authorities: authorities(), seed: seed}
	o.cur.Store(st)
	return o
}

// ADR-0161 D6: an as-of answer is computed under the declarations in force at
// T — the base row and the namespace rows recorded by T, nothing later.
func TestDeclarationsAt_ReplaysOnlyRowsRecordedByT(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	withProp := func(extra string) domain.OntologyDoc {
		d := seedDoc()
		k := d.Kinds[0]
		preds := map[string]domain.ValueSpec{}
		for p, vs := range k.Predicates {
			preds[p] = vs
		}
		preds[extra] = domain.ValueSpec{Type: "text"}
		k.Predicates = preds
		return domain.OntologyDoc{Kinds: []domain.KindSpec{k}}
	}
	base2 := seedDoc()
	base2.Relations = append(base2.Relations, domain.RelationSpec{Name: "ships_to", Family: domain.LinkFamilyRelation})
	o := historyOntology(t, []row{
		{version: 1, namespace: domain.OntologyBaseNamespace, doc: seedDoc(), createdAt: t0},
		{version: 2, namespace: "ns", doc: withProp("carrier"), createdAt: t0.Add(24 * time.Hour)},
		{version: 3, namespace: domain.OntologyBaseNamespace, doc: base2, createdAt: t0.Add(48 * time.Hour)},
		{version: 4, namespace: "other", doc: withProp("x"), createdAt: t0.Add(60 * time.Hour)},
		{version: 5, namespace: "ns", doc: withProp("priority"), createdAt: t0.Add(72 * time.Hour)},
	})
	declares := func(s *domain.OntologySnapshot, p string) bool {
		spec, _ := s.Kinds.Spec("order")
		_, ok := spec.Predicates[p]
		return ok
	}

	// After every row: the current snapshot itself.
	if got := o.DeclarationsAt("ns", t0.Add(100*time.Hour)); got != o.Current("ns") {
		t.Fatalf("nothing recorded after T must answer Current, got version %d", got.Version)
	}
	// Between v2 and v3: base v1 + ns v2.
	s := o.DeclarationsAt("ns", t0.Add(30*time.Hour))
	if s.Version != 2 || !declares(s, "carrier") || declares(s, "priority") {
		t.Fatalf("at T between v2 and v3: version %d carrier=%v priority=%v", s.Version, declares(s, "carrier"), declares(s, "priority"))
	}
	if _, ok := s.Relations.Spec("ships_to"); ok {
		t.Fatal("a base row recorded after T leaked into the snapshot at T")
	}
	if s.Kinds.Version() != 2 {
		t.Fatalf("registry stamped %d, want 2", s.Kinds.Version())
	}
	// Between v3 and v5: base v3 + ns v2 (version 3; v4 is another namespace's).
	s = o.DeclarationsAt("ns", t0.Add(65*time.Hour))
	if s.Version != 3 || declares(s, "priority") || !declares(s, "carrier") {
		t.Fatalf("at T between v3 and v5: version %d", s.Version)
	}
	if _, ok := s.Relations.Spec("ships_to"); !ok {
		t.Fatal("the base row in force at T is missing")
	}
	// Built once per key: the same pointer on a second read.
	if o.DeclarationsAt("ns", t0.Add(66*time.Hour)) != s {
		t.Fatal("same rows in force, a second snapshot was built")
	}
	// A namespace with no rows at T reads the base in force at T.
	s = o.DeclarationsAt("fresh", t0.Add(30*time.Hour))
	if s.Version != 1 || s.Namespace != domain.OntologyBaseNamespace {
		t.Fatalf("no namespace rows: version %d namespace %q", s.Version, s.Namespace)
	}
	// Before the first row: the earliest base row.
	s = o.DeclarationsAt("ns", t0.Add(-time.Hour))
	if s.Version != 1 || declares(s, "carrier") {
		t.Fatalf("before the first row: version %d", s.Version)
	}
	// Exactly at created_at: in force.
	if s = o.DeclarationsAt("ns", t0.Add(72*time.Hour)); s != o.Current("ns") {
		t.Fatalf("a row is in force from its created_at on, got version %d", s.Version)
	}
}
