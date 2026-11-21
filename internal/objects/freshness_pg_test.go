package objects_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
)

// ADR-0161 D9 over real Postgres (M1-T10): freshness judged at the evaluation
// time through GetObject, ListObjects and the as-of read, and currency sums
// judged on the rows. History goes through the REAL stores; the reader's clock
// (objects.WithClock) is set to fixed instants.

type frEnv struct {
	t        *testing.T
	ctx      context.Context
	ns       string
	events   *postgres.PgEventStore
	evidence func(id, source string, learned time.Time)
}

func newFrEnv(t *testing.T, ns string, tables []string, kinds ...domain.KindSpec) (*frEnv, func(now time.Time) *objects.Reader) {
	t.Helper()
	pool, ctx := pgPool(t)
	clean := func() {
		bg := context.Background()
		for _, q := range []string{`DELETE FROM typed_row_retirements WHERE namespace_id = $1`, `DELETE FROM observations WHERE namespace_id = $1`,
			`DELETE FROM evidence WHERE namespace_id = $1`} {
			_, _ = pool.Exec(bg, q, ns) // best-effort cleanup of a test namespace
		}
		for _, k := range tables {
			_, _ = pool.Exec(bg, `DROP TABLE IF EXISTS `+objects.TableName(k))                                  // test-only
			_, _ = pool.Exec(bg, `DELETE FROM object_table_builds WHERE table_name = $1`, objects.TableName(k)) // test-only
		}
	}
	clean()
	t.Cleanup(clean)
	o, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: kinds}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &frEnv{t: t, ctx: ctx, ns: ns, events: postgres.NewPgEventStore(pool, o)}
	write := func(name, source string, learned time.Time) {
		id := string(fixtureEvidenceID(name))
		if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
			VALUES (evidence_id_key($1),$2,$3,$1,'sha256:test','{ops}','{}',$4)`, id, ns, source, learned); err != nil {
			t.Fatal(err)
		}
	}
	e.evidence = write
	return e, func(now time.Time) *objects.Reader {
		return objects.NewReader(pool, o, o, objects.WithClock(func() time.Time { return now }))
	}
}

func (e *frEnv) observe(entity, pred string, v domain.StatementValue, at time.Time, ev, ref, unit string) {
	e.t.Helper()
	v.Predicate = pred
	if _, err := e.events.RecordObservation(e.ctx, domain.Observation{NamespaceID: e.ns, EntityID: entity, Predicate: pred,
		Value: v, OccurredAt: at, EvidenceID: fixtureEvidenceID(ev), SourceRef: ref, Unit: unit}); err != nil {
		e.t.Fatal(err)
	}
}

func frProp(v domain.ObjectView, name string) (domain.ObjectProperty, bool) {
	for _, p := range v.Properties {
		if p.Property == name {
			return p, true
		}
	}
	return domain.ObjectProperty{}, false
}

// U10 through the real path: the winner's age is measured from its source's
// last confirmation at the evaluation time; a stale value is flagged on
// GetObject with fresher alternatives, and is absent from filters and counts
// unless IncludeStale; the as-of verdict depends on the as-of time only.
func TestPg_A1_U10_StaleValuesAtEvaluationTime(t *testing.T) {
	const ns = "frtest-u10"
	kind := domain.KindSpec{Kind: "frorder", Table: true, Predicates: map[string]domain.ValueSpec{
		"status": {Type: "text", Freshness: "24h"},
		"total":  {Type: "number"},
	}}
	e, readerAt := newFrEnv(t, ns, []string{"frorder"}, kind)
	jun := func(d, h int) time.Time { return time.Date(2026, 6, d, h, 0, 0, 0, time.UTC) }
	text := func(s string) domain.StatementValue { return domain.StatementValue{Type: "text", Text: s} }
	// erp says open (event 1 January), delivered 1 June; crm says closed with an
	// older event time (it loses), delivered — confirming the object — 2 June.
	e.evidence(ns+"-erp", "erp", jun(1, 0))
	e.evidence(ns+"-crm", "crm", jun(2, 0))
	e.observe("frorder/O-1", "status", text("open"), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ns+"-erp", "erp:1", "")
	e.observe("frorder/O-1", "status", text("closed"), time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC), ns+"-crm", "crm:1", "")
	e.observe("frorder/O-1", "total", domain.StatementValue{Type: "number", Number: 5}, jun(1, 0), ns+"-erp", "erp:2", "")
	scope := domain.ScopeSystem
	open := []domain.ObjectCondition{{Property: "status", Op: domain.ObjectOpEq, Values: []domain.StatementValue{text("open")}}}
	count := []domain.ObjectMetric{{Fn: domain.ObjectMetricCount}}

	fresh := readerAt(jun(1, 12))
	v, err := fresh.Get(e.ctx, scope, ns, "frorder/O-1")
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := frProp(v, "status"); st.Value.Text != "open" || st.Stale || st.Age != 12*time.Hour {
		t.Fatalf("1 June 12:00: status %+v, want open, fresh at 12h (the event time is not the clock)", st)
	}
	if res, err := fresh.List(e.ctx, scope, domain.ObjectsQuery{Namespace: ns, Kind: "frorder", Where: open}); err != nil || len(res.Rows) != 1 {
		t.Fatalf("a fresh value matches its filter: %+v %v", res, err)
	}

	late := readerAt(jun(3, 0))
	v, err = late.Get(e.ctx, scope, ns, "frorder/O-1")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := frProp(v, "status")
	if st.Value.Text != "open" || !st.Stale || st.Age != 48*time.Hour {
		t.Fatalf("3 June: status %+v, want open shown, stale at 48h", st)
	}
	if len(st.Alternatives) == 0 || st.Alternatives[0].Source != "crm" || st.Alternatives[0].Value.Text != "closed" {
		t.Fatalf("a stale value lists the fresher source's value as an alternative: %+v", st.Alternatives)
	}
	if tot, _ := frProp(v, "total"); tot.Stale {
		t.Fatalf("a property without freshness is never stale: %+v", tot)
	}
	for name, q := range map[string]domain.ObjectsQuery{
		"filter": {Namespace: ns, Kind: "frorder", Where: open},
		"count":  {Namespace: ns, Kind: "frorder", Where: open, Metrics: count},
	} {
		res, err := late.List(e.ctx, scope, q)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		withStale := q
		withStale.IncludeStale = true
		all, err := late.List(e.ctx, scope, withStale)
		if err != nil {
			t.Fatalf("%s include_stale: %v", name, err)
		}
		if name == "filter" && (len(res.Rows) != 0 || len(all.Rows) != 1) {
			t.Fatalf("filter: stale excluded %d rows (want 0), with include_stale %d (want 1)", len(res.Rows), len(all.Rows))
		}
		if name == "count" && (len(res.Groups) != 1 || res.Groups[0].Metrics[0].Number != 0 || all.Groups[0].Metrics[0].Number != 1) {
			t.Fatalf("count: %+v / include_stale %+v, want 0 / 1", res.Groups, all.Groups)
		}
	}
	// The list rows show a stale value as absent unless include_stale.
	rows, _ := late.List(e.ctx, scope, domain.ObjectsQuery{Namespace: ns, Kind: "frorder", Fields: []string{"status"}})
	if len(rows.Rows) != 1 || len(rows.Rows[0].Values) != 0 {
		t.Fatalf("list rows: %+v, want the object with status absent", rows.Rows)
	}

	// As of 3 June (reconstructed: learned by T), whatever day the read runs.
	for _, clock := range []time.Time{jun(4, 0), time.Date(2027, 6, 4, 0, 0, 0, 0, time.UTC)} {
		v, err := readerAt(clock).GetAsOf(e.ctx, scope, ns, "frorder/O-1", domain.ObjectAsOf{At: jun(3, 0), View: domain.ObjectViewReconstructed})
		if err != nil {
			t.Fatal(err)
		}
		if st, _ := frProp(v, "status"); !st.Stale || st.Age != 48*time.Hour {
			t.Fatalf("as of 3 June read on %s: %+v, want stale at 48h", clock.Format(time.DateOnly), st)
		}
	}
	v, err = readerAt(jun(4, 0)).GetAsOf(e.ctx, scope, ns, "frorder/O-1", domain.ObjectAsOf{At: jun(1, 12), View: domain.ObjectViewReconstructed})
	if st, _ := frProp(v, "status"); err != nil || st.Stale || st.Age != 12*time.Hour {
		t.Fatalf("as of 1 June 12:00: %+v %v, want fresh at 12h", st, err)
	}
}

// U5's execution half: a sum of a currency amount is exact within one
// currency and refused across currencies, naming them; grouping by the
// currency answers each bucket.
func TestPg_A1_U5_CurrencySumsAreJudgedOnTheRows(t *testing.T) {
	const ns = "frtest-u5"
	add := domain.Aggregation{Class: domain.AggregationAdditive}
	kind := domain.KindSpec{Kind: "frreading", Table: true, Predicates: map[string]domain.ValueSpec{
		"amount":   {Type: domain.ValueTypeDecimal, Aggregation: &add, Quantity: &domain.Quantity{Kind: domain.QuantityKindCurrency}},
		"currency": {Type: "text"},
	}}
	e, readerAt := newFrEnv(t, ns, []string{"frreading"}, kind)
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	e.evidence(ns+"-ev", "erp", at)
	dec := func(s string) domain.StatementValue {
		return domain.StatementValue{Type: domain.ValueTypeDecimal, Decimal: s}
	}
	text := func(s string) domain.StatementValue { return domain.StatementValue{Type: "text", Text: s} }
	e.observe("frreading/R-1", "amount", dec("10.00"), at, ns+"-ev", "r1a", "EUR")
	e.observe("frreading/R-1", "currency", text("EUR"), at, ns+"-ev", "r1c", "")
	e.observe("frreading/R-2", "amount", dec("5.50"), at, ns+"-ev", "r2a", "EUR")
	e.observe("frreading/R-2", "currency", text("EUR"), at, ns+"-ev", "r2c", "")
	r := readerAt(at)
	sum := []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "amount"}}
	res, err := r.List(e.ctx, domain.ScopeSystem, domain.ObjectsQuery{Namespace: ns, Kind: "frreading", Metrics: sum})
	if err != nil || len(res.Groups) != 1 || !domain.DecimalsEqual(res.Groups[0].Metrics[0].Decimal, "15.50") {
		t.Fatalf("one currency: %+v %v, want 15.50 exactly", res.Groups, err)
	}
	e.observe("frreading/R-3", "amount", dec("5.50"), at, ns+"-ev", "r3a", "USD")
	e.observe("frreading/R-3", "currency", text("USD"), at, ns+"-ev", "r3c", "")
	_, err = r.List(e.ctx, domain.ScopeSystem, domain.ObjectsQuery{Namespace: ns, Kind: "frreading", Metrics: sum})
	if !errors.Is(err, domain.ErrCannotExpress) || !strings.Contains(err.Error(), "EUR, USD") {
		t.Fatalf("mixed currencies: %v, want ErrCannotExpress naming EUR, USD", err)
	}
	res, err = r.List(e.ctx, domain.ScopeSystem, domain.ObjectsQuery{Namespace: ns, Kind: "frreading", GroupBy: []string{"currency"}, Metrics: sum})
	if err != nil || len(res.Groups) != 2 || !domain.DecimalsEqual(res.Groups[0].Metrics[0].Decimal, "15.50") ||
		!domain.DecimalsEqual(res.Groups[1].Metrics[0].Decimal, "5.50") {
		t.Fatalf("grouped by currency: %+v %v, want EUR 15.50 and USD 5.50", res.Groups, err)
	}
	// The as-of group applies the same rule.
	_, err = r.List(e.ctx, domain.ScopeSystem, domain.ObjectsQuery{Namespace: ns, Kind: "frreading", Metrics: sum,
		AsOf: &domain.ObjectAsOf{At: time.Now().Add(time.Hour), View: domain.ObjectViewObserved, Entities: []string{"frreading/R-1", "frreading/R-3"}}})
	if !errors.Is(err, domain.ErrCannotExpress) {
		t.Fatalf("as-of group over mixed currencies: %v, want ErrCannotExpress", err)
	}
}
