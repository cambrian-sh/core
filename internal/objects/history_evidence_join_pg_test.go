package objects

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENG-2723: the as-of observation read joins evidence once per candidate it
// hands to Current, not once per observation row it ranks. The source a group
// is keyed by is the row's own logical_source (migration 0092), so the
// DISTINCT ON never needs the evidence row; the evidence's tags and parties are
// joined after the winner is picked. The test counts, from EXPLAIN ANALYZE,
// how often the statement reads evidence for an unfenced reader (the fence's
// own EXISTS is per row by design, A1) and checks the candidates are the
// latest row of each (predicate, source, type) group.
//
// Before the change the evidence read sat inside the ranking: one evidence
// read per ranked row at production scale (the read benchmark's plan showed
// 26,881 evidence_pkey probes per chunk of 100 pairs). The test fails on that
// shape: it counts reads inside the DISTINCT ON and the fallback's LIMIT.
func TestPg_ENG2723_ObservationCandidatesReadEvidenceOncePerCandidate(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const ns, entities, preds, sources, perGroup = "eng2723-test", 10, 3, 2, 20
	clean := func() {
		bg := context.Background()
		for _, q := range []string{`DELETE FROM observations WHERE namespace_id = $1`, `DELETE FROM evidence WHERE namespace_id = $1`} {
			_, _ = pool.Exec(bg, q, ns) // best-effort cleanup of the test namespace
		}
	}
	clean()
	t.Cleanup(clean)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, q := range []string{
		`INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		 SELECT ('00000000-0000-4000-8723-' || lpad(s::text, 12, '0'))::uuid, $1, 'src' || s, 'eng2723-' || s, 'sha256:test',
		   ARRAY['t' || s], '{}', $2 FROM generate_series(0, 1) s`,
		// Every typed-row writer copies the evidence's source_id into
		// logical_source inside its insert (postgres.logicalSourceExpr).
		fmt.Sprintf(`INSERT INTO observations (namespace_id, entity_id, predicate, value_type, value_number, occurred_at, evidence_id,
		   base_ref, learned_at, created_at, clocks_backfill_pending, logical_source)
		 SELECT $1, 'eng2723/E-' || i, 'p' || p, 'number', i * 1000 + p * 100 + s * 10 + k,
		   $2::timestamptz + make_interval(hours => k), ('00000000-0000-4000-8723-' || lpad(s::text, 12, '0'))::uuid,
		   '', $2, $2, false, 'src' || s
		 FROM generate_series(0, %d) i, generate_series(0, %d) p, generate_series(0, %d) s, generate_series(0, %d) k`,
			entities-1, preds-1, sources-1, perGroup-1),
		`ANALYZE observations`,
	} {
		args := []any{ns, base}
		if q == `ANALYZE observations` {
			args = nil
		}
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	at := base.Add(1000 * time.Hour)
	pairs := make([]histPair, entities)
	for i := range pairs {
		pairs[i] = histPair{Entity: fmt.Sprintf("eng2723/E-%d", i), At: at}
	}
	opts := histOpts{View: domain.ObjectViewObserved}
	sql, args := observationCandsSQL(domain.ScopeMaintenance, ns, pairs, opts)

	// The candidates: one per (entity, predicate, source), the latest row
	// (k = perGroup-1), carrying its evidence's tags and its source.
	out := make([]histRaw, len(pairs))
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return readObservationCands(ctx, tx, domain.ScopeMaintenance, ns, pairs, opts, out)
	}); err != nil {
		t.Fatal(err)
	}
	n := 0
	for i, h := range out {
		if len(h.Cands) != preds*sources {
			t.Fatalf("pair %d: %d candidates, want %d", i, len(h.Cands), preds*sources)
		}
		for _, c := range h.Cands {
			n++
			var p, s int
			if _, err := fmt.Sscanf(c.Predicate, "p%d", &p); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Sscanf(c.Source, "src%d", &s); err != nil {
				t.Fatalf("candidate source %q: %v", c.Source, err)
			}
			want := float64(i*1000 + p*100 + s*10 + perGroup - 1)
			if c.Value.Number != want || len(c.Tags) != 1 || c.Tags[0] != fmt.Sprintf("t%d", s) || c.Parties == nil {
				t.Fatalf("pair %d %s/%s: value %v tags %v parties %v, want %v and [t%d]", i, c.Predicate, c.Source,
					c.Value.Number, c.Tags, c.Parties, want, s)
			}
		}
	}

	// The plan: how often the statement reads evidence.
	var raw []byte
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+sql, args...).Scan(&raw)
	}); err != nil {
		t.Fatal(err)
	}
	var plan []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
		t.Fatalf("plan: %v", err)
	}
	reads, ranking := evidenceReads(plan[0].Plan, false)
	ranked := entities * preds * sources * perGroup
	t.Logf("observation rows ranked %d, candidates %d, evidence reads %d (%d of them while ranking)", ranked, n, reads, ranking)
	if ranking > 0 {
		t.Fatalf("the statement read evidence %d times for %d candidates, %d of them while ranking %d rows: "+
			"it must read it once per candidate, after the ranking", reads, n, ranking, ranked)
	}
}

// evidenceReads counts the evidence reads in a plan: an index probe's loops,
// a scan's rows over its loops. ranking counts the reads inside a DISTINCT ON
// or LIMIT (the group ranking and the fallback's), where a read is per row.
func evidenceReads(node map[string]any, inRanking bool) (reads, ranking int) {
	typ, _ := node["Node Type"].(string)
	inRanking = inRanking || typ == "Unique" || typ == "Limit"
	if rel, _ := node["Relation Name"].(string); rel == "evidence" {
		loops, _ := node["Actual Loops"].(float64)
		n := int(loops)
		if typ == "Seq Scan" {
			rows, _ := node["Actual Rows"].(float64)
			n = int(rows * loops)
		}
		reads += n
		if inRanking {
			ranking += n
		}
	}
	if kids, ok := node["Plans"].([]any); ok {
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				r, g := evidenceReads(m, inRanking)
				reads, ranking = reads+r, ranking+g
			}
		}
	}
	return reads, ranking
}
