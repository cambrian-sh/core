package evidence

import (
	"context"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// A store that cannot open a batch transaction is answered with
// ErrBatchUnsupported, so the caller falls back to per-delivery Ingest instead
// of losing the page (ENG-2414).
func TestIngestBatch_StoreWithoutTransactionsIsRefused(t *testing.T) {
	ing, err := NewIngestor(newFakeBlobs(), newFakeStore())
	if err != nil {
		t.Fatal(err)
	}
	if ing.CanBatch() {
		t.Fatal("the fake store offers no transaction; CanBatch must say so")
	}
	called := false
	err = ing.IngestBatch(context.Background(), func(context.Context, domain.EvidenceBatch) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrBatchUnsupported) || called {
		t.Fatalf("want ErrBatchUnsupported without running the batch, got %v (ran=%v)", err, called)
	}
}
