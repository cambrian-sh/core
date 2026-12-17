package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/memory"
	"github.com/cambrian-sh/core/internal/substrate/operator"
	"github.com/cambrian-sh/core/internal/substrate/operator/operatortest"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENGINE-REQ-43: ingesting the same document twice shall not create a second
// document.
//
// Given a document that was ingested
// When the same bytes are ingested again from the same source
// Then memory holds one document
//
// Real path: a migrated Postgres (PG_TEST_DSN), the memory stack NewMemoryStack
// builds, and both ingest doors: the operator plane's IngestMemory RPC bound
// through operatorMemoryIngestor (one titled text, sent twice under two command
// ids, so the command dedupe does not hide a second write), and the /v1/ingest push
// receiver feeding the batch lane (the same source URI and body, pushed twice).
// Only the model seats are fakes.
//
// Scenario: ENGINE-REQ-43 Retry does not duplicate
func TestPg_SameBytesIngestedTwiceMakeOneDocument(t *testing.T) {
	dsn, dim := pgscratch.Migrated(t)
	cfg := config.DefaultConfig()
	pgscratch.ApplyToConfig(t, cfg, dsn, dim)
	cfg.Execution.Ingestion.SyncIngestWaitForKG = false
	cfg.Execution.Ingestion.SyncIngestWaitForFacts = false
	ctx := context.Background()
	vec, err := postgres.NewPgVectorAdapter(ctx, cfg)
	if err != nil {
		t.Fatalf("NewPgVectorAdapter: %v", err)
	}
	t.Cleanup(vec.Close)
	mem := kernel.NewMemoryStack(kernel.NewMemoryBackend(vec), nil, e2eHashEmbedder{dim: cfg.Embedder.Dimensions},
		cfg.Execution, nil, cfg.Chunker, nil, kernel.FactSubstrate{}, kernel.RetrievalDeps{})
	mem.ChunkTripletsBatcher.UseExtractor(noTriplets{})
	mem.IngestionManager.SetChunkTripletsBatcher(mem.ChunkTripletsBatcher)
	mem.IngestionManager.SetStructureGraph(readinessSidecar{}, vec.StructureGraphStore())
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = mem.Start(runCtx) }()
	t.Cleanup(func() { cancel(); <-done; mem.Shutdown(context.Background()) })

	audit, err := postgres.NewPgAuditStore(ctx, vec.Pool())
	if err != nil {
		t.Fatal(err)
	}
	op := operatortest.New(t, nil, func(d *operator.Deps, _ *operator.Options) {
		d.Audit, d.Ingestor = audit, operatorMemoryIngestor(mem.IngestionManager)
	})
	stamp := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	opCtx := domain.WithPrincipal(ctx, domain.UserPrincipal("req43-op-"+stamp))
	documentsWith := func(token string) int {
		t.Helper()
		var n int
		if err := vec.Pool().QueryRow(ctx,
			`SELECT count(DISTINCT document_id) FROM chunks WHERE text LIKE '%' || $1 || '%'`, token).Scan(&n); err != nil {
			t.Fatalf("count documents: %v", err)
		}
		return n
	}

	// ---- the operator IngestMemory RPC: one document, sent twice ----
	upload := "the supplier audit closed with two findings " + stamp
	for i := 0; i < 2; i++ {
		_, err := op.IngestMemory(opCtx, &pb.IngestMemoryOpRequest{
			CommandId: "req43-" + stamp + "-" + string(rune('a'+i)), Reason: "ENGINE-REQ-43",
			Text: upload, Title: "audit-" + stamp,
		})
		if err != nil {
			t.Fatalf("ingest %d: %v", i+1, err)
		}
	}
	if n := documentsWith("supplier audit closed with two findings " + stamp); n != 1 {
		t.Fatalf("the same document ingested twice left %d documents, want 1", n)
	}

	// ---- the /v1/ingest push: one source, pushed twice ----
	push := limitBody(memory.NewWebhookReceiver("tok-"+stamp, mem.IngestionManager.Enqueue), 0)
	body := `{"SourceURI":"https://push/req43-` + stamp + `","SourceType":"web","Title":"t","Body":"the forklift inspection passed ` + stamp + `"}`
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/ingest", strings.NewReader(body))
		req.Header.Set("X-Ingest-Token", "tok-"+stamp)
		rec := httptest.NewRecorder()
		push.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("push %d: %d %q", i+1, rec.Code, rec.Body.String())
		}
	}
	// A marker push after the two: the batch lane takes documents in order, so
	// once the marker is stored both pushes are settled.
	marker := `{"SourceURI":"https://push/req43-marker-` + stamp + `","SourceType":"web","Title":"m","Body":"marker ` + stamp + `"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/ingest", strings.NewReader(marker))
	req.Header.Set("X-Ingest-Token", "tok-"+stamp)
	push.ServeHTTP(httptest.NewRecorder(), req)
	deadline := time.Now().Add(30 * time.Second)
	for documentsWith("marker "+stamp) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the pushes were never stored")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if n := documentsWith("forklift inspection passed " + stamp); n != 1 {
		t.Fatalf("the same push twice left %d documents, want 1", n)
	}
}
