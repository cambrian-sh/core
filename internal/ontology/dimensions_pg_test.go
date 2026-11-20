package ontology

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
)

// ADR-0161 D1 through the live ontology over real Postgres: the apply step
// supplies the classifier's "populated" flag from stored rows, refuses a
// meaning change on a populated property and admits it on an empty one, and
// stamps a newly declared number non_additive in the stored declaration.
func TestPg_PropertyDimensions_ApplyUsesStoredRowsAndStampsNewNumbers(t *testing.T) {
	pool, ctx := pgPool(t)
	const ns = "dim-ns"
	cleanNamespace(t, pool, ns)
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM observations WHERE namespace_id = $1`, ns)
	}
	clean()
	t.Cleanup(clean)

	o, err := Load(ctx, pool, seedDoc(), authorities())
	if err != nil {
		t.Fatal(err)
	}
	apply := func(spec domain.KindSpec) (domain.OntologyApplyResult, error) {
		t.Helper()
		return o.Apply(ctx, ns, domain.OntologyDoc{Kinds: []domain.KindSpec{spec}}, "user:op", false)
	}
	gauge := func(v domain.ValueSpec) domain.KindSpec {
		return domain.KindSpec{Kind: "gauge", Predicates: map[string]domain.ValueSpec{"reading": v, "site": {Type: "text"}}}
	}

	// A new number without an aggregation is stored non_additive.
	if _, err := apply(gauge(domain.ValueSpec{Type: "number"})); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT declarations FROM ontology_declarations WHERE namespace = $1
		ORDER BY version DESC LIMIT 1`, ns).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored domain.OntologyDoc
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if a := stored.Kinds[0].Predicates["reading"].Aggregation; a == nil || a.Class != domain.AggregationNonAdditive {
		t.Fatalf("stored aggregation of a new number = %+v, want non_additive", a)
	}
	// The boot declaration's number (seedDoc order.total, no aggregation) reads additive.
	if spec, _ := o.KindsFor(ns).Spec("order"); spec.Predicates["total"].EffectiveAggregation().Class != domain.AggregationAdditive {
		t.Errorf("a boot number without an aggregation must read additive")
	}

	// Unpopulated: making reading a series is additive and applies.
	res, err := apply(gauge(domain.ValueSpec{Type: "number", Temporal: domain.TemporalSeries}))
	if err != nil || !res.Applied || res.Class != domain.ChangeAdditive {
		t.Fatalf("series on an unpopulated property: %+v, %v; want applied as additive", res, err)
	}
	// Restating the kind without an aggregation keeps non_additive.
	if spec, _ := o.KindsFor(ns).Spec("gauge"); spec.Predicates["reading"].EffectiveAggregation().Class != domain.AggregationNonAdditive {
		t.Errorf("restating gauge flipped reading's aggregation to %+v", spec.Predicates["reading"].EffectiveAggregation())
	}

	// Populate it through the real store.
	events := postgres.NewPgEventStore(pool, o)
	if _, err := events.RecordObservation(ctx, domain.Observation{NamespaceID: ns, EntityID: "gauge/G1", Predicate: "reading",
		Value: domain.StatementValue{Type: "number", Number: 25.01}, OccurredAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}

	// Populated: giving it a unit, or making it state again, is breaking and refused.
	for name, v := range map[string]domain.ValueSpec{
		"add a unit":      {Type: "number", Temporal: domain.TemporalSeries, Quantity: &domain.Quantity{Kind: "length", Unit: "mm"}},
		"series -> state": {Type: "number"},
		"derived origin":  {Type: "number", Temporal: domain.TemporalSeries, Origin: &domain.PropertyOrigin{Derived: &domain.DerivedOrigin{Function: "avg@1", Inputs: []string{"site"}}}},
	} {
		res, err := apply(gauge(v))
		if !errors.Is(err, domain.ErrOntologyChangeRefused) || res.Class != domain.ChangeBreaking || res.Applied {
			t.Errorf("%s on a populated property: %+v, %v; want refused as breaking", name, res, err)
		}
	}
	// Populated: aggregation and freshness only shape reads — additive, applied.
	res, err = apply(gauge(domain.ValueSpec{Type: "number", Temporal: domain.TemporalSeries,
		Aggregation: &domain.Aggregation{Class: domain.AggregationAdditive}, Freshness: "1h"}))
	if err != nil || !res.Applied || res.Class != domain.ChangeAdditive {
		t.Fatalf("aggregation + freshness on a populated property: %+v, %v; want applied as additive", res, err)
	}
	// The other property is unpopulated: a unit on it is still additive.
	g := gauge(domain.ValueSpec{Type: "number", Temporal: domain.TemporalSeries,
		Aggregation: &domain.Aggregation{Class: domain.AggregationAdditive}, Freshness: "1h"})
	g.Predicates["depth"] = domain.ValueSpec{Type: "number"}
	if _, err := apply(g); err != nil {
		t.Fatal(err)
	}
	g.Predicates["depth"] = domain.ValueSpec{Type: "number", Quantity: &domain.Quantity{Kind: "length", Unit: "m"}}
	if res, err := apply(g); err != nil || res.Class != domain.ChangeAdditive {
		t.Errorf("a unit on an unpopulated sibling: %+v, %v; want additive", res, err)
	}
}
