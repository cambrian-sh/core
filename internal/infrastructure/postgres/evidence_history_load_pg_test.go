package postgres

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// ENG-3262, ADR-0192 D2: the capture marks a declared history load's
// evidence (domain.WithHistoryLoad on ctx), through the single and the batch
// insert; any other capture leaves it false.
func TestPg_ENG3262_CaptureMarksAHistoryLoad(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN not set; skipping integration test that requires PostgreSQL")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = 'histload')`) // test rows only
		_, _ = pool.Exec(bg, `DELETE FROM evidence WHERE source_id = 'histload'`)                                                       // test rows only
	})
	store := NewPgEvidenceStore(pool)
	marked := func(id domain.EvidenceID) bool {
		t.Helper()
		var v bool
		if err := pool.QueryRow(ctx, `SELECT history_load FROM evidence WHERE id = evidence_id_key($1)`, string(id)).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	live, _, err := store.Insert(ctx, domain.Evidence{SourceID: "histload", SourceKey: "live", SourceRevision: "r1", ContentHash: "sha256:hl-live"})
	if err != nil {
		t.Fatal(err)
	}
	hist, _, err := store.Insert(domain.WithHistoryLoad(ctx), domain.Evidence{SourceID: "histload", SourceKey: "hist", SourceRevision: "r1", ContentHash: "sha256:hl-hist"})
	if err != nil {
		t.Fatal(err)
	}
	if marked(live) || !marked(hist) {
		t.Fatalf("single insert: live marked %v, history marked %v", marked(live), marked(hist))
	}
	var many []domain.EvidenceInsertResult
	if err := store.InEvidenceTx(domain.WithHistoryLoad(ctx), func(ctx context.Context, tx domain.EvidenceTx) error {
		var err error
		many, err = tx.InsertMany(ctx, []domain.Evidence{{SourceID: "histload", SourceKey: "m1", SourceRevision: "r1", ContentHash: "sha256:hl-m1"}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(many) != 1 || !marked(many[0].ID) {
		t.Fatalf("batch insert under a history load: %+v", many)
	}
}
