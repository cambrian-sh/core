package memory

import (
	"context"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/evidence"
)

// orderedEvidence records how many chunks were saved when capture ran, and can fail.
type orderedEvidence struct {
	store  *captureAllStore
	fail   bool
	calls  int
	before int
}

func (o *orderedEvidence) Ingest(context.Context, evidence.Raw) (domain.EvidenceID, bool, error) {
	o.calls++
	o.before = len(o.store.snapshot())
	if o.fail {
		return "", false, errors.New("evidence store down")
	}
	return "ev-batch", true, nil
}

// CAMBR-DF201: the batch lane (/v1/ingest, plugins) keeps evidence before chunks,
// as ProcessSync does (ADR-0105 D2).
func TestProcessBatchDoc_CapturesEvidenceBeforeChunks(t *testing.T) {
	t.Parallel()
	store := &captureAllStore{}
	im := newCaptureIngestManager(t, nil)
	im.structureParser, im.structureStore = nil, nil
	im.agent.Manager.Store = store
	ev := &orderedEvidence{store: store}
	im.SetEvidenceCapture(ev)
	im.processBatchDoc(context.Background(), domain.ExternalDocument{SourceURI: "https://x/ok", SourceType: "web", Title: "ok", Body: "the build passed"})
	if ev.calls != 1 {
		t.Fatalf("evidence capture ran %d times, want 1", ev.calls)
	}
	if ev.before != 0 {
		t.Errorf("%d chunks were saved before the evidence", ev.before)
	}
	if len(store.snapshot()) == 0 {
		t.Error("a good queued document stored nothing")
	}
}

// A failed capture drops the queued document with nothing derived behind it.
func TestProcessBatchDoc_FailedEvidenceWritesNothing(t *testing.T) {
	t.Parallel()
	store := &captureAllStore{}
	im := newCaptureIngestManager(t, nil)
	im.structureParser, im.structureStore = nil, nil
	im.agent.Manager.Store = store
	im.SetEvidenceCapture(&orderedEvidence{store: store, fail: true})
	im.processBatchDoc(context.Background(), domain.ExternalDocument{SourceURI: "https://x/ok", SourceType: "web", Title: "ok", Body: "the build passed"})
	if got := len(store.snapshot()); got != 0 {
		t.Errorf("%d chunks saved although evidence capture failed", got)
	}
}
