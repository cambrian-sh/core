package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/substrate/operator"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ADR-0182 gate U9 end to end: the real memory stack on a migrated Postgres
// (PG_TEST_DSN), two documents with different classifications ingested
// through the operator ingest binding, and the plugin seam searching as two
// principals: each sees only what its read predicate admits, because the
// predicate is pushed into the store's own query (the pgvector adapter), not
// filtered after it.
func TestPg_MemorySearchSeamFollowsEachPrincipalsScope(t *testing.T) {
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
	emb := e2eHashEmbedder{dim: cfg.Embedder.Dimensions}
	// The stack and the seam share one decision point, as in the kernel (both
	// take the resolved authorizer). The operator writes as itself; ana is
	// denied the secret label, bob reads everything.
	stamp := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	open, secret := "u9open"+stamp, "u9secret"+stamp
	auth := grantAuthorizer{grants: map[string]*domain.TagPredicate{
		"ana": {ForbiddenTags: []string{secret}},
		"bob": {},
	}}
	mem := kernel.NewMemoryStack(kernel.NewMemoryBackend(vec), nil, emb, cfg.Execution, auth, cfg.Chunker, nil,
		kernel.FactSubstrate{}, kernel.RetrievalDeps{})
	mem.ChunkTripletsBatcher.UseExtractor(noTriplets{})
	mem.IngestionManager.SetChunkTripletsBatcher(mem.ChunkTripletsBatcher)
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = mem.Start(runCtx) }()
	t.Cleanup(func() { cancel(); <-done; mem.Shutdown(context.Background()) })

	ingest := operatorMemoryIngestor(mem.IngestionManager)
	opCtx := domain.WithPrincipal(ctx, domain.UserPrincipal("u9-op-"+stamp))
	put := func(name, text, tag string) {
		t.Helper()
		if _, err := ingest.Ingest(opCtx, operator.IngestRequest{Text: text, Filename: name, Importance: 0.6,
			SessionID: "u9-" + stamp, Tags: []string{tag},
			EventTime: domain.IngestEventTime{EventTime: time.Now().UTC(), Source: domain.TimeSourceIngestDefault}}); err != nil {
			t.Fatalf("ingest %s: %v", name, err)
		}
	}
	put("open-"+stamp+".txt", "Pulsed flow trial on the brewery membrane line "+stamp+".", open)
	put("secret-"+stamp+".txt", "Pulsed flow trial on the confidential membrane line "+stamp+".", secret)

	ms, err := newKernelMemorySearch(mem.QueryService, auth)
	if err != nil {
		t.Fatal(err)
	}
	saw := func(who string) (sawOpen, sawSecret bool) {
		t.Helper()
		hits, err := ms.Search(ctx, domain.UserPrincipal(who), domain.MemorySearchQuery{Text: "pulsed flow trial membrane line " + stamp, TopK: 50})
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		for _, h := range hits {
			sawOpen = sawOpen || strings.Contains(h.Text, "brewery membrane line "+stamp)
			sawSecret = sawSecret || strings.Contains(h.Text, "confidential membrane line "+stamp)
		}
		return
	}
	if o, s := saw("bob"); !o || !s {
		t.Fatalf("bob saw open=%v secret=%v; want both (the corpus must hold both for the test to mean anything)", o, s)
	}
	if o, s := saw("ana"); !o || s {
		t.Fatalf("ana saw open=%v secret=%v; want only the open document", o, s)
	}
	if _, err := ms.Search(ctx, domain.UserPrincipal("carol"), domain.MemorySearchQuery{Text: "pulsed"}); !errors.Is(err, domain.ErrQueryDenied) {
		t.Fatalf("a principal with no grant: %v", err)
	}
}
