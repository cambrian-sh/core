package objects

import (
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0187 D3 (ENG-3106): an annotation is applied live; it changes no
// object table's fingerprint, so it rebuilds nothing. A real column change
// still does.
func TestPlanTables_AnnotationsLeaveTheFingerprint(t *testing.T) {
	plan := func(kindAnn, propAnn *domain.Annotation, extra bool) string {
		t.Helper()
		k := domain.KindSpec{Kind: "stop", Table: true, Annotation: kindAnn,
			Predicates: map[string]domain.ValueSpec{"crowd": {Type: "number", Annotation: propAnn}}}
		if extra {
			k.Predicates["zone"] = domain.ValueSpec{Type: "text"}
		}
		snap, err := domain.NewOntologySnapshot("default", 1, domain.OntologyDoc{Kinds: []domain.KindSpec{k}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ts := PlanTables([]*domain.OntologySnapshot{snap})
		if len(ts) != 1 {
			t.Fatalf("tables %+v", ts)
		}
		return ts[0].Hash
	}
	bare := plan(nil, nil, false)
	if got := plan(&domain.Annotation{Description: "a stop", ApprovedBy: "person:a"}, &domain.Annotation{Description: "riders"}, false); got != bare {
		t.Fatal("an annotation changed the table fingerprint")
	}
	if plan(nil, nil, true) == bare {
		t.Fatal("a new column left the fingerprint")
	}
}
