package asofpg_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
)

// The repeatable object-read benchmark (ENG-2691; investigation 2026-11-22
// lakehouse stack, sections 10, 13 experiment A and 14). Beside the ADR-0161
// S1/S2/S4 harness (scale_asof_pg_test.go), and like it a test file: no
// benchmark logic ships in core (decisions/no-benchmark-in-oss.md). Opt-in:
//
//	CAMBRIAN_ASOF_READBENCH=<objects>    run at that many objects (smoke: 200)
//	CAMBRIAN_ASOF_READBENCH_REPS=<n>     timed repetitions per question (default 30)
//	CAMBRIAN_ASOF_READBENCH_SEED=<n>     the history's random seed (default 1)
//	CAMBRIAN_ASOF_READBENCH_CHANGES=<n>  changes per (object, property, source) (default 8)
//	CAMBRIAN_ASOF_READBENCH_YEARS=<n>    years of history (default 3)
//	CAMBRIAN_ASOF_RUN_DIR=<dir>          where the run directory goes (default: a temp dir)
//	CAMBRIAN_ASOF_KEEP=1                 leave the seeded rows (for EXPLAIN by hand)
//
// History, seeded by SQL (the write path is not under test): <objects> items ×
// 12 properties × 3 sources × <changes> changes spread over <years> years, with
//   - receipt lag (minutes to days), and 5% backdated corrections: learned 120–400
//     days after the event, recorded by the source when learned;
//   - the source "erp" stating its own recording time (the known view's clock);
//   - 3% mapping repairs: the mapping-revision-1 row superseded by a revision-2 row
//     (typed_row_retirements + the retirement log), as the repair writes them;
//   - 2% source deletions: retired 'source_deleted' by a tombstone delivery;
//   - row classifications: 10% of rows carry cls:restricted, and every "wms" row
//     comes from cls:ops evidence;
//   - customers (one per 50 items, C-0 gold) linked to items; one item with a
//     series of <objects>×10 points (at least 2,000);
//   - one evidence row per delivery (an item record change per source, a customer
//     record, a series point) and one entity handle per object, minted with its
//     first row's evidence and row classification, as ingest writes them (ENG-2716).
//
// The current point reads (q01, q02) report no rows removed by the access check:
// their only candidate read is the unfenced alternatives read, filtered in Go.
// The run manifest's notes say so, and summary.json omits the figure for them.
//
// Questions (readBenchQuestions): current and as-of point reads, as-of lists,
// batched reads and series, in each view (observed, reconstructed, known with its
// options), near and far history, one property vs whole objects vs many objects,
// an unrestricted reader vs a restricted one. Each reports p50/p95/p99 over the
// repetitions, the candidate rows handed to the winner choice (the reader's own
// read samples, domain.ObjectReadRecorder, ENG-2693) and the rows the access check
// removed (the same question's candidates as an unrestricted reader, minus its
// own). The three slowest questions by p95 get their statements' plans
// (EXPLAIN ANALYZE, BUFFERS, JSON) in plans/.
//
// Output: <run dir>/run_manifest.json, summary.json (flat metrics:
// <question>_p50_ms/_p95_ms/_p99_ms, seed_s, observations, db_bytes_per_observation)
// and results.jsonl (one row per question). Record every run in HQ under the
// benchmark asof-read-latency-by-shape (record_benchmark_run).
func TestPgScale_ReadBench_AsOfReadLatencyByShape(t *testing.T) {
	n := envInt("CAMBRIAN_ASOF_READBENCH", 0)
	if n <= 0 {
		t.Skip("opt-in read benchmark: set CAMBRIAN_ASOF_READBENCH=<objects> (ENG-2691)")
	}
	p := readBenchParams{Objects: n, Reps: envInt("CAMBRIAN_ASOF_READBENCH_REPS", 30), Seed: envInt("CAMBRIAN_ASOF_READBENCH_SEED", 1),
		Changes: envInt("CAMBRIAN_ASOF_READBENCH_CHANGES", 8), Years: envInt("CAMBRIAN_ASOF_READBENCH_YEARS", 3)}
	p.Customers = max(1, n/50)
	p.SeriesPoints = max(2000, n*10)
	p.Start = time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
	p.End = p.Start.AddDate(p.Years, 0, 0)

	pool, ctx := pgPoolIn(t, "objects_readbench_pg_test", 4)
	const ns = "rb-bench"
	clean := func() {
		bg := context.Background()
		for _, q := range []string{`DELETE FROM links WHERE namespace_id = $1`, `DELETE FROM observations WHERE namespace_id = $1`,
			`DELETE FROM typed_row_retirement_log WHERE namespace_id = $1`, `DELETE FROM typed_row_retirements WHERE namespace_id = $1`,
			`DELETE FROM entities WHERE namespace_id = $1`, `DELETE FROM evidence WHERE namespace_id = $1`,
			`DELETE FROM objects_rbitem WHERE namespace_id = $1`, `DELETE FROM objects_rbcust WHERE namespace_id = $1`} {
			if _, err := pool.Exec(bg, q, ns); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	}
	clean()
	if os.Getenv("CAMBRIAN_ASOF_KEEP") == "" {
		t.Cleanup(clean)
	}

	seedStart := time.Now()
	dbBefore := dbSize(t, ctx, pool)
	readBenchSeed(t, ctx, pool, ns, p)
	// The ontology loads AFTER the rows exist, so its first build fills the
	// object tables from history (the current reads read them).
	o, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: readBenchKinds(), Relations: []domain.RelationSpec{
		{Name: "rb_rel", Family: domain.LinkFamilyRelation, FromKind: "rbitem", ToKind: "rbcust"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The tables may exist from an earlier run (the scratch schema persists),
	// in which case Load does not rebuild them: rebuild from this history.
	for _, tbl := range objects.PlanTables([]*domain.OntologySnapshot{o.Current(ns)}) {
		if _, err := objects.Rebuild(ctx, pool, o, tbl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `ANALYZE observations; ANALYZE links; ANALYZE typed_row_retirements; ANALYZE typed_row_retirement_log; ANALYZE evidence; ANALYZE entities`); err != nil {
		t.Fatal(err)
	}
	seed := time.Since(seedStart)
	var obsRows int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM observations WHERE namespace_id = $1`, ns).Scan(&obsRows); err != nil {
		t.Fatal(err)
	}
	dbGrowth := dbSize(t, ctx, pool) - dbBefore

	// The reader runs on a pool whose statements are captured on demand (for
	// the plans), and records its metrics into a manual reader.
	tr := &stmtCapture{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tr
	cfg.MaxConns = 4
	rpool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rpool.Close)
	mr := &candidateCounter{}
	reader := objects.NewReader(rpool, o, o, objects.WithReadRecorder(mr))

	qs, reseed := readBenchQuestions(ns, p)
	var results []readBenchResult
	for _, q := range qs {
		res := readBenchResult{ID: q.ID, Shape: q.Shape, View: q.View, Reader: q.Reader, History: q.History, Breadth: q.Breadth,
			RemovedNA: q.RemovedNA}
		reseed(1 << 20) // warm-up on its own targets, untimed
		if _, err := q.Run(ctx, reader, q.Scope); err != nil {
			t.Fatalf("%s: %v", q.ID, err)
		}
		// Rep i reads the targets of seed i. Rows removed by the access check:
		// on the first removedReps reps the same targets are read again,
		// untimed, as the unrestricted reader; removed = its candidates minus
		// the question reader's, averaged over those reps.
		const removedReps = 5
		var own, full, ownTwin int64
		mr.resetFamilies()
		ds := make([]float64, 0, p.Reps)
		for i := 0; i < p.Reps; i++ {
			last := i == p.Reps-1
			if last {
				tr.start()
			}
			reseed(uint64(i))
			before := mr.total.Load()
			start := time.Now()
			rows, err := q.Run(ctx, reader, q.Scope)
			ds = append(ds, float64(time.Since(start).Microseconds())/1000)
			if last {
				res.Statements = tr.stop()
				res.Rows = rows
			}
			if err != nil {
				t.Fatalf("%s: %v", q.ID, err)
			}
			got := mr.total.Load() - before
			own += got
			if i < removedReps {
				fam := mr.pauseFamilies()
				reseed(uint64(i))
				before = mr.total.Load()
				if _, err := q.Run(ctx, reader, domain.ScopeMaintenance); err != nil {
					t.Fatalf("%s (unrestricted): %v", q.ID, err)
				}
				full += mr.total.Load() - before
				ownTwin += got
				mr.resumeFamilies(fam)
			}
		}
		twins := int64(min(removedReps, p.Reps))
		res.FamilyMS = mr.familyMS(p.Reps)
		res.Candidates, res.RemovedByAccess = own/int64(p.Reps), max(0, (full-ownTwin)/twins)
		if q.RemovedNA != "" {
			res.RemovedByAccess = 0
		}
		res.P50, res.P95, res.P99 = pct(ds, 50), pct(ds, 95), pct(ds, 99)
		results = append(results, res)
	}

	dir := os.Getenv("CAMBRIAN_ASOF_RUN_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	if err := os.MkdirAll(filepath.Join(dir, "plans"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Plans of the three slowest questions by p95.
	slow := append([]readBenchResult(nil), results...)
	sort.Slice(slow, func(i, j int) bool { return slow[i].P95 > slow[j].P95 })
	for _, r := range slow[:min(3, len(slow))] {
		plans := explainAll(t, ctx, pool, r.Statements)
		raw, _ := json.MarshalIndent(plans, "", "  ") // plain data always marshals
		if err := os.WriteFile(filepath.Join(dir, "plans", r.ID+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	summary := map[string]float64{"objects": float64(n), "reps": float64(p.Reps), "seed_s": seed.Seconds(),
		"observations": float64(obsRows), "db_growth_mb": float64(dbGrowth) / (1 << 20)}
	if obsRows > 0 {
		summary["db_bytes_per_observation"] = float64(dbGrowth) / float64(obsRows)
	}
	var lines []string
	for _, r := range results {
		summary[r.ID+"_p50_ms"], summary[r.ID+"_p95_ms"], summary[r.ID+"_p99_ms"] = r.P50, r.P95, r.P99
		summary[r.ID+"_candidates"] = float64(r.Candidates)
		if r.RemovedNA == "" {
			summary[r.ID+"_removed_by_access"] = float64(r.RemovedByAccess)
		}
		r.Statements = nil
		b, _ := json.Marshal(r) // plain data always marshals
		lines = append(lines, string(b))
	}
	manifest := map[string]any{"benchmark": "asof-read-latency-by-shape", "harness": "cambrian-core internal/objects/asofpg TestPgScale_ReadBench_AsOfReadLatencyByShape",
		"started_at": seedStart.UTC().Format(time.RFC3339), "params": p, "questions": len(results), "ticket": "ENG-2691",
		"seed_shape": "evidence-per-delivery+entity-handles", "notes": readBenchNotes(results)}
	for name, v := range map[string]any{"summary.json": summary, "run_manifest.json": manifest} {
		raw, _ := json.MarshalIndent(v, "", "  ") // plain data always marshals
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "results.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		removed := strconv.FormatInt(r.RemovedByAccess, 10)
		if r.RemovedNA != "" {
			removed = "n/a"
		}
		t.Logf("%-28s p50 %8.2f  p95 %8.2f  p99 %8.2f ms  candidates %7d  removed %6s  rows %d", r.ID, r.P50, r.P95, r.P99, r.Candidates, removed, r.Rows)
	}
	t.Logf("read benchmark at %d objects, %d observations, seed %.1fs, %.0f bytes/observation; run dir %s",
		n, obsRows, seed.Seconds(), summary["db_bytes_per_observation"], dir)
}

// readBenchNotes are the run notes the manifest carries: the seed's shape
// and every question whose rows-removed-by-access figure does not apply.
func readBenchNotes(results []readBenchResult) []string {
	notes := []string{"seed: one evidence row per delivery (item record change per source, customer record, series point) " +
		"and one entity handle per object, minted with its first row's evidence and row classification (ENG-2716); " +
		"runs before this shape cited three evidence rows and had no handles"}
	for _, r := range results {
		if r.RemovedNA != "" {
			notes = append(notes, r.ID+": removed_by_access not applicable: "+r.RemovedNA)
		}
	}
	return notes
}

type readBenchParams struct {
	Objects, Customers, SeriesPoints, Reps, Seed, Changes, Years int
	Start, End                                                   time.Time
}

type readBenchResult struct {
	ID, Shape, View, Reader, History, Breadth string
	P50, P95, P99                             float64
	Candidates, RemovedByAccess               int64
	// RemovedNA, when set, says why RemovedByAccess does not apply to the
	// question (it is then not reported).
	RemovedNA string `json:",omitempty"`
	Rows      int
	// FamilyMS is the mean time per rep spent in each history statement
	// family (observations, items, mints, links, confirmations, erased).
	FamilyMS   map[string]float64
	Statements []capturedStmt `json:"-"`
}

// readBenchQuestion is one representative question.
type readBenchQuestion struct {
	ID, Shape, View, Reader, History, Breadth string
	Scope                                     *domain.TagPredicate
	// RemovedNA, when set, says why rows removed by the access check are not
	// measurable for this question.
	RemovedNA string
	// Run answers the question as scope and returns the rows/items it got.
	Run func(ctx context.Context, r *objects.Reader, scope *domain.TagPredicate) (int, error)
}

// readBenchRestricted reads every source but none of the cls:restricted rows
// and none of the wms (cls:ops) evidence.
var readBenchRestricted = &domain.TagPredicate{AnyOfClauses: [][]string{{"r:all"}}, ForbiddenTags: []string{"cls:restricted", "cls:ops"}}

// readBenchQuestions returns the questions and reseed, which makes the next
// run of any question read the targets of seed i (same objects, same times).
func readBenchQuestions(ns string, p readBenchParams) ([]readBenchQuestion, func(i uint64)) {
	rng := rand.New(rand.NewPCG(uint64(p.Seed), 7))
	reseed := func(i uint64) { rng = rand.New(rand.NewPCG(uint64(p.Seed), i)) }
	item := func() string { return fmt.Sprintf("rbitem/I-%d", rng.IntN(p.Objects)) }
	near, far := p.End.Add(-30*24*time.Hour), p.Start.Add(180*24*time.Hour)
	all := domain.ScopeMaintenance
	point := func(view, unrec string, at time.Time) func(context.Context, *objects.Reader, *domain.TagPredicate) (int, error) {
		return func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			_, err := r.GetAsOf(ctx, s, ns, item(), domain.ObjectAsOf{At: at, View: view, Unrecorded: unrec})
			if err == domain.ErrObjectNotFound {
				return 0, nil
			}
			return 1, err
		}
	}
	ids := func(k int) []string {
		out := make([]string, k)
		for i := range out {
			out[i] = item()
		}
		return out
	}
	entityList := func(view, unrec string, at time.Time, k int, fields []string) func(context.Context, *objects.Reader, *domain.TagPredicate) (int, error) {
		return func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			res, err := r.List(ctx, s, domain.ObjectsQuery{Namespace: ns, Kind: "rbitem", PageSize: 200, Fields: fields,
				AsOf: &domain.ObjectAsOf{At: at, View: view, Unrecorded: unrec, Entities: dedupe(ids(k))}})
			return len(res.Rows), err
		}
	}
	batch := func(view, unrec string, at time.Time, k int) func(context.Context, *objects.Reader, *domain.TagPredicate) (int, error) {
		return func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			pairs := make([]domain.ObjectAsOfPair, k)
			for i := range pairs {
				pairs[i] = domain.ObjectAsOfPair{EntityID: item(), At: at.Add(-time.Duration(rng.IntN(90*24)) * time.Hour)}
			}
			res, err := r.Batch(ctx, s, domain.ObjectsBatchRequest{Namespace: ns, View: view, Unrecorded: unrec, Pairs: pairs,
				PageSize: min(k, domain.ObjectsBatchMaxPageSize)})
			return len(res.Items), err
		}
	}
	series := func(asOf *domain.ObjectAsOf, last int) func(context.Context, *objects.Reader, *domain.TagPredicate) (int, error) {
		return func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			res, err := r.Series(ctx, s, domain.ObjectSeriesRequest{Namespace: ns, EntityID: "rbitem/BIG", Property: "temp",
				AsOf: asOf, Window: domain.ObjectSeriesWindow{LastN: last}})
			return len(res.Series.Points), err
		}
	}
	obs, rec, known := domain.ObjectViewObserved, domain.ObjectViewReconstructed, domain.ObjectViewKnown
	est, adm := domain.ObjectUnrecordedEstimate, domain.ObjectUnrecordedAdmit
	q := func(id, shape, view, reader, hist, breadth string, s *domain.TagPredicate, run func(context.Context, *objects.Reader, *domain.TagPredicate) (int, error)) readBenchQuestion {
		return readBenchQuestion{ID: id, Shape: shape, View: view, Reader: reader, History: hist, Breadth: breadth, Scope: s, Run: run}
	}
	// A current point read hands Current only the unfenced alternatives read
	// and filters in Go afterwards, so no candidate is removed in SQL.
	currentNA := func(rq readBenchQuestion) readBenchQuestion {
		rq.RemovedNA = "the current point read's only candidate read is the unfenced alternatives read, filtered later in Go"
		return rq
	}
	return []readBenchQuestion{
		currentNA(q("q01_point_current", "point", "current", "all", "now", "object", all, func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			_, err := r.Get(ctx, s, ns, item())
			return 1, err
		})),
		currentNA(q("q02_point_current_restricted", "point", "current", "restricted", "now", "object", readBenchRestricted, func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			_, err := r.Get(ctx, s, ns, item())
			if err == domain.ErrObjectNotFound {
				return 0, nil
			}
			return 1, err
		})),
		q("q03_list_current_filter", "list", "current", "all", "now", "many", all, func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			res, err := r.List(ctx, s, domain.ObjectsQuery{Namespace: ns, Kind: "rbitem", PageSize: 50,
				Where: []domain.ObjectCondition{{Property: "status", Op: domain.ObjectOpEq, Values: []domain.StatementValue{{Type: "text", Text: "open"}}}}})
			return len(res.Rows), err
		}),
		q("q04_point_observed_near", "point", obs, "all", "near", "object", all, point(obs, "", near)),
		q("q05_point_observed_far", "point", obs, "all", "far", "object", all, point(obs, "", far)),
		q("q06_point_observed_near_restricted", "point", obs, "restricted", "near", "object", readBenchRestricted, point(obs, "", near)),
		q("q07_point_reconstructed_near", "point", rec, "all", "near", "object", all, point(rec, "", near)),
		q("q08_point_reconstructed_far", "point", rec, "all", "far", "object", all, point(rec, "", far)),
		q("q09_point_known_near", "point", known, "all", "near", "object", all, point(known, "", near)),
		q("q10_point_known_estimate_far", "point", known+":"+est, "all", "far", "object", all, point(known, est, far)),
		q("q11_point_known_admit_near", "point", known+":"+adm, "all", "near", "object", all, point(known, adm, near)),
		q("q12_point_known_near_restricted", "point", known, "restricted", "near", "object", readBenchRestricted, point(known, "", near)),
		q("q13_list_entities100_observed_near", "list", obs, "all", "near", "many", all, entityList(obs, "", near, 100, nil)),
		q("q14_list_entities100_one_property", "list", obs, "all", "near", "property", all, entityList(obs, "", near, 100, []string{"amount"})),
		q("q15_list_entities100_known_far", "list", known, "all", "far", "many", all, entityList(known, "", far, 100, nil)),
		q("q16_list_entities100_restricted", "list", obs, "restricted", "near", "many", readBenchRestricted, entityList(obs, "", near, 100, nil)),
		q("q17_list_link_filter_observed_near", "list", obs, "all", "near", "many", all, func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			res, err := r.List(ctx, s, domain.ObjectsQuery{Namespace: ns, Kind: "rbitem", PageSize: 200, AsOf: &domain.ObjectAsOf{At: near, View: obs},
				Links: []domain.ObjectLinkFilter{{Path: []string{"rb_rel"}, Where: domain.ObjectCondition{Property: "segment", Op: domain.ObjectOpEq,
					Values: []domain.StatementValue{{Type: "text", Text: "gold"}}}}}})
			return len(res.Rows), err
		}),
		q("q18_list_event_window_reconstructed", "list", rec, "all", "far", "many", all, func(ctx context.Context, r *objects.Reader, s *domain.TagPredicate) (int, error) {
			res, err := r.List(ctx, s, domain.ObjectsQuery{Namespace: ns, Kind: "rbitem", PageSize: 200, AsOf: &domain.ObjectAsOf{At: far, View: rec,
				EventWindow: &domain.ObjectTimeWindow{From: far.Add(-24 * time.Hour), To: far}}})
			return len(res.Rows), err
		}),
		q("q19_batch100_observed_near", "batch", obs, "all", "near", "many", all, batch(obs, "", near, 100)),
		q("q20_batch1000_observed_near", "batch", obs, "all", "near", "many", all, batch(obs, "", near, 1000)),
		q("q21_batch1000_known_estimate_far", "batch", known+":"+est, "all", "far", "many", all, batch(known, est, far, 1000)),
		q("q22_batch1000_reconstructed_restricted", "batch", rec, "restricted", "near", "many", readBenchRestricted, batch(rec, "", near, 1000)),
		q("q23_series_current_last1000", "series", "current", "all", "now", "property", all, series(nil, 1000)),
		q("q24_series_observed_near_last1000", "series", obs, "all", "near", "property", all, series(&domain.ObjectAsOf{At: near, View: obs}, 1000)),
		q("q25_series_known_far_last100", "series", known, "all", "far", "property", all, series(&domain.ObjectAsOf{At: far, View: known}, 100)),
	}, reseed
}

func readBenchKinds() []domain.KindSpec {
	preds := map[string]domain.ValueSpec{"status": {Type: "text"}, "amount": {Type: "number"}, "qty": {Type: "number"}, "due": {Type: "date"}}
	for i := 0; i < 8; i++ {
		preds[fmt.Sprintf("n%02d", i)] = domain.ValueSpec{Type: "number"}
	}
	add := domain.Aggregation{Class: domain.AggregationAdditive}
	preds["temp"] = domain.ValueSpec{Type: "number", Temporal: domain.TemporalSeries, Aggregation: &add}
	return []domain.KindSpec{{Kind: "rbitem", Table: true, Predicates: preds},
		{Kind: "rbcust", Table: true, Predicates: map[string]domain.ValueSpec{"segment": {Type: "text"}}}}
}

// readBenchSeed writes the history by SQL on one connection (setseed makes
// random() repeatable for a seed).
func readBenchSeed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ns string, p readBenchParams) {
	t.Helper()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	span := p.End.Sub(p.Start).Seconds()
	evid := func(k string) string { return "'00000000-0000-4000-8000-" + k + "'::uuid" }
	stmts := []string{
		fmt.Sprintf(`SELECT setseed(%f)`, float64(p.Seed%1000)/1000),
		// Evidence as ingest writes it (ENG-2716): one delivery per item record
		// change per source (erp and crm public, wms cls:ops), received at the
		// change's time; one per customer record and one per series point; and
		// the tombstone of the source deletions. Ids derive from the delivery
		// (readBenchEvidence).
		fmt.Sprintf(`INSERT INTO evidence (id, namespace_id, source_id, source_key, source_revision, content_hash, classification, parties, ingested_at)
		 SELECT `+readBenchEvidence("'rb:' || s || ':' || i || ':' || k")+`, $1, (ARRAY['erp','crm','wms'])[s + 1], 'rb-item:' || i, k::text,
		   'sha256:rb', CASE WHEN s = 2 THEN '{r:all,cls:ops}'::text[] ELSE '{r:all}'::text[] END, '{}',
		   $2::timestamptz + make_interval(secs => ((k + 0.5) * %f / $4)::bigint)
		 FROM generate_series(0, $3 - 1) i, generate_series(0, 2) s, generate_series(0, $4 - 1) k`, span),
		`INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		 SELECT ` + readBenchEvidence("'rbc:' || j") + `, $1, 'erp', 'rb-cust:' || j, 'sha256:rb', '{r:all}', '{}', $2
		 FROM generate_series(0, $5 - 1) j`,
		`INSERT INTO evidence (id, namespace_id, source_id, source_key, source_revision, content_hash, classification, parties, ingested_at)
		 SELECT ` + readBenchEvidence("'rbs:' || k") + `, $1, 'crm', 'rb-series', k::text, 'sha256:rb', '{r:all}', '{}',
		   $2::timestamptz + make_interval(secs => k * 60 + 30)
		 FROM generate_series(0, $6 - 1) k`,
		`INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at) VALUES
		 (` + evid("000000000009") + `, $1, 'erp', 'rb-tomb', 'sha256:rb', '{r:all}', '{}', $7)`,
		// items × 12 properties × 3 sources × changes, spread over the years.
		fmt.Sprintf(`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_number, value_text, value_date,
		   occurred_at, evidence_id, base_ref, mapping_revision, source_revision, learned_at, created_at, source_recorded_at,
		   classification, clocks_backfill_pending, logical_source)
		 SELECT $1, 'rbitem/I-' || g.i, g.pred,
		   CASE WHEN g.pred = 'status' THEN 'text' WHEN g.pred = 'due' THEN 'date' ELSE 'number' END,
		   CASE WHEN g.pred NOT IN ('status', 'due') THEN round((g.r1 * 1000)::numeric, 2)::float8 END,
		   CASE WHEN g.pred = 'status' THEN (ARRAY['open','shipped','closed'])[1 + floor(g.r1 * 3)::int] END,
		   CASE WHEN g.pred = 'due' THEN g.occ + make_interval(days => floor(g.r1 * 60)::int) END,
		   g.occ, `+readBenchEvidence("'rb:' || g.s || ':' || g.i || ':' || g.k")+`,
		   'rb:' || g.s || ':' || g.i || ':' || g.pred, 1, g.k::text, g.lrn, g.lrn + interval '1 minute',
		   CASE WHEN g.corr THEN g.lrn WHEN g.s = 0 THEN g.occ + make_interval(secs => floor(g.r3 * 3600)::int) END,
		   CASE WHEN g.r2 < 0.10 THEN '{cls:restricted}'::text[] ELSE '{}'::text[] END, false,
		   (ARRAY['erp','crm','wms'])[g.s + 1]
		 FROM (
		   SELECT x.*, x.occ + CASE WHEN x.corr THEN make_interval(days => 120 + floor(x.r3 * 280)::int)
		                           ELSE make_interval(secs => floor(x.r3 * 172800)::int) END AS lrn
		   FROM (
		     SELECT i, pred, s, k, r1, r2, r3, r4 < 0.05 AS corr,
		       $2::timestamptz + make_interval(secs => ((k + r4) * %f / $4)::bigint) AS occ
		     FROM (SELECT i, pred, s, k, random() r1, random() r2, random() r3, random() r4
		           FROM generate_series(0, $3 - 1) i,
		                unnest(ARRAY['status','amount','qty','due','n00','n01','n02','n03','n04','n05','n06','n07']) pred,
		                generate_series(0, 2) s, generate_series(0, $4 - 1) k) r
		   ) x
		 ) g`, span),
		// 3%% mapping repairs: a revision-2 row beside the revision-1 row it supersedes.
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_number, value_text, value_date,
		   occurred_at, evidence_id, base_ref, mapping_revision, source_revision, learned_at, created_at, source_recorded_at,
		   classification, clocks_backfill_pending, logical_source)
		 SELECT namespace_id, entity_id, predicate, value_type, value_number + 1, value_text, value_date,
		   occurred_at, evidence_id, base_ref, 2, source_revision, learned_at + interval '300 days', created_at + interval '300 days',
		   source_recorded_at, classification, false, logical_source
		 FROM observations WHERE namespace_id = $1 AND entity_id LIKE 'rbitem/I-%' AND mapping_revision = 1 AND id % 33 = 0`,
		`INSERT INTO typed_row_retirements (namespace_id, reason, retired_by, retired_at, base_ref, mapping_revision, source_revision_key, source_revision_text)
		 SELECT namespace_id, 'superseded', 'mapping:2', created_at, base_ref, 1, ''::bytea, source_revision
		 FROM observations WHERE namespace_id = $1 AND mapping_revision = 2`,
		`INSERT INTO typed_row_retirement_log (namespace_id, kind, reason, retired_by, at, base_ref, mapping_revision, source_revision_key, source_revision_text)
		 SELECT namespace_id, 'retire', 'superseded', 'mapping:2', created_at, base_ref, 1, ''::bytea, source_revision
		 FROM observations WHERE namespace_id = $1 AND mapping_revision = 2`,
		// 2% source deletions, retired by the tombstone delivery.
		`INSERT INTO typed_row_retirements (namespace_id, reason, retired_by, retired_at, base_ref, mapping_revision, source_revision_key, source_revision_text)
		 SELECT namespace_id, 'source_deleted', 'ev_00000000-0000-4000-8000-000000000009', $7, base_ref, 1, ''::bytea, source_revision
		 FROM observations WHERE namespace_id = $1 AND mapping_revision = 1 AND id % 50 = 7 AND id % 33 <> 0`,
		`INSERT INTO typed_row_retirement_log (namespace_id, kind, reason, retired_by, at, base_ref, mapping_revision, source_revision_key, source_revision_text)
		 SELECT namespace_id, 'retire', 'source_deleted', 'ev_00000000-0000-4000-8000-000000000009', $7, base_ref, 1, ''::bytea, source_revision
		 FROM observations WHERE namespace_id = $1 AND mapping_revision = 1 AND id % 50 = 7 AND id % 33 <> 0`,
		// Customers (C-0 gold) and the item → customer links.
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_text, occurred_at, evidence_id,
		   base_ref, learned_at, created_at, clocks_backfill_pending, logical_source)
		 SELECT $1, 'rbcust/C-' || j, 'segment', 'text', CASE WHEN j = 0 THEN 'gold' ELSE 'std' END, $2,
		   ` + readBenchEvidence("'rbc:' || j") + `, 'rbc:' || j, $2, $2, false, 'erp'
		 FROM generate_series(0, $5 - 1) j`,
		`INSERT INTO links (id, namespace_id, family, from_ref, to_ref, relation, state, mechanism, evidence_id, asserted_by, asserted_at, recorded_at, source_ref)
		 SELECT 'rbl-' || i, $1, 'relation', 'entity:rbitem/I-' || i, 'entity:rbcust/C-' || (i % $5), 'rb_rel', 'confirmed', 'record',
		   ` + readBenchEvidence("'rb:0:' || i || ':0'") + `, 'bench', $2, $2, 'rbl-' || i
		 FROM generate_series(0, $3 - 1) i`,
		// One item's series, one point a minute from the start.
		`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_number, occurred_at, evidence_id,
		   base_ref, source_revision, learned_at, created_at, clocks_backfill_pending, logical_source)
		 SELECT $1, 'rbitem/BIG', 'temp', 'number', 20 + (k % 50) / 10.0, $2::timestamptz + make_interval(secs => k * 60),
		   ` + readBenchEvidence("'rbs:' || k") + `, 'rbs:' || k, k::text,
		   $2::timestamptz + make_interval(secs => k * 60 + 30), $2::timestamptz + make_interval(secs => k * 60 + 60), false, 'crm'
		 FROM generate_series(0, $6 - 1) k`,
		// Entity handles, as the producers mint them after the first rows of an
		// object (EnsureEntity): created then, first seen by that row's evidence
		// and with its row classification (ADR-0158 D4).
		`INSERT INTO entities (id, namespace_id, kind, first_seen_evidence, first_seen_classification, created_at)
		 SELECT DISTINCT ON (entity_id) entity_id, namespace_id, split_part(entity_id, '/', 1), evidence_id, classification, created_at
		 FROM observations WHERE namespace_id = $1 ORDER BY entity_id, created_at, id`,
	}
	tomb := p.End.Add(-90 * 24 * time.Hour)
	// One parameter list for every statement: $1 ns, $2 start, $3 objects,
	// $4 changes, $5 customers, $6 series points, $7 the tombstone's time.
	all := []any{ns, p.Start, p.Objects, p.Changes, p.Customers, p.SeriesPoints, tomb}
	for i, q := range stmts {
		var args []any
		if i > 0 {
			q, args = bindUsed(q, all)
		}
		if _, err := conn.Exec(ctx, q, args...); err != nil {
			t.Fatalf("seed statement %d: %v", i, err)
		}
	}
}

// bindUsed renumbers the $n a statement names densely and returns the
// matching arguments, so a statement is never sent a parameter it does not use
// (Postgres cannot type an unused one).
// readBenchEvidence renders the evidence id of one seeded delivery from its
// key expression: a uuid derived from the key, so a statement can name the
// delivery of any row without a lookup.
func readBenchEvidence(keyExpr string) string { return "md5(" + keyExpr + ")::uuid" }

func bindUsed(q string, all []any) (string, []any) {
	re := regexp.MustCompile(`\$([1-9])`)
	idx := map[int]int{}
	var args []any
	q = re.ReplaceAllStringFunc(q, func(m string) string {
		n, _ := strconv.Atoi(m[1:]) // the pattern matched one digit
		if _, ok := idx[n]; !ok {
			args = append(args, all[n-1])
			idx[n] = len(args)
		}
		return "$" + strconv.Itoa(idx[n])
	})
	return q, args
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

func dedupe(ids []string) []string {
	seen := map[string]bool{}
	out := ids[:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// pct is the nearest-rank percentile of ds.
func pct(ds []float64, p int) float64 {
	s := append([]float64(nil), ds...)
	sort.Float64s(s)
	i := (len(s)*p+99)/100 - 1
	return s[max(0, min(i, len(s)-1))]
}

func dbSize(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// candidateCounter is the reader's domain.ObjectReadRecorder here: it sums the
// candidates every read handed to the winner choice (ENG-2693).
type candidateCounter struct {
	total atomic.Int64
	mu    sync.Mutex
	fam   map[string]time.Duration // history statement time per family since reset
}

// pauseFamilies stops collecting statement time (for an untimed run) and
// returns what was collected; resumeFamilies continues from it.
func (c *candidateCounter) pauseFamilies() map[string]time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.fam
	c.fam = nil
	return f
}

func (c *candidateCounter) resumeFamilies(f map[string]time.Duration) {
	c.mu.Lock()
	c.fam = f
	c.mu.Unlock()
}

func (c *candidateCounter) resetFamilies() {
	c.mu.Lock()
	c.fam = map[string]time.Duration{}
	c.mu.Unlock()
}

// familyMS is each family's statement time since the reset, per rep, in ms.
func (c *candidateCounter) familyMS(reps int) map[string]float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]float64{}
	for f, d := range c.fam {
		out[f] = float64(d.Microseconds()) / 1000 / float64(reps)
	}
	return out
}

func (c *candidateCounter) Enabled(context.Context) bool { return true }
func (c *candidateCounter) RecordObjectRead(_ context.Context, s domain.ObjectReadSample) {
	c.total.Add(s.Candidates)
}
func (c *candidateCounter) RecordObjectReadStatement(_ context.Context, s domain.ObjectReadStatementSample) {
	c.mu.Lock()
	if c.fam != nil {
		c.fam[s.Family] += s.Duration
	}
	c.mu.Unlock()
}

// capturedStmt is one statement the reader ran, with its arguments.
type capturedStmt struct {
	SQL  string
	Args []any
}

// stmtCapture is a pgx tracer that records the statements run while on.
type stmtCapture struct {
	on  atomic.Bool
	mu  sync.Mutex
	got []capturedStmt
}

func (c *stmtCapture) start() {
	c.mu.Lock()
	c.got = nil
	c.mu.Unlock()
	c.on.Store(true)
}

func (c *stmtCapture) stop() []capturedStmt {
	c.on.Store(false)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got
}

func (c *stmtCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if c.on.Load() {
		s := strings.TrimSpace(d.SQL)
		if u := strings.ToUpper(s); !strings.HasPrefix(u, "SET ") && !strings.HasPrefix(u, "BEGIN") && !strings.HasPrefix(u, "COMMIT") && u != "" {
			c.mu.Lock()
			c.got = append(c.got, capturedStmt{SQL: s, Args: d.Args})
			c.mu.Unlock()
		}
	}
	return ctx
}

func (c *stmtCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// explainAll runs EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) on each statement, in
// a read-only transaction with the reader's settings.
func explainAll(t *testing.T, ctx context.Context, pool *pgxpool.Pool, stmts []capturedStmt) []map[string]any {
	t.Helper()
	var out []map[string]any
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d; SET LOCAL jit = off; SET LOCAL plan_cache_mode = force_custom_plan",
			(4*objects.StatementTimeout).Milliseconds())); err != nil {
			return err
		}
		for _, s := range stmts {
			var plan []byte
			if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+s.SQL, s.Args...).Scan(&plan); err != nil {
				out = append(out, map[string]any{"sql": s.SQL, "error": err.Error()})
				continue
			}
			var parsed any
			_ = json.Unmarshal(plan, &parsed) // EXPLAIN FORMAT JSON is JSON; on a surprise the raw text below still lands
			out = append(out, map[string]any{"sql": s.SQL, "plan": parsed})
		}
		return nil
	})
	if err != nil {
		t.Logf("explain: %v", err)
	}
	return out
}
