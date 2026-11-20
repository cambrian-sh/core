package objects

import (
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0161 D1 on the object model beyond the acceptance tests: a metric over a
// series property is refused like a filter, a series property stays readable
// as a field, and a derived property ignores a value from its own function's
// older version.
func TestDimensions_SeriesMetricRefusedFieldAllowed(t *testing.T) {
	kinds, rels := m1Registries(t, m1PartKinds)
	_, err := validate(domain.ObjectsQuery{Kind: "part", Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricAvg, Property: "diameter"}}}, kinds, rels)
	if !errors.Is(err, domain.ErrCannotExpress) {
		t.Errorf("avg over a series: %v, want ErrCannotExpress", err)
	}
	if _, err := validate(domain.ObjectsQuery{Kind: "part", Fields: []string{"diameter", "status"}}, kinds, rels); err != nil {
		t.Errorf("selecting a series property as a field: %v, want accepted", err)
	}
	if _, err := validate(domain.ObjectsQuery{Kind: "part", Where: []domain.ObjectCondition{{Property: "status", Op: domain.ObjectOpEq,
		Values: []domain.StatementValue{{Type: "text", Text: "open"}}}}}, kinds, rels); err != nil {
		t.Errorf("filter on a state property: %v", err)
	}
}

func TestDimensions_DerivedTakesOnlyItsFunctionVersion(t *testing.T) {
	kinds, _ := m1Registries(t, `[{"kind":"order","table":true,"predicates":{
		"margin":{"type":"number","origin":{"derived":{"function":"margin@2","inputs":["revenue"]}}},
		"revenue":{"type":"number"}}}]`)
	spec, _ := kinds.Spec("order")
	at := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	st := Current(spec, []Candidate{
		{Predicate: "margin", Value: m1Num(0.2), At: at.Add(time.Hour), Source: "derived:margin@1", ID: "d0"},
		{Predicate: "margin", Value: m1Num(0.3), At: at, Source: "derived:margin@2", ID: "d1"},
		{Predicate: "revenue", Value: m1Num(100), At: at, Source: "erp", ID: "o1"},
	})
	if got := st.Props["margin"].Value.Number; got != 0.3 {
		t.Errorf("margin = %v, want margin@2's 0.3", got)
	}
	if st.Props["revenue"].Value.Number != 100 {
		t.Error("a source property lost its value")
	}
	// Only source values for a derived property: no current value at all.
	if st := Current(spec, []Candidate{{Predicate: "margin", Value: m1Num(0.9), At: at, Source: "erp", ID: "o2"}}); len(st.Props) != 0 {
		t.Errorf("a derived property took a source value: %+v", st.Props)
	}
}
