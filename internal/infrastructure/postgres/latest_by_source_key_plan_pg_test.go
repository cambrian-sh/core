package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// CAMBR-DF234: LatestBySourceKey (evidence_store.go, latestEvidenceBySourceKey)
// must be one in-order index probe whatever the planner's statistics say. With
// only the unique (namespace, source, key, revision...) index and the
// ingested_at index, the plan flipped with the statistics of evidence: analyzed
// while empty or holding one row, the planner walked idx_evidence_ingested_at
// backward with a Filter on the key (the nightly failure of
// TestPg_IndexReview_StatementsHaveTheirIndexes), and on a large table it does
// the same for a key whose revisions are old, reading every newer row.
//
// The test works on a TEMP copy of evidence (LIKE ... INCLUDING ALL copies its
// indexes), private to this session, so it sets the statistics it needs without
// touching the shared table.
func TestPg_CAMBR_DF234_LatestBySourceKeyIsOneIndexProbeWhateverTheStatistics(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t) // skips without PG_TEST_DSN
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`CREATE TEMP TABLE evidence_df234 (LIKE evidence INCLUDING ALL)`)
	defer func() { _, _ = conn.Exec(ctx, `DROP TABLE IF EXISTS evidence_df234`) }() // best-effort: TEMP ends with the session anyway

	const query = `SELECT id FROM evidence_df234 WHERE namespace_id = 'default' AND source_id = 's' AND source_key = '%s'
		ORDER BY ingested_at DESC, id DESC LIMIT 1`
	check := func(state, key string) {
		t.Helper()
		rows, err := conn.Query(ctx, "EXPLAIN "+strings.Replace(query, "%s", key, 1))
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			b.WriteString(line + "\n")
		}
		rows.Close()
		p := b.String()
		// One probe in order: the key is an index condition, not a filter over
		// another index, and the order comes from the index, not a sort.
		if !strings.Contains(p, "Index Cond") || !strings.Contains(p, "source_key") ||
			strings.Contains(p, "Filter") || strings.Contains(p, "Sort") {
			t.Errorf("%s: LatestBySourceKey is not one in-order index probe on its key:\n%s", state, p)
		}
	}

	// The test database's states: analyzed while empty, and with one row.
	exec(`SET enable_seqscan = off`)
	exec(`VACUUM ANALYZE evidence_df234`)
	check("analyzed while empty", "k")
	exec(`INSERT INTO evidence_df234 (id, source_id, source_key, content_hash) VALUES (gen_random_uuid(), 'a', 'b', 'h')`)
	exec(`ANALYZE evidence_df234`)
	check("analyzed with one row", "k")
	exec(`RESET enable_seqscan`)

	// A production shape: one key with many old revisions behind many newer rows
	// of other keys. Without the index the plan reads every newer row backward.
	exec(`INSERT INTO evidence_df234 (id, source_id, source_key, source_revision, content_hash, ingested_at)
		SELECT gen_random_uuid(), 's', 'old', 'r' || g, 'h', now() - interval '30 days' - g * interval '1 second'
		FROM generate_series(1, 40000) g`)
	exec(`INSERT INTO evidence_df234 (id, source_id, source_key, source_revision, content_hash, ingested_at)
		SELECT gen_random_uuid(), 's', 'new' || (g % 4), 'r' || g, 'h', now() - g * interval '1 second'
		FROM generate_series(1, 160000) g`)
	exec(`VACUUM ANALYZE evidence_df234`)
	check("an old key behind 160000 newer rows", "old")
}
