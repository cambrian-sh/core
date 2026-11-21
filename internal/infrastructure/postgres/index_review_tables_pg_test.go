package postgres

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ENG-2468 (migration 0085): erasure's link delete is served by an index on
// both of its branches, and the entity reads are served by the primary key
// once the id-only index is gone. Plans are read with sequential scans
// disabled, so the check is "an index CAN serve it" whatever the scratch
// database holds.
func TestPg_IndexReview_LinksErasureAndEntityReadsHaveTheirIndexes(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set; skipping integration test that requires PostgreSQL")
	}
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
	var missing bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('idx_links_evidence') IS NULL`).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if missing {
		t.Skip("PG_TEST_DSN is not migrated to 0085")
	}
	if _, err := conn.Exec(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.Exec(ctx, `RESET enable_seqscan`) }() // best-effort: the connection is released anyway
	plan := func(sql string, args ...any) string {
		t.Helper()
		rows, err := conn.Query(ctx, "EXPLAIN "+sql, args...)
		if err != nil {
			t.Fatalf("explain %q: %v", sql, err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			b.WriteString(line + "\n")
		}
		return b.String()
	}
	ids := []string{string(fixtureEvidenceID("ev-index-review-links"))}
	// The statement erasure_store.go runs (eraseLinks).
	p := plan(`DELETE FROM links WHERE evidence_id = ANY(evidence_id_keys($1::text[])) OR supporting_evidence && evidence_id_keys($1::text[])`, ids)
	if !strings.Contains(p, "idx_links_evidence") || !strings.Contains(p, "idx_links_supporting_evidence") {
		t.Errorf("erasure's link delete must use both link evidence indexes:\n%s", p)
	}
	for name, sql := range map[string]string{
		"entity by id":       `SELECT id FROM entities WHERE namespace_id = $1 AND id = $2`,
		"entity mint class":  `SELECT en.first_seen_classification FROM entities en WHERE en.id = $2 AND en.namespace_id = $1`,
		"entity handle page": `SELECT en.id FROM entities en WHERE en.namespace_id = $1 AND en.id > $2 ORDER BY en.id LIMIT 10`,
	} {
		if p := plan(sql, "default", "order/1"); !strings.Contains(p, "entities_pkey") {
			t.Errorf("%s must use entities_pkey:\n%s", name, p)
		}
	}
	var gone int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE indexname = 'idx_entities_id'`).Scan(&gone); err != nil {
		t.Fatal(err)
	}
	if gone != 0 {
		t.Error("idx_entities_id must be dropped (every entities read filters namespace_id; the primary key serves it)")
	}
}
