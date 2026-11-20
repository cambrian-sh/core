package objects_test

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ADR-0161 D2 (M1-T5): a decimal property end to end over real Postgres —
// observation and knowledge-item writes land exactly in NUMERIC (history and
// object row), filters, sorts and keyset pages compare exactly, sum is exact
// (0.1 + 0.2 = 0.3, scale kept), and two sources that agree on 10.0 / 10.00
// are not a conflict.
func TestPg_DecimalPropertyEndToEnd(t *testing.T) {
	const kind = "decinv"
	e := newEnv(t, "dec-test", []string{kind}, domain.KindSpec{Kind: kind, Table: true, Predicates: map[string]domain.ValueSpec{
		"amount":   {Type: domain.ValueTypeDecimal, Aggregation: &domain.Aggregation{Class: domain.AggregationAdditive}},
		"currency": {Type: "text"},
	}})
	dec := func(s string) domain.StatementValue {
		return domain.StatementValue{Type: domain.ValueTypeDecimal, Decimal: s}
	}
	ev := e.evidence("ev-dec-a", "erp")
	evB := e.evidence("ev-dec-b", "crm")
	e.mustObserve(kind+"/I-1", "amount", dec("0.1"), 0, ev, "i1")
	e.mustObserve(kind+"/I-2", "amount", dec("0.2"), 0, ev, "i2")
	e.mustObserve(kind+"/I-3", "amount", dec("10.00"), 0, ev, "i3")
	e.mustObserve(kind+"/I-3", "amount", dec("10.0"), time.Minute, evB, "i3b")
	if err := e.observe(kind+"/I-4", "amount", dec("1e3"), 0, ev, "i4"); err == nil {
		t.Fatal("an exponent was stored as a decimal")
	}
	if err := e.assert(kind, kind+"/I-5", "erp", 0, "k5", domain.StatementValue{Predicate: "amount", Type: domain.ValueTypeDecimal, Decimal: "2.50"}); err != nil {
		t.Fatalf("a decimal knowledge item: %v", err)
	}

	r := objects.NewReader(e.pool, e.onto, e.onto)
	scope := domain.ScopeMaintenance
	// History keeps the exact text.
	hist, err := e.events.History(e.ctx, e.ns, kind+"/I-3", "amount", time.Time{}, time.Now().Add(time.Hour))
	if err != nil || len(hist) != 2 || hist[0].Value.Decimal == "" {
		t.Fatalf("history: %+v %v", hist, err)
	}
	// GetObject: 10.0 vs 10.00 from two sources is one value, no conflict.
	view, err := r.Get(e.ctx, scope, e.ns, kind+"/I-3")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Properties) != 1 || view.Properties[0].Value.Decimal != "10.0" || view.Properties[0].Conflict {
		t.Fatalf("I-3 amount = %+v, want 10.0 (the later), no conflict", view.Properties)
	}
	// Exact sum over every visible row: 0.1 + 0.2 + 10.0 + 2.50 = 12.80.
	res, err := r.List(e.ctx, scope, domain.ObjectsQuery{Namespace: e.ns, Kind: kind,
		Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "amount"}, {Fn: domain.ObjectMetricMax, Property: "amount"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Groups) != 1 || res.Groups[0].Metrics[0].Type != domain.ValueTypeDecimal ||
		!domain.DecimalsEqual(res.Groups[0].Metrics[0].Decimal, "12.80") || res.Groups[0].Metrics[1].Decimal != "10.0" {
		t.Fatalf("sum/max = %+v, want exactly 12.80 and 10.0", res.Groups)
	}
	// Filter (exact compare) and keyset paging sorted by the decimal.
	q := domain.ObjectsQuery{Namespace: e.ns, Kind: kind, PageSize: 1,
		Where:   []domain.ObjectCondition{{Property: "amount", Op: domain.ObjectOpGt, Values: []domain.StatementValue{dec("0.1")}}},
		OrderBy: []domain.ObjectOrder{{Property: "amount"}}}
	var got []string
	for i := 0; i < 5; i++ {
		page, err := r.List(e.ctx, scope, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Rows {
			got = append(got, row.EntityID+"="+row.Values[0].Value.Decimal)
		}
		if page.NextPageToken == "" {
			break
		}
		q.PageToken = page.NextPageToken
	}
	want := []string{kind + "/I-2=0.2", kind + "/I-5=2.50", kind + "/I-3=10.0"}
	if len(got) != len(want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pages = %v, want %v", got, want)
		}
	}
}
