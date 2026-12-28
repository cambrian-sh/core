package postgres

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ENG-2446 (migration 0077): the statements the review touched are served by an
// index on a migrated database — erasure's evidence_id cascade on observations and
// events (erasure_typed_rows.go), and LatestBySourceKey through
// idx_evidence_latest_by_source (a concurrent index of internal/migrate, CAMBR-DF234; before it, the plan
// flipped to idx_evidence_ingested_at with the table's statistics). Plans are read with
// sequential scans disabled, so the check is "an index CAN serve it", independent
// of how many rows the scratch database happens to hold.
func TestPg_IndexReview_StatementsHaveTheirIndexes(t *testing.T) {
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
	// Evidence ids are uuid; the erasure cascade matches them through
	// evidence_id_keys (ADR-0147 D17 step 3), as erasure_store.go does.
	ids := []string{string(fixtureEvidenceID("ev-index-review"))}
	for _, c := range []struct{ name, sql, want string }{
		{"observations by evidence", `SELECT id FROM observations WHERE evidence_id = ANY(evidence_id_keys($1::text[]))`, "evidence_id"},
		{"events by evidence", `SELECT id FROM events WHERE evidence_id = ANY(evidence_id_keys($1::text[]))`, "idx_events_evidence"},
	} {
		p := plan(c.sql, ids)
		if !strings.Contains(p, "Index") || !strings.Contains(p, c.want) {
			t.Errorf("%s is not served by an evidence_id index:\n%s", c.name, p)
		}
	}
	p := plan(`SELECT id FROM evidence WHERE namespace_id = $1 AND source_id = $2 AND source_key = $3
		ORDER BY ingested_at DESC, id DESC LIMIT 1`, "default", "s", "k")
	if !strings.Contains(p, "idx_evidence_latest_by_source") {
		t.Errorf("LatestBySourceKey must use idx_evidence_latest_by_source (namespace, source, key, ingested_at, id):\n%s", p)
	}
	var redundant int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE indexname = 'idx_evidence_source'`).Scan(&redundant); err != nil {
		t.Fatal(err)
	}
	if redundant != 0 {
		t.Error("idx_evidence_source must be dropped (a prefix of evidence_source_revision_unique)")
	}
}
