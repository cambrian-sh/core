package evidence_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/evidence"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/storage"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENG-2480 end to end: a page staged with StageMany into the REAL bbolt content
// store, then preserved through IngestBatch into the REAL Postgres evidence
// store, archives exactly what per-body Stage + the same batch archives — the
// same content hashes on the rows, the same bytes behind them — and a page
// whose staging fails leaves neither bytes nor rows.

type stageArm struct {
	blobs *storage.BBoltContentStore
	ing   *evidence.Ingestor
}

func newStageArm(t *testing.T, store *postgres.PgEvidenceStore) stageArm {
	t.Helper()
	dir := t.TempDir()
	cs, err := storage.NewBBoltContentStore(filepath.Join(dir, "content_store.db"), filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	ing, err := evidence.NewIngestor(cs, store)
	if err != nil {
		t.Fatal(err)
	}
	return stageArm{blobs: cs, ing: ing}
}

func stagePageBodies(n int) [][]byte {
	out := make([][]byte, 0, n+2)
	for i := 0; i < n; i++ {
		out = append(out, []byte(fmt.Sprintf(`{"shipment":"S%04d","qty":%d}`, i, i*3)))
	}
	out = append(out, out[0])                               // a body repeated in the page
	out = append(out, bytes.Repeat([]byte("z"), 64*1024+1)) // a body routed to the filesystem
	return out
}

func TestPg_StageManyThenBatchEqualsPerBodyStage(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := postgres.NewPgEvidenceStore(pool)
	nonce := fmt.Sprintf("%d", time.Now().UnixNano())
	t.Cleanup(func() {
		like := "stagemany:" + nonce + ":%"
		_, _ = pool.Exec(context.Background(), `DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id LIKE $1)`, like)
		_, _ = pool.Exec(context.Background(), `DELETE FROM evidence WHERE source_id LIKE $1`, like)
	})

	bodies := stagePageBodies(40)
	type row struct {
		Key  string
		Hash domain.CID
	}
	preserve := func(arm string, a stageArm, cids []domain.CID) []row {
		src := "stagemany:" + nonce + ":" + arm
		if err := a.ing.IngestBatch(ctx, func(ctx context.Context, b domain.EvidenceBatch) error {
			for i, body := range bodies {
				if _, _, err := b.Ingest(ctx, domain.RawEvidence{
					SourceID: src, SourceKey: fmt.Sprintf("k%03d", i), SourceRevision: "r1", Bytes: body,
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("%s: IngestBatch: %v", arm, err)
		}
		var out []row
		for i := range bodies {
			key := fmt.Sprintf("k%03d", i)
			ev, err := store.LatestBySourceKey(ctx, "", src, key)
			if err != nil || ev == nil {
				t.Fatalf("%s: row %s not archived (%v)", arm, key, err)
			}
			out = append(out, row{Key: key, Hash: ev.ContentHash})
		}
		for i, r := range out {
			if r.Hash != cids[i] {
				t.Fatalf("%s: row %s holds content hash %s, staged CID %s", arm, r.Key, r.Hash, cids[i])
			}
			got, err := a.ing.FetchStaged(ctx, r.Hash)
			if err != nil || !bytes.Equal(got, bodies[i]) {
				t.Fatalf("%s: row %s: bytes behind the hash differ (%v)", arm, r.Key, err)
			}
		}
		return out
	}

	// Arm A: per-body Stage (the webhook path).
	a := newStageArm(t, store)
	cidsA := make([]domain.CID, len(bodies))
	for i, b := range bodies {
		if cidsA[i], err = a.ing.Stage(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	rowsA := preserve("a", a, cidsA)

	// Arm B: one StageMany for the page (the fill path).
	b := newStageArm(t, store)
	cidsB, err := b.ing.StageMany(ctx, bodies)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cidsA, cidsB) {
		t.Fatalf("StageMany CIDs differ from per-body Stage CIDs")
	}
	rowsB := preserve("b", b, cidsB)
	if !reflect.DeepEqual(rowsA, rowsB) || len(rowsA) != len(bodies) {
		t.Fatalf("archives differ: per-body %d rows, batch %d rows", len(rowsA), len(rowsB))
	}
}

// A page whose staging fails before the batch commits leaves no bytes, so the
// caller has no CID to journal and no evidence row can point at the page.
func TestPg_StageManyFailureLeavesNothingToJournal(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	a := newStageArm(t, postgres.NewPgEvidenceStore(pool))
	blocked := filepath.Join(t.TempDir(), "blocked")
	// Point the blob directory at a regular file: the large body's write fails
	// inside the batch transaction, after the small bodies were put in it.
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.blobs.FsDir = blocked
	bodies := stagePageBodies(5)
	cids, err := a.ing.StageMany(ctx, bodies)
	if err == nil || cids != nil {
		t.Fatalf("StageMany must fail with no CIDs, got %v, %v", cids, err)
	}
	for i, body := range bodies[:5] {
		single := newStageArm(t, postgres.NewPgEvidenceStore(pool))
		cid, err := single.ing.Stage(ctx, body)
		if err != nil {
			t.Fatal(err)
		}
		if ok, _ := a.blobs.Has(ctx, cid); ok {
			t.Fatalf("body %d of the failed page is readable: the batch was not rolled back", i)
		}
	}
}
