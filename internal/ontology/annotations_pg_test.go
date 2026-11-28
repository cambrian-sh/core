package ontology

import (
	"errors"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0187 D1, D3 (ENG-3106) through the live ontology on real Postgres: an
// annotation applies as an additive change, live, survives a reload, and one
// over the configured limit is refused.
func TestPg_AnnotationsApplyLiveAndKeepTheirLimits(t *testing.T) {
	pool, ctx := pgPool(t)
	o, err := Load(ctx, pool, seedDoc(), authorities(), WithAnnotationLimits(domain.AnnotationLimits{MaxDescription: 40}))
	if err != nil {
		t.Fatal(err)
	}
	kind := func(ann, prop *domain.Annotation) domain.OntologyDoc {
		return domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "invoice", Annotation: ann,
			Predicates: map[string]domain.ValueSpec{"amount": {Type: "number", Annotation: prop}}}}}
	}
	if res, err := o.Apply(ctx, "tenant-ann", kind(nil, nil), "user:op", false); err != nil || !res.Applied {
		t.Fatalf("declare: %+v %v", res, err)
	}
	ann := &domain.Annotation{Description: "a bill sent to a customer", Synonyms: []string{"bill"}, Source: "person:op", ApprovedBy: "person:op"}
	res, err := o.Apply(ctx, "tenant-ann", kind(ann, &domain.Annotation{Description: "total due", ApprovedBy: "person:op"}), "user:op", false)
	if err != nil || !res.Applied || res.Class != domain.ChangeAdditive {
		t.Fatalf("annotate: %+v %v", res, err)
	}
	for _, c := range res.Changes {
		if c.Detail != "annotation changed" {
			t.Fatalf("an annotation change reported %+v", c)
		}
	}
	spec, _ := o.Current("tenant-ann").Kinds.Spec("invoice")
	if spec.Annotation == nil || spec.Annotation.Description != ann.Description || spec.Predicates["amount"].Annotation == nil {
		t.Fatalf("not live: %+v", spec)
	}
	o2, err := Load(ctx, pool, seedDoc(), authorities())
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := o2.Current("tenant-ann").Kinds.Spec("invoice"); s.Annotation == nil || s.Annotation.Synonyms[0] != "bill" {
		t.Fatalf("the annotation did not survive a reload: %+v", s)
	}
	long := &domain.Annotation{Description: strings.Repeat("x", 41)}
	if _, err := o.Apply(ctx, "tenant-ann", kind(long, nil), "user:op", false); !errors.Is(err, domain.ErrOntologyChangeRefused) ||
		!errors.Is(err, domain.ErrAnnotationRefused) {
		t.Fatalf("over the limit: %v", err)
	}
}
