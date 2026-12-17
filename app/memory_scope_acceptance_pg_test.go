package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/substrate/operator"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// scopeRig is the real memory stack on a migrated Postgres (PG_TEST_DSN) with
// one passage tagged for the finance team, ingested through the operator
// ingest binding. sam is a sales person: his read predicate forbids the
// finance tag; fay is on the finance team and reads everything.
type scopeRig struct {
	mem     *kernel.MemoryStack
	search  *kernelMemorySearch
	auth    grantAuthorizer
	chunkID string
	marker  string
}

func newScopeRig(t *testing.T) *scopeRig {
	t.Helper()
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
	stamp := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	finance := "finance" + stamp
	auth := grantAuthorizer{grants: map[string]*domain.TagPredicate{
		"sam": {ForbiddenTags: []string{finance}},
		"fay": {},
	}}
	mem := kernel.NewMemoryStack(kernel.NewMemoryBackend(vec), nil, e2eHashEmbedder{dim: cfg.Embedder.Dimensions},
		cfg.Execution, auth, cfg.Chunker, nil, kernel.FactSubstrate{}, kernel.RetrievalDeps{})
	mem.ChunkTripletsBatcher.UseExtractor(noTriplets{})
	mem.IngestionManager.SetChunkTripletsBatcher(mem.ChunkTripletsBatcher)
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = mem.Start(runCtx) }()
	t.Cleanup(func() { cancel(); <-done; mem.Shutdown(context.Background()) })

	marker := "quarterly margin forecast " + stamp
	opCtx := domain.WithPrincipal(ctx, domain.UserPrincipal("req44-op-"+stamp))
	if _, err := operatorMemoryIngestor(mem.IngestionManager).Ingest(opCtx, operator.IngestRequest{
		Text: "The " + marker + " shows a drop in the third quarter.", Filename: "finance-" + stamp + ".txt",
		Importance: 0.6, SessionID: "req44-" + stamp, Tags: []string{finance},
		EventTime: domain.IngestEventTime{EventTime: time.Now().UTC(), Source: domain.TimeSourceIngestDefault}}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	var chunkID string
	if err := vec.Pool().QueryRow(ctx, `SELECT id FROM chunks WHERE text LIKE '%' || $1 || '%' LIMIT 1`, marker).Scan(&chunkID); err != nil {
		t.Fatalf("the ingested passage is not in the store: %v", err)
	}
	ms, err := newKernelMemorySearch(mem.QueryService, auth)
	if err != nil {
		t.Fatal(err)
	}
	return &scopeRig{mem: mem, search: ms, auth: auth, chunkID: chunkID, marker: marker}
}

// searchSees reports whether who's memory search returns the passage.
func (r *scopeRig) searchSees(t *testing.T, who string) bool {
	t.Helper()
	hits, err := r.search.Search(context.Background(), domain.UserPrincipal(who),
		domain.MemorySearchQuery{Text: r.marker, TopK: 50})
	if err != nil {
		t.Fatalf("%s search: %v", who, err)
	}
	for _, h := range hits {
		if strings.Contains(h.Text, r.marker) {
			return true
		}
	}
	return false
}

// byIDSees reports whether who's by-id read of the passage returns it. The
// agent serving who carries who's read predicate in its context, as every
// principal-serving read does (AGENTS.md section 2.4).
func (r *scopeRig) byIDSees(t *testing.T, who string) bool {
	t.Helper()
	pred := r.auth.grants[who]
	doc, err := r.mem.Reader().GetByID(domain.WithScope(context.Background(), pred), r.chunkID)
	if err != nil {
		t.Fatalf("%s by-id: %v", who, err)
	}
	return doc != nil && strings.Contains(doc.Text, r.marker)
}

// ENGINE-REQ-44: A memory read shall return only what the reader's scope
// allows, on the search path and on the by-id path alike.
//
// Given a passage tagged for the finance team
// When an agent serving a sales person searches for it, or asks for it by id
// Then neither answer contains the passage
//
// Real path: the kernel memory stack's reader (MemoryStack.Reader) and the
// memory search seam, over pgvector. fay, on the finance team, sees the
// passage both ways, so the corpus holds it.
//
// Scenario: ENGINE-REQ-44 Out-of-scope passage is never returned
func TestPg_OutOfScopePassageIsNeverReturned(t *testing.T) {
	r := newScopeRig(t)
	if !r.searchSees(t, "fay") || !r.byIDSees(t, "fay") {
		t.Fatal("the finance reader must see the passage both ways, or the test means nothing")
	}
	if r.searchSees(t, "sam") {
		t.Fatal("the sales person's search returned the finance passage")
	}
	if r.byIDSees(t, "sam") {
		t.Fatal("the sales person's by-id read returned the finance passage")
	}
}

// ENGINE-REQ-44: A memory read shall return only what the reader's scope
// allows, on the search path and on the by-id path alike.
//
// Given a kernel code path that reads memory without a scope
// When the read runs
// Then it fails with ErrScopeMissing
//
// Real path: the kernel memory stack's reader (MemoryStack.Reader) over
// pgvector, read by id and by search with no predicate in the context or the
// options.
//
// Scenario: ENGINE-REQ-44 Read without scope fails closed
func TestPg_ReadWithoutScopeFailsClosed(t *testing.T) {
	r := newScopeRig(t)
	ctx := context.Background()
	doc, err := r.mem.Reader().GetByID(ctx, r.chunkID)
	if !errors.Is(err, authz.ErrScopeMissing) {
		t.Fatalf("by-id read without a scope: err %v, want ErrScopeMissing", err)
	}
	if doc != nil {
		t.Fatal("by-id read without a scope returned the passage")
	}
	if _, err := r.mem.Reader().Search(ctx, make([]float32, 8), domain.SearchOptions{TopK: 5}); !errors.Is(err, authz.ErrScopeMissing) {
		t.Fatalf("search without a scope: err %v, want ErrScopeMissing", err)
	}
}
