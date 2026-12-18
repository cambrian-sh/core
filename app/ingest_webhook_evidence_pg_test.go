package app

// CAMBR-DF201: a document pushed to /v1/ingest is chunked with no evidence kept.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/evidence"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/memory"
	"github.com/cambrian-sh/core/internal/storage"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// chunksAtCapture records how many chunks of the pushed document existed when
// evidence capture ran; evidence first means none.
type chunksAtCapture struct {
	inner  memory.EvidenceCapture
	count  func() int
	calls  atomic.Int32
	before atomic.Int32
}

func (c *chunksAtCapture) Ingest(ctx context.Context, raw evidence.Raw) (domain.EvidenceID, bool, error) {
	c.calls.Add(1)
	c.before.Store(int32(c.count()))
	return c.inner.Ingest(ctx, raw)
}

// ENGINE-REQ-42: the engine shall keep the raw evidence of each ingested
// document before it chunks, embeds or extracts from it, on every ingest path.
//
// Given evidence capture is on
// When a client posts a document to /v1/ingest
// Then an evidence row for the document exists before any chunk of it exists
//
// Scenario: ENGINE-REQ-42 Webhook ingest keeps evidence first
func TestPg_WebhookIngestKeepsEvidenceFirst(t *testing.T) {
	dsn, dim := pgscratch.Migrated(t)
	cfg := config.DefaultConfig()
	pgscratch.ApplyToConfig(t, cfg, dsn, dim)
	ctx := context.Background()
	vec, err := postgres.NewPgVectorAdapter(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(vec.Close)
	mem := kernel.NewMemoryStack(kernel.NewMemoryBackend(vec), nil, e2eHashEmbedder{dim: cfg.Embedder.Dimensions},
		cfg.Execution, nil, cfg.Chunker, nil, kernel.FactSubstrate{}, kernel.RetrievalDeps{})
	mem.ChunkTripletsBatcher.UseExtractor(noTriplets{})
	mem.IngestionManager.SetChunkTripletsBatcher(mem.ChunkTripletsBatcher)
	mem.IngestionManager.SetStructureGraph(readinessSidecar{}, vec.StructureGraphStore())
	blobs, err := storage.NewBBoltContentStore(filepath.Join(t.TempDir(), "content.db"), filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })
	ev, err := evidence.NewIngestor(blobs, postgres.NewPgEvidenceStore(vec.Pool()))
	if err != nil {
		t.Fatal(err)
	}
	stamp := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	chunks := func() int {
		var n int
		_ = vec.Pool().QueryRow(ctx, `SELECT count(*) FROM chunks WHERE text LIKE '%' || $1 || '%'`, stamp).Scan(&n)
		return n
	}
	spy := &chunksAtCapture{inner: ev, count: chunks}
	mem.IngestionManager.SetEvidenceCapture(spy)
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = mem.Start(runCtx) }()
	t.Cleanup(func() { cancel(); <-done; mem.Shutdown(context.Background()) })

	push := limitBody(memory.NewWebhookReceiver("tok-"+stamp, mem.IngestionManager.Enqueue), 0)
	req := httptest.NewRequest(http.MethodPost, "/v1/ingest", strings.NewReader(
		`{"SourceURI":"https://push/evidence-`+stamp+`","SourceType":"web","Title":"t","Body":"the quarterly close moved `+stamp+`"}`))
	req.Header.Set("X-Ingest-Token", "tok-"+stamp)
	rec := httptest.NewRecorder()
	push.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("push: %d %q", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(30 * time.Second)
	for chunks() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the pushed document was never stored")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if spy.calls.Load() != 1 {
		t.Fatalf("evidence capture ran %d times for the pushed document, want 1", spy.calls.Load())
	}
	if spy.before.Load() != 0 {
		t.Fatalf("%d chunks existed before the evidence row", spy.before.Load())
	}
}
