package objects

import (
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// Paged as-of reads and group totals (ADR-0161 D6 amendment, ENG-2877): what
// the request checks admit and refuse before anything runs.
func TestPaged_RequestChecks(t *testing.T) {
	kinds, rels := m1Registries(t, `[{"kind":"inv","table":true,"predicates":{
		"residual":{"type":"decimal","temporal":"balance","aggregation":{"semi_additive":["partner"]}},
		"partner":{"type":"text"},"invoice_date":{"type":"date"}}}]`)
	end := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	window := &domain.ObjectTimeWindow{From: time.Unix(0, 0).UTC(), To: end}
	paged := func() *domain.ObjectAsOf {
		return &domain.ObjectAsOf{At: end, View: domain.ObjectViewReconstructed, EventWindow: window, Paged: true}
	}
	sum := []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "residual"}}

	ok := map[string]domain.ObjectsQuery{
		"paged group totals": {Kind: "inv", GroupBy: []string{"partner"}, Metrics: sum, GroupTotals: true, AsOf: paged()},
		"paged group with a token": {Kind: "inv", GroupBy: []string{"partner"}, Metrics: sum, AsOf: paged(),
			PageToken: encodeToken(domain.ObjectsQuery{Kind: "inv", GroupBy: []string{"partner"}, Metrics: sum, AsOf: paged()}, checked{}, nil, "inv/1")},
		"paged list":                   {Kind: "inv", Fields: []string{"invoice_date"}, PageSize: 200, AsOf: paged()},
		"current group totals":         {Kind: "inv", GroupBy: []string{"partner"}, Metrics: append(sum, domain.ObjectMetric{Fn: domain.ObjectMetricCount}), GroupTotals: true},
		"totals of a count, no groups": {Kind: "inv", Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricCount}}, GroupTotals: true},
	}
	for name, q := range ok {
		c, err := validate(q, kinds, rels)
		if err != nil {
			t.Errorf("%s: %v, want accepted", name, err)
			continue
		}
		if c.Paged != (q.AsOf != nil && q.AsOf.Paged) || c.Totals != q.GroupTotals {
			t.Errorf("%s: paged %v totals %v", name, c.Paged, c.Totals)
		}
		if name == "paged group with a token" {
			if cur, err := decodeToken(q, c); err != nil || cur == nil || cur.ID != "inv/1" {
				t.Errorf("a paged group request's token: %+v %v", cur, err)
			}
		}
	}

	bad := map[string]domain.ObjectsQuery{
		"paged without a window": {Kind: "inv", Fields: []string{"invoice_date"},
			AsOf: &domain.ObjectAsOf{At: end, View: domain.ObjectViewReconstructed, Entities: []string{"inv/1"}, Paged: true}},
		"paged list with order_by":    {Kind: "inv", OrderBy: []domain.ObjectOrder{{Property: "invoice_date"}}, AsOf: paged()},
		"totals on a list":            {Kind: "inv", Fields: []string{"invoice_date"}, GroupTotals: true},
		"totals of an average":        {Kind: "inv", GroupBy: []string{"partner"}, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricAvg, Property: "residual"}}, GroupTotals: true},
		"totals of a max":             {Kind: "inv", Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricMax, Property: "invoice_date"}}, GroupTotals: true},
		"a token on an unpaged group": {Kind: "inv", GroupBy: []string{"partner"}, Metrics: sum, PageToken: "x"},
		"a token on an as-of unpaged group": {Kind: "inv", GroupBy: []string{"partner"}, Metrics: sum, PageToken: "x",
			AsOf: &domain.ObjectAsOf{At: end, View: domain.ObjectViewReconstructed, EventWindow: window}},
	}
	for name, q := range bad {
		if _, err := validate(q, kinds, rels); !errors.Is(err, domain.ErrObjectsInvalid) {
			t.Errorf("%s: %v, want refused as invalid", name, err)
		}
	}
	// Totals keep the declarations' grouping rule: a balance summed without
	// its summable dimension is still refused (ADR-0161 D9).
	if _, err := validate(domain.ObjectsQuery{Kind: "inv", Metrics: sum, GroupTotals: true, AsOf: paged()}, kinds, rels); !errors.Is(err, domain.ErrCannotExpress) {
		t.Errorf("totals of a balance with no grouping: %v, want cannot express", err)
	}
}

// totalsOf folds the groups into one bucket; without GroupTotals the
// grouping is kept.
func TestPaged_TotalsFoldTheGroups(t *testing.T) {
	c := checked{GroupBy: []prop{{Name: "partner", Type: "text"}}, Totals: true}
	if got := totalsOf(c); len(got.GroupBy) != 0 {
		t.Fatalf("totals keep group keys: %+v", got.GroupBy)
	}
	c.Totals = false
	if got := totalsOf(c); len(got.GroupBy) != 1 {
		t.Fatalf("groups lost without totals: %+v", got.GroupBy)
	}
	views := []domain.ObjectView{
		{EntityID: "inv/1", Properties: []domain.ObjectProperty{{Property: "partner", Value: domain.StatementValue{Type: "text", Text: "a"}},
			{Property: "residual", Value: domain.StatementValue{Type: domain.ValueTypeDecimal, Decimal: "10.5"}}}},
		{EntityID: "inv/2", Properties: []domain.ObjectProperty{{Property: "partner", Value: domain.StatementValue{Type: "text", Text: "b"}},
			{Property: "residual", Value: domain.StatementValue{Type: domain.ValueTypeDecimal, Decimal: "4.25"}}}},
	}
	p := prop{Name: "residual", Type: domain.ValueTypeDecimal}
	c = checked{GroupBy: []prop{{Name: "partner", Type: "text"}}, Totals: true,
		Metrics: []metric{{Fn: domain.ObjectMetricSum, Prop: &p}, {Fn: domain.ObjectMetricCount}}}
	groups, truncated, err := groupViews(totalsOf(c), views)
	if err != nil || truncated || len(groups) != 1 {
		t.Fatalf("totals: %+v %v %v", groups, truncated, err)
	}
	if got := groups[0].Metrics[0].Decimal; got != "14.75" {
		t.Errorf("sum over the groups %q, want 14.75", got)
	}
	if got := groups[0].Metrics[1].Number; got != 2 {
		t.Errorf("count over the groups %v, want 2", got)
	}
}
