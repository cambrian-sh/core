package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/memory"
)

// recordingHead is a plugin graph head that records each pipeline run it starts
// and, when armed, hands the document on to ingestion.
type recordingHead struct {
	armed bool
	mu    sync.Mutex
	runs  []string
}

func (h *recordingHead) RouteDocument(ctx context.Context, doc domain.ExternalDocument, ingest domain.DocumentIngestFunc) (bool, bool) {
	if !h.armed {
		return false, false
	}
	h.mu.Lock()
	h.runs = append(h.runs, doc.SourceURI)
	h.mu.Unlock()
	return true, ingest(ctx, doc)
}

// ENGINE-REQ-4: Each arrival of data at an entry point shall start a pipeline
// of the one pipeline registry.
//
// Given a webhook entry point and a pipeline armed for it
// When a document arrives on /v1/ingest
// Then one pipeline run starts for it
// And memory gets the document only through that run
//
// Real path: the /v1/ingest receiver with the ingest function the kernel wires
// in start_services.go (documentHead over the registered document router),
// reached over HTTP with the ingest token.
//
// Scenario: ENGINE-REQ-4 Every arrival starts a pipeline
// CAMBR-DF79: a document posted to /v1/ingest went to memory without a pipeline run
func TestAcceptance_EngineReq4_WebhookDocumentStartsOnePipelineRun(t *testing.T) {
	t.Parallel()
	for _, armed := range []bool{true, false} {
		head := &recordingHead{armed: armed}
		var holder atomic.Pointer[domain.DocumentRouter]
		var r domain.DocumentRouter = head
		holder.Store(&r)
		var ingested []string
		var mu sync.Mutex
		ingest := func(_ context.Context, doc domain.ExternalDocument) bool {
			mu.Lock()
			defer mu.Unlock()
			ingested = append(ingested, doc.SourceURI)
			return true
		}
		srv := httptest.NewServer(memory.NewWebhookReceiver("tok", documentHead(&holder, ingest)))
		req, _ := http.NewRequest(http.MethodPost, srv.URL,
			strings.NewReader(`{"SourceURI":"doc-1","Body":"The supplier audit is due in March."}`))
		req.Header.Set("X-Ingest-Token", "tok")
		resp, err := http.DefaultClient.Do(req)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("armed=%v: status %d", armed, resp.StatusCode)
		}
		if len(ingested) != 1 || ingested[0] != "doc-1" {
			t.Fatalf("armed=%v: memory got %v, want the document once", armed, ingested)
		}
		if armed && len(head.runs) != 1 {
			t.Fatalf("the armed pipeline started %d runs for one document, want 1", len(head.runs))
		}
	}
}
