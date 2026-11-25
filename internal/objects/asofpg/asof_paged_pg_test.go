package asofpg_test

import (
	"context"
	"errors"
	"math/big"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
)

// Paged as-of reads (ADR-0161 D6 amendment, ENG-2877) over the REAL reader:
// a balance (an invoice's open amount, semi_additive across partners) read as
// of a period end over more objects than one as-of list may resolve
// (ObjectsAsOfMaxResolved) and more partners than one group answer holds
// (ObjectsMaxGroups). The unpaged read is refused as too broad; the paged
// read with group totals adds up to the exact open amount; a paged list
// returns every invoice once, in order. Typed rows are seeded by SQL (the
// write path is not under test).
//
//	CAMBRIAN_ASOF_PAGED_N=<invoices>   default 12000 (partners = invoices / 10)
func TestPg_AsOfPaged_BalanceOverMoreObjectsThanOneRead(t *testing.T) {
	n := 12000
	if v, _ := strconv.Atoi(os.Getenv("CAMBRIAN_ASOF_PAGED_N")); v > 0 {
		n = v
	}
	partners := n / 10
	if n <= domain.ObjectsAsOfMaxResolved || partners <= domain.ObjectsMaxGroups {
		t.Fatalf("the test needs more than %d invoices and %d partners", domain.ObjectsAsOfMaxResolved, domain.ObjectsMaxGroups)
	}
	pool, ctx := pgPoolIn(t, "objects_asof_paged_pg_test", readWorkers)
	ns := "paged-bal"
	clean := func() {
		bg := context.Background()
		for _, q := range []string{`DELETE FROM observations WHERE namespace_id = $1`, `DELETE FROM evidence WHERE namespace_id = $1`} {
			if _, err := pool.Exec(bg, q, ns); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	o, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "pginv", Table: true,
		Predicates: map[string]domain.ValueSpec{
			"residual": {Type: domain.ValueTypeDecimal, Temporal: domain.TemporalBalance,
				Aggregation: &domain.Aggregation{Class: domain.AggregationSemiAdditive, Dimensions: []string{"partner"}}},
			"partner":      {Type: "text"},
			"invoice_date": {Type: "date"},
		}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := objects.NewReader(pool, o, o)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	// Invoice i is dated base + i minutes for an amount of (i % 500) + 0.25.
	// Every third invoice is paid (residual 0) 3 days later; the period end
	// falls inside those payments, so payments dated after it do not count.
	for _, q := range []string{
		`INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		 SELECT ('00000000-0000-4000-8000-0000000000a' || k)::uuid, $1, 'erp', 'pg-ev-' || k, 'sha256:test', '{public}', '{}', $2 FROM generate_series(0, 1) k`,
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_text, occurred_at, evidence_id, base_ref, learned_at, created_at, clocks_backfill_pending, logical_source)
		 SELECT $1, 'pginv/I-' || lpad(i::text, 7, '0'), 'partner', 'text', 'P-' || (i % $3::int), $2::timestamptz + make_interval(mins => i),
		   '00000000-0000-4000-8000-0000000000a0'::uuid, '', $2, $2, false, 'erp' FROM generate_series(0, $4::int - 1) i WHERE $3::int > 0`,
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_date, occurred_at, evidence_id, base_ref, learned_at, created_at, clocks_backfill_pending, logical_source)
		 SELECT $1, 'pginv/I-' || lpad(i::text, 7, '0'), 'invoice_date', 'date', $2::timestamptz + make_interval(mins => i), $2::timestamptz + make_interval(mins => i),
		   '00000000-0000-4000-8000-0000000000a0'::uuid, '', $2, $2, false, 'erp' FROM generate_series(0, $4::int - 1) i WHERE $3::int > 0`,
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_decimal, occurred_at, evidence_id, base_ref, learned_at, created_at, clocks_backfill_pending, logical_source)
		 SELECT $1, 'pginv/I-' || lpad(i::text, 7, '0'), 'residual', 'decimal', (i % 500) + 0.25, $2::timestamptz + make_interval(mins => i),
		   '00000000-0000-4000-8000-0000000000a0'::uuid, '', $2, $2, false, 'erp' FROM generate_series(0, $4::int - 1) i WHERE $3::int > 0`,
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_decimal, occurred_at, evidence_id, base_ref, learned_at, created_at, clocks_backfill_pending, logical_source)
		 SELECT $1, 'pginv/I-' || lpad(i::text, 7, '0'), 'residual', 'decimal', 0, $2::timestamptz + make_interval(mins => i) + make_interval(days => 3),
		   '00000000-0000-4000-8000-0000000000a1'::uuid, '', $2, $2, false, 'erp' FROM generate_series(0, $4::int - 1) i WHERE $3::int > 0 AND i % 3 = 0`,
	} {
		args := []any{ns, base}
		if containsParam3(q) {
			args = append(args, partners, n)
		}
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `ANALYZE observations`); err != nil {
		t.Fatal(err)
	}
	scope := &domain.TagPredicate{AnyOfClauses: [][]string{{"public"}}}
	// The period end: 95% of the way through the invoices' dates.
	end := base.Add(time.Duration(n-n/20) * time.Minute)
	want, open := new(big.Rat), 0
	for i := 0; i < n; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		if !at.Before(end) {
			continue
		}
		open++
		if i%3 == 0 && at.Add(3*24*time.Hour).Before(end) {
			continue // paid before the period end
		}
		want.Add(want, new(big.Rat).SetFrac64(int64(i%500)*4+1, 4))
	}
	asOf := func(paged bool) *domain.ObjectAsOf {
		return &domain.ObjectAsOf{At: time.Now().UTC(), View: domain.ObjectViewReconstructed,
			EventWindow: &domain.ObjectTimeWindow{From: time.Unix(0, 0).UTC(), To: end}, Paged: paged}
	}
	sum := []domain.ObjectMetric{{Fn: domain.ObjectMetricSum, Property: "residual"}, {Fn: domain.ObjectMetricCount}}

	// Unpaged: refused as too broad, never truncated.
	_, err = reader.List(ctx, scope, domain.ObjectsQuery{Namespace: ns, Kind: "pginv", GroupBy: []string{"partner"}, Metrics: sum, AsOf: asOf(false)})
	if !errors.Is(err, domain.ErrCannotExpress) {
		t.Fatalf("an unpaged as-of group over %d invoices: %v, want refused as too broad", open, err)
	}

	// Paged with group totals: the pages add up to the exact open amount.
	start := time.Now()
	q := domain.ObjectsQuery{Namespace: ns, Kind: "pginv", GroupBy: []string{"partner"}, Metrics: sum, GroupTotals: true, AsOf: asOf(true)}
	got, count, pages := new(big.Rat), 0.0, 0
	for {
		res, err := reader.List(ctx, scope, q)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		if res.Truncated || len(res.Groups) > 1 {
			t.Fatalf("page %d: %d groups (truncated %v), want one bucket of totals", pages, len(res.Groups), res.Truncated)
		}
		for _, g := range res.Groups {
			if v, ok := new(big.Rat).SetString(g.Metrics[0].Decimal); ok {
				got.Add(got, v)
			}
			count += g.Metrics[1].Number
		}
		if res.NextPageToken == "" {
			break
		}
		q.PageToken = res.NextPageToken
	}
	if got.Cmp(want) != 0 || int(count) != open {
		t.Fatalf("paged totals: open amount %s over %v invoices, want %s over %d", got.FloatString(2), count, want.FloatString(2), open)
	}
	if wantPages := (open + domain.ObjectsAsOfMaxResolved - 1) / domain.ObjectsAsOfMaxResolved; pages < wantPages {
		t.Fatalf("%d pages for %d invoices", pages, open)
	}
	t.Logf("paged totals: %d invoices, %d partners, %d pages, %s open, %s", open, partners, pages, got.FloatString(2), time.Since(start))

	// A paged list returns every invoice once, in the window's order.
	start = time.Now()
	lq := domain.ObjectsQuery{Namespace: ns, Kind: "pginv", Fields: []string{"invoice_date"}, PageSize: domain.ObjectsMaxPageSize, AsOf: asOf(true)}
	seen, last, lpages := map[string]bool{}, "", 0
	for {
		res, err := reader.List(ctx, scope, lq)
		if err != nil {
			t.Fatalf("list page %d: %v", lpages, err)
		}
		lpages++
		for _, r := range res.Rows {
			if seen[r.EntityID] || r.EntityID <= last {
				t.Fatalf("list page %d: %s twice or out of order (after %s)", lpages, r.EntityID, last)
			}
			seen[r.EntityID], last = true, r.EntityID
		}
		if res.NextPageToken == "" {
			break
		}
		lq.PageToken = res.NextPageToken
	}
	if len(seen) != open {
		t.Fatalf("the paged list returned %d invoices, want %d", len(seen), open)
	}
	t.Logf("paged list: %d invoices in %d pages, %s", len(seen), lpages, time.Since(start))

	// A condition still applies per page: only the open ones.
	cq := domain.ObjectsQuery{Namespace: ns, Kind: "pginv", GroupBy: []string{"partner"}, GroupTotals: true, AsOf: asOf(true),
		Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricCount}},
		Where:   []domain.ObjectCondition{{Property: "residual", Op: domain.ObjectOpGt, Values: []domain.StatementValue{{Type: domain.ValueTypeDecimal, Decimal: "0"}}}}}
	var openCount float64
	for {
		res, err := reader.List(ctx, scope, cq)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range res.Groups {
			openCount += g.Metrics[0].Number
		}
		if res.NextPageToken == "" {
			break
		}
		cq.PageToken = res.NextPageToken
	}
	paidBefore := 0
	for i := 0; i < n; i += 3 {
		at := base.Add(time.Duration(i) * time.Minute)
		if at.Before(end) && at.Add(3*24*time.Hour).Before(end) {
			paidBefore++
		}
	}
	if int(openCount) != open-paidBefore {
		t.Fatalf("open invoices counted %v, want %d", openCount, open-paidBefore)
	}
}
