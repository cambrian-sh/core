package objects

// Acceptance tests of ADR-0161 for the object model's pure core (current value,
// query validation) — written before the feature code (M1-T1, ENG-2318). Each
// test's name carries its acceptance-test ID; a test whose behaviour does not
// exist yet skips naming the M1 ticket that turns it green, and with
// CAMBRIAN_ACCEPTANCE_RED=1 runs on and fails for the missing behaviour.
//
// Declarations that need ADR-0161 D1 fields are JSON decoded strictly
// (m1StrictKinds): today the decode fails naming the unknown field; once the
// field exists the same fixture reaches the real assertion beneath it.

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

const m1RedEnv = "CAMBRIAN_ACCEPTANCE_RED"

func m1Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv(m1RedEnv) == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

func m1RequireField(t *testing.T, v any, name string) {
	t.Helper()
	if _, ok := reflect.TypeOf(v).FieldByName(name); !ok {
		t.Fatalf("%T has no field %s", v, name)
	}
}

func m1StrictKinds(t *testing.T, doc string) []domain.KindSpec {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader([]byte(doc)))
	dec.DisallowUnknownFields()
	var out []domain.KindSpec
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("kind declaration does not decode (ADR-0161 D1 field missing?): %v", err)
	}
	return out
}

// m1Registries builds the registries validate() reads from strictly decoded kinds.
func m1Registries(t *testing.T, doc string) (*domain.KindRegistry, *domain.RelationRegistry) {
	t.Helper()
	kinds, err := domain.NewKindRegistry(m1StrictKinds(t, doc), nil)
	if err != nil {
		t.Fatal(err)
	}
	rels, err := domain.NewRelationRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	return kinds, rels
}

// m1Num is a number literal (plan_test.go's nv is in this package too; a
// distinct name keeps the files independent).
func m1Num(n float64) domain.StatementValue { return domain.StatementValue{Type: "number", Number: n} }

func m1WantCannotExpress(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, domain.ErrCannotExpress) {
		t.Errorf("%s: err = %v, want ErrCannotExpress with a reason", what, err)
		return
	}
	if strings.TrimSpace(strings.TrimSuffix(err.Error(), domain.ErrCannotExpress.Error())) == "" {
		t.Errorf("%s: ErrCannotExpress carries no reason: %q", what, err)
	}
}

const m1PartKinds = `[{"kind":"part","table":true,"predicates":{
	"diameter":{"type":"number","temporal":"series","quantity":{"kind":"length","unit":"mm"}},
	"status":{"type":"text"}}}]`

// U1 A series property has no single current value; GetObject returns the
// series or a window summary; filter, sort or group on a series property in
// ListObjects is refused with ErrCannotExpress (D1) [F25].
func TestA1_U1_SeriesHasNoCurrentValueAndIsNotQueryable(t *testing.T) {
	kinds, rels := m1Registries(t, m1PartKinds)
	for _, q := range []domain.ObjectsQuery{
		{Kind: "part", Where: []domain.ObjectCondition{{Property: "diameter", Op: domain.ObjectOpGt, Values: []domain.StatementValue{m1Num(25)}}}},
		{Kind: "part", OrderBy: []domain.ObjectOrder{{Property: "diameter"}}},
		{Kind: "part", GroupBy: []string{"diameter"}, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricCount}}},
	} {
		_, err := validate(q, kinds, rels)
		m1WantCannotExpress(t, "query on a series property", err)
	}
	// No single current value: Current never projects a series property into
	// the object row (GetObject serves it as the series / window summary, D6).
	spec, _ := kinds.Spec("part")
	at := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	st := Current(spec, []Candidate{
		{Predicate: "diameter", Value: m1Num(25.01), At: at, ID: "o1"},
		{Predicate: "diameter", Value: m1Num(25.03), At: at.Add(time.Minute), ID: "o2"},
		{Predicate: "status", Value: domain.StatementValue{Type: "text", Text: "open"}, At: at, ID: "o3"},
	})
	if _, ok := st.Props["diameter"]; ok {
		t.Errorf("series property diameter has a current value %v; want none", st.Props["diameter"])
	}
	if _, ok := st.Props["status"]; !ok {
		t.Error("state property status lost its current value")
	}
}

// U2 A balance property is summed only across its declared dimensions (D1, D9).
func TestA1_U2_BalanceSummedOnlyAcrossDeclaredDimensions(t *testing.T) {
	kinds, rels := m1Registries(t, `[{"kind":"stock","table":true,"predicates":{
		"on_hand":{"type":"number","temporal":"balance","aggregation":{"semi_additive":["warehouse","product"]}},
		"warehouse":{"type":"text"},"product":{"type":"text"},"period":{"type":"text"}}}]`)
	sum := []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "on_hand"}}
	// Owner resolution (2026-11-20): summing across the declared dimensions —
	// a group-by across objects — is allowed; summing a balance's series over
	// TIME (a window summary, D6) is refused.
	if _, err := validate(domain.ObjectsQuery{Kind: "stock", GroupBy: []string{"product"}, Metrics: sum}, kinds, rels); err != nil {
		t.Errorf("sum of a balance across warehouses grouped by product: %v, want accepted", err)
	}
	if _, err := validate(domain.ObjectsQuery{Kind: "stock", GroupBy: []string{"warehouse"}, Metrics: sum}, kinds, rels); err != nil {
		t.Errorf("sum of a balance across products grouped by warehouse: %v, want accepted", err)
	}
	// The declaration itself (M1-T4): balance + semi_additive over declared
	// dimensions is accepted and read back as declared.
	spec, _ := kinds.Spec("stock")
	if agg := spec.Predicates["on_hand"].EffectiveAggregation(); agg.Class != domain.AggregationSemiAdditive ||
		strings.Join(agg.Dimensions, ",") != "warehouse,product" {
		t.Errorf("on_hand aggregation = %+v, want semi_additive over warehouse, product", agg)
	}
	t.Run("a balance summed over time is refused (window summaries, M1-T9)", func(t *testing.T) {
		m1Pending(t, "ENG-2328 (M1-T9) + ENG-2329 (M1-T10)", "no window-summary API (D6) to refuse a balance summed over time")
		// Window summary over time (series reads are M1-T9's, D6): for one stock
		// object, a summary of on_hand over "last 30 days" with fn sum ->
		// ErrCannotExpress naming "balance summed over time"; fn last / avg / min /
		// max over the same window -> accepted (avg of a balance over time is a
		// meaningful average level). No window-summary API exists yet.
		t.Fatal("ADR-0161 U2: no window summary to refuse a balance summed over time")
	})
}

// U3 A derived property cannot be targeted by a mapping; its value never
// replaces a source value (D1).
func TestA1_U3_DerivedNeverReplacesSourceValue(t *testing.T) {
	kinds, _ := m1Registries(t, `[{"kind":"order","table":true,"predicates":{
		"margin":{"type":"number","origin":{"derived":{"function":"margin@1","inputs":["revenue","cost"]}}},
		"revenue":{"type":"number"}}}]`)
	spec, _ := kinds.Spec("order")
	at := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	// A source observation of a derived property (a mapping must not be able to
	// write one; if one exists anyway it never wins over the derived value).
	st := Current(spec, []Candidate{
		{Predicate: "margin", Value: m1Num(0.31), At: at, Source: "derived:margin@1", ID: "d1"},
		{Predicate: "margin", Value: m1Num(0.99), At: at.Add(time.Hour), Source: "erp", ID: "o2"},
	})
	if got := st.Props["margin"].Value.Number; got != 0.31 {
		t.Errorf("derived margin = %v, want the derived 0.31 (a source value never replaces it)", got)
	}
	// Mapping side (premium ingressstudio, same ticket): a mapping whose target
	// is a derived property is refused at save with the property named.
}

// U5 Summing absolute temperatures, mixing currencies, adding gauge and
// absolute pressure are refused (D9).
//
// Owner resolution (2026-11-20): test the refusals that can actually arise —
// sum/avg of an absolute-temperature property, and a sum over a currency
// (decimal) property whose rows carry different currencies. (ObjectsQuery has
// no expression combining two properties, so gauge + absolute pressure cannot
// be asked.)
func TestA1_U5_PhysicallyMeaninglessSumsRefused(t *testing.T) {
	m1Pending(t, "ENG-2329 (M1-T10)", "no D9 additivity checks on quantity kinds and currencies (the decimal type exists since M1-T5)")
	kinds, rels := m1Registries(t, `[{"kind":"reading","table":true,"predicates":{
		"temp":{"type":"number","aggregation":"additive","quantity":{"kind":"thermodynamic_temperature","unit":"K"}},
		"amount":{"type":"decimal","aggregation":"additive","quantity":{"kind":"currency"}},
		"currency":{"type":"text"}}}]`)
	for _, fn := range []string{domain.ObjectMetricSum, domain.ObjectMetricAvg} {
		_, err := validate(domain.ObjectsQuery{Kind: "reading", Metrics: []domain.ObjectMetric{{Fn: fn, Property: "temp"}}}, kinds, rels)
		m1WantCannotExpress(t, fn+" of an absolute temperature", err)
	}
	// Currency sums are judged on the rows (validate cannot see them): the sum
	// itself validates, and the executor refuses it when the summed rows carry
	// more than one currency. Intended (Reader.List over Postgres, same ticket):
	//   rows amount 10.00 EUR, 5.50 EUR       -> sum = decimal 15.50 exactly
	//   rows amount 10.00 EUR, 5.50 USD       -> ErrCannotExpress naming the
	//                                            currencies EUR, USD
	//   GroupBy currency over the mixed rows  -> two buckets, each summed exactly
	if _, err := validate(domain.ObjectsQuery{Kind: "reading", Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "amount"}}}, kinds, rels); err != nil {
		t.Errorf("sum of a decimal currency amount must validate (refused at execution only when currencies differ): %v", err)
	}
	t.Fatal("ADR-0161 U5: no execution-time refusal of a sum over rows in different currencies")
}

// U9 objects.Current over the observed and reconstructed candidate sets
// returns the documented winner (D6).
func TestA1_U9_CurrentOverBothViewsReturnsDocumentedWinner(t *testing.T) {
	m1Pending(t, "ENG-2328 (M1-T9)", "no as-of candidate sets (observed / reconstructed) to feed objects.Current")
	m1RequireField(t, Candidate{}, "LearnedAt")
	m1RequireField(t, Candidate{}, "AppliedAt")
	m1RequireField(t, Candidate{}, "MappingRevision")
	// Intended (D5 clocks on Candidate; candidate-set builders from T9):
	//   history: r1 (mapping rev 1) applied 09:00, value 7; repair at 12:00
	//   writes r2 (mapping rev 2) value 9 and retires r1 (superseded) at 12:00.
	//   observed @ 10:00       -> winner r1 (7): applied by T, no retirement covers T
	//   observed @ 13:00       -> winner r2 (9)
	//   reconstructed @ 10:00  -> winner r2 (9): current mapping revision, learned by T
	//                             (learned_at of r2 = the evidence's received_at, 08:55)
	//   reconstructed @ 08:00  -> no value (nothing learned by T)
	// Both answers come from the same Current() over different candidate sets.
}

// U10 Freshness: winner's age at T (D9 clock) over the limit -> stale,
// identical whichever day an as-of read runs; stale values are excluded from
// filters, groups and metrics unless the query asks include_stale (D9) [F16].
func TestA1_U10_FreshnessAtEvaluationTime(t *testing.T) {
	m1Pending(t, "ENG-2329 (M1-T10)", "no freshness limit on ValueSpec, no stale flag on Property, no include_stale on ObjectsQuery")
	m1RequireField(t, Property{}, "Stale")
	m1RequireField(t, domain.ObjectsQuery{}, "IncludeStale")
	// Owner resolution (2026-11-20): the reader gets an injectable clock. Current
	// reads already need "now" as their evaluation time T, so it is a reader
	// option the production path uses (production: time.Now), not a test helper
	// in a production file; this test sets it to fixed instants.
	// Intended:
	//   freshness 24h on order.status; the winning source last confirmed the
	//   object (learned_at) at 2026-06-01T00:00Z, value event time 2026-01-01.
	//   evaluated at 2026-06-01T12:00Z -> fresh (age 12h; event time is NOT the clock)
	//   evaluated at 2026-06-03T00:00Z -> stale, age 48h shown, fresher values
	//                                     of other sources listed as alternatives
	//   as-of read at T=2026-06-03 with the reader clock at 2026-06-04 and at
	//   2027-06-04 -> the same stale verdict and age (age is measured at T)
	//   ListObjects where status = open -> the stale object excluded;
	//   with IncludeStale -> included; count metric likewise.
}

// U11 Each D9 refusal returns ErrCannotExpress with its reason.
func TestA1_U11_EveryD9RefusalIsCannotExpressWithReason(t *testing.T) {
	m1Pending(t, "ENG-2329 (M1-T10)", "no D9 checks: sum/avg on any number is accepted today")
	kinds, rels := m1Registries(t, `[{"kind":"line","table":true,"predicates":{
		"qty":{"type":"number","aggregation":"non_additive"},
		"ratio":{"type":"number","aggregation":"non_additive","quantity":{"kind":"ratio"}},
		"stock":{"type":"number","temporal":"balance","aggregation":{"semi_additive":["warehouse"]}},
		"warehouse":{"type":"text"},"period":{"type":"text"},
		"temp":{"type":"number","temporal":"series"}}}]`)
	for name, q := range map[string]domain.ObjectsQuery{
		"sum on non_additive":            {Kind: "line", Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "qty"}}},
		"avg of a ratio":                 {Kind: "line", Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricAvg, Property: "ratio"}}},
		"semi_additive dropping its dim": {Kind: "line", GroupBy: []string{"period"}, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "stock"}}},
		"filter on series":               {Kind: "line", Where: []domain.ObjectCondition{{Property: "temp", Op: domain.ObjectOpIsNull}}},
		"sort on series":                 {Kind: "line", OrderBy: []domain.ObjectOrder{{Property: "temp"}}},
		"group on series":                {Kind: "line", GroupBy: []string{"temp"}, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricCount}}},
	} {
		_, err := validate(q, kinds, rels)
		m1WantCannotExpress(t, name, err)
	}
	// Cross-quantity / cross-currency refusals are pinned in U5.
}

// U14 An unbounded as-of ListObjects is refused with ErrCannotExpress and its
// reason; a bounded one (entity set, link filter, or event-time window) is
// accepted; page tokens bind as_of (D6) [F2, F25].
func TestA1_U14_AsOfListsMustBeBounded(t *testing.T) {
	m1Pending(t, "ENG-2328 (M1-T9)", "ObjectsQuery has no AsOf (time, view, event_window) and no bound check")
	m1RequireField(t, domain.ObjectsQuery{}, "AsOf")
	// Intended (validate() is pure, no database):
	//   {Kind: order, AsOf: {T, view observed}}                             -> ErrCannotExpress
	//        reason names the missing bound ("entity set, link filter or event window")
	//   {Kind: order, AsOf: {T, observed}, Where: entity_id in [100 ids]}  -> accepted
	//   {Kind: order, AsOf: {T, reconstructed}, Links: [placed_by -> customer C-1]} -> accepted
	//   {Kind: order, AsOf: {T, observed, EventWindow: [1 May, 2 May)}}    -> accepted
	//   page token minted under AsOf T1 replayed with AsOf T2 (or other view) -> refused
	//        (token.go binds the request; AsOf joins the bound parameters)
	//   every as-of result states its view and bound (ObjectsResult.AsOf echo).
}
