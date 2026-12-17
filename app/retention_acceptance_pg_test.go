package app

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENGINE-REQ-47: the engine shall delete audit, cache and memory rows older
// than the retention period that an operator sets.
//
// Given a retention period of 90 days
// When the retention worker runs
// Then no cache row older than 90 days remains
//
// Real path: the retention worker the kernel builds from the operator's
// execution.retention block (buildRetentionWorker), over a migrated Postgres
// (PG_TEST_DSN). The cache rows are extracted KG triplets (chunk_triplets),
// a derived table the worker prunes. A row inside the period stays.
//
// Scenario: ENGINE-REQ-47 Retention prunes old rows
func TestPg_RetentionWorkerPrunesCacheRowsPastThePeriod(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	clean := func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM chunk_triplets WHERE chunk_id LIKE 'req47-%'`)
		_, _ = pool.Exec(c, `DELETE FROM chunks WHERE id LIKE 'req47-%'`)
	}
	clean()
	t.Cleanup(clean)

	now := time.Now().UTC()
	day := 24 * time.Hour
	if _, err := pool.Exec(ctx, `INSERT INTO chunks (id, text) VALUES ('req47-c1','a'), ('req47-c2','b'), ('req47-c3','c')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO chunk_triplets (chunk_id,h,r,t,extracted_at) VALUES
		('req47-c1','pump','feeds','tank',$1),
		('req47-c2','pump','feeds','tank',$2),
		('req47-c3','pump','feeds','tank',$3)`,
		now.Add(-200*day), now.Add(-91*day), now.Add(-89*day)); err != nil {
		t.Fatal(err)
	}

	rc := config.RetentionConfig{ChunkTripletsDays: 90, SweepIntervalSeconds: 3600, BatchSize: 1}
	w := buildRetentionWorker(rc, nil, pool)
	// A batch of 1 per pass: the worker drains the backlog over passes.
	for i := 0; i < 5; i++ {
		w.RunOnce(ctx)
	}

	var old, kept int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM chunk_triplets WHERE chunk_id LIKE 'req47-%' AND extracted_at < $1`,
		now.Add(-90*day)).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if old != 0 {
		t.Fatalf("%d cache rows older than 90 days remain", old)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM chunk_triplets WHERE chunk_id = 'req47-c3'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Fatalf("the row inside the period was removed")
	}
}
