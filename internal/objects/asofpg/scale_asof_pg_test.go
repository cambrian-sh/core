package asofpg_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
)

// The ADR-0161 S1 / S2 / S4 scale harness (M1-T9): the REAL reader timed over
// typed rows seeded by SQL (a benchmark of reads: the write path is not under
// test, and 10^8 rows through the stores would take days). Opt-in:
//
//	CAMBRIAN_ASOF_SCALE=<objects>      run at that many objects (ADR: 1000000)
//	CAMBRIAN_ASOF_RUN_DIR=<dir>        where summary.json goes (default: a temp dir)
//
// Workload (ADR-0161 S1/S2/S4): <objects> objects × 20 number properties ×
// 10 observations; 100 customers, every object linked to one (customer C-0 is
// "gold", so the link filter returns objects/100); event times one minute
// apart per object (a one-day window holds 1,440 objects); one object with a
// 10k-point series; 100k (entity, T) pairs for the batched read. Thresholds
// are stated in the ticket log before a run; every run is recorded in HQ
// (record_benchmark_run) with its run id.
func TestPgScale_A1_S1S2S4_AsOfReads(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("CAMBRIAN_ASOF_SCALE"))
	if n <= 0 {
		t.Skip("opt-in scale harness: set CAMBRIAN_ASOF_SCALE=<objects> (ADR-0161 S1/S2/S4)")
	}
	pool, ctx := pgPool(t)
	ns := "bs-scale"
	clean := func() {
		bg := context.Background()
		for _, q := range []string{`DELETE FROM links WHERE namespace_id = $1`, `DELETE FROM observations WHERE namespace_id = $1`,
			`DELETE FROM evidence WHERE namespace_id = $1`} {
			if _, err := pool.Exec(bg, q, ns); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	}
	clean()
	if os.Getenv("CAMBRIAN_ASOF_KEEP") == "" { // KEEP: leave the seeded rows for EXPLAIN
		t.Cleanup(clean)
	}
	preds := map[string]domain.ValueSpec{}
	for p := 0; p < 20; p++ {
		preds[fmt.Sprintf("p%02d", p)] = domain.ValueSpec{Type: "number"}
	}
	add := domain.Aggregation{Class: domain.AggregationAdditive}
	preds["temp"] = domain.ValueSpec{Type: "number", Temporal: domain.TemporalSeries, Aggregation: &add}
	o, err := ontology.Load(ctx, pool, domain.OntologyDoc{
		Kinds: []domain.KindSpec{{Kind: "bsorder", Table: true, Predicates: preds},
			{Kind: "bscust", Table: true, Predicates: map[string]domain.ValueSpec{"segment": {Type: "text"}}}},
		Relations: []domain.RelationSpec{{Name: "bs_rel", Family: domain.LinkFamilyRelation, FromKind: "bsorder", ToKind: "bscust"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := objects.NewReader(pool, o, o)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seedStart := time.Now()
	for _, q := range []string{
		`INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		 SELECT ('00000000-0000-4000-8000-' || lpad(k::text, 12, '0'))::uuid, $1, 'erp', 'bs-ev-' || k, 'sha256:test', '{public}', '{}', $2 FROM generate_series(0, 3) k`,
		// objects × 20 properties × 10 observations
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_number, occurred_at, evidence_id,
		   base_ref, learned_at, created_at, clocks_backfill_pending)
		 SELECT $1, 'bsorder/O-' || i, 'p' || lpad(p::text, 2, '0'), 'number', (i * 7 + p * 3 + k) % 1000,
		   $2::timestamptz + make_interval(mins => i) + make_interval(hours => k), ('00000000-0000-4000-8000-' || lpad((k % 4)::text, 12, '0'))::uuid, '', $2, $2::timestamptz + make_interval(mins => k), false
		 FROM generate_series(0, $3 - 1) i, generate_series(0, 19) p, generate_series(0, 9) k`,
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_text, occurred_at, evidence_id,
		   base_ref, learned_at, created_at, clocks_backfill_pending)
		 SELECT $1, 'bscust/C-' || j, 'segment', 'text', CASE WHEN j = 0 THEN 'gold' ELSE 'std' END, $2, '00000000-0000-4000-8000-000000000000'::uuid, '', $2, $2, false
		 FROM generate_series(0, 99) j`,
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_number, occurred_at, evidence_id,
		   base_ref, learned_at, created_at, clocks_backfill_pending)
		 SELECT $1, 'bsorder/BIG', 'temp', 'number', 20 + (k % 50) / 10.0, $2::timestamptz + make_interval(secs => k * 60), ('00000000-0000-4000-8000-' || lpad((k % 4)::text, 12, '0'))::uuid, '', $2, $2, false
		 FROM generate_series(0, 9999) k`,
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_number, occurred_at, evidence_id,
		   base_ref, learned_at, created_at, clocks_backfill_pending)
		 SELECT $1, 'bsorder/BIG', 'p' || lpad(p::text, 2, '0'), 'number', p, $2, '00000000-0000-4000-8000-000000000000'::uuid, '', $2, $2, false
		 FROM generate_series(0, 19) p`,
		`INSERT INTO links (id, namespace_id, family, from_ref, to_ref, relation, state, mechanism, evidence_id, asserted_by, asserted_at, recorded_at, source_ref)
		 SELECT 'bsl-' || i, $1, 'relation', 'entity:bsorder/O-' || i, 'entity:bscust/C-' || (i % 100), 'bs_rel', 'confirmed', 'record',
		   '00000000-0000-4000-8000-000000000000'::uuid, 'bench', $2, $2, 'bsl-' || i
		 FROM generate_series(0, $3 - 1) i`,
		// Every typed-row writer records the evidence's source on the row
		// (logical_source, migration 0092); the as-of reads group by it. ($2
		// only uses the argument every seed statement is given.)
		`UPDATE observations o SET logical_source = e.source_id FROM evidence e
		 WHERE o.namespace_id = $1 AND e.id = o.evidence_id AND $2::timestamptz IS NOT NULL`,
	} {
		args := []any{ns, base}
		if containsParam3(q) {
			args = append(args, n)
		}
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `ANALYZE observations; ANALYZE links`); err != nil {
		t.Fatal(err)
	}
	seed := time.Since(seedStart)
	reader1 := &domain.TagPredicate{AnyOfClauses: [][]string{{"public"}}}
	at := base.Add(400 * 24 * time.Hour)
	obs := domain.ObjectViewObserved
	rng := rand.New(rand.NewPCG(1, 2))
	const iters = 20
	p95 := func(name string, f func() error) float64 {
		var ds []float64
		for i := 0; i < iters; i++ {
			start := time.Now()
			if err := f(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			ds = append(ds, float64(time.Since(start).Microseconds())/1000)
		}
		sort.Float64s(ds)
		return ds[(len(ds)*95+99)/100-1]
	}
	m := map[string]float64{"objects": float64(n), "seed_s": seed.Seconds()}
	m["s1_entities_p95_ms"] = p95("S1 entity set", func() error {
		ids := make([]string, 100)
		for i := range ids {
			ids[i] = fmt.Sprintf("bsorder/O-%d", rng.IntN(n))
		}
		_, err := reader.List(ctx, reader1, domain.ObjectsQuery{Namespace: ns, Kind: "bsorder", PageSize: 200,
			AsOf: &domain.ObjectAsOf{At: at, View: obs, Entities: ids}})
		return err
	})
	var linkRows int
	m["s1_link_p95_ms"] = p95("S1 link filter", func() error {
		res, err := reader.List(ctx, reader1, domain.ObjectsQuery{Namespace: ns, Kind: "bsorder", PageSize: 200, AsOf: &domain.ObjectAsOf{At: at, View: obs},
			Links: []domain.ObjectLinkFilter{{Path: []string{"bs_rel"}, Where: domain.ObjectCondition{Property: "segment", Op: domain.ObjectOpEq,
				Values: []domain.StatementValue{{Type: "text", Text: "gold"}}}}}})
		linkRows = len(res.Rows)
		return err
	})
	m["s1_window_p95_ms"] = p95("S1 event window", func() error {
		_, err := reader.List(ctx, reader1, domain.ObjectsQuery{Namespace: ns, Kind: "bsorder", PageSize: 200,
			AsOf: &domain.ObjectAsOf{At: at, View: obs, EventWindow: &domain.ObjectTimeWindow{From: base, To: base.Add(24 * time.Hour)}}})
		return err
	})
	m["s2_point_p95_ms"] = p95("S2 point read", func() error {
		_, err := reader.GetAsOf(ctx, reader1, ns, "bsorder/BIG", domain.ObjectAsOf{At: at, View: obs})
		return err
	})
	m["s2_summary_last1000_p95_ms"] = p95("S2 summary", func() error {
		_, err := reader.Series(ctx, reader1, domain.ObjectSeriesRequest{Namespace: ns, EntityID: "bsorder/BIG", Property: "temp",
			AsOf: &domain.ObjectAsOf{At: at, View: obs}, Window: domain.ObjectSeriesWindow{LastN: 1000}, OmitPoints: true})
		return err
	})
	// S4: 100k pairs, in requests of the size limit, paged.
	pairs := make([]domain.ObjectAsOfPair, 100000)
	for i := range pairs {
		pairs[i] = domain.ObjectAsOfPair{EntityID: fmt.Sprintf("bsorder/O-%d", rng.IntN(n)), At: base.Add(time.Duration(rng.IntN(48)) * time.Hour)}
	}
	runtime.GC()
	var peak uint64
	sample := func() {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapInuse > peak {
			peak = ms.HeapInuse
		}
	}
	start := time.Now()
	items := 0
	for off := 0; off < len(pairs); off += domain.ObjectsBatchMaxPairs {
		req := domain.ObjectsBatchRequest{Namespace: ns, View: obs, Pairs: pairs[off:min(off+domain.ObjectsBatchMaxPairs, len(pairs))],
			PageSize: domain.ObjectsBatchMaxPageSize}
		for {
			res, err := reader.Batch(ctx, reader1, req)
			if err != nil {
				t.Fatalf("S4: %v", err)
			}
			items += len(res.Items)
			sample()
			if res.NextPageToken == "" {
				break
			}
			req.PageToken = res.NextPageToken
		}
	}
	s4 := time.Since(start)
	m["s4_pairs_per_s"] = float64(items) / s4.Seconds()
	m["s4_wall_s"] = s4.Seconds()
	m["s4_peak_heap_mb"] = float64(peak) / (1 << 20)
	m["s1_link_rows"] = float64(linkRows)
	dir := os.Getenv("CAMBRIAN_ASOF_RUN_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.MarshalIndent(m, "", "  ") // a map of numbers always marshals
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("ADR-0161 S1/S2/S4 at %d objects: %s (summary in %s)", n, raw, dir)
}

func containsParam3(q string) bool { return strings.Contains(q, "$3") }
