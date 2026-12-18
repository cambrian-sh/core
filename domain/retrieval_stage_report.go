package domain

import (
	"context"
	"slices"
	"sync"
)

// Optional recall stages a RetrievalStageReport names when they fail and the
// recall answers without them (ENGINE-REQ-45, CAMBR-DF203).
const (
	RetrievalStageRerank         = "rerank"
	RetrievalStageGraphExpansion = "graph_expansion"
)

// RetrievalStageReport collects the optional recall stages that failed during one
// search, so the caller can record them (the run ledger's recall entry) instead
// of only the kernel log hearing of it. A search fails soft past such a stage;
// the report is how the skip stays visible. Safe for concurrent use: one search
// may fan out (decomposed sub-questions).
type RetrievalStageReport struct {
	mu      sync.Mutex
	skipped []string
}

type retrievalStageReportKey struct{}

// WithRetrievalStageReport returns ctx carrying a new, empty report, which the
// search below it fills. Same pattern as WithIngestOutcome.
func WithRetrievalStageReport(ctx context.Context) (context.Context, *RetrievalStageReport) {
	r := &RetrievalStageReport{}
	return context.WithValue(ctx, retrievalStageReportKey{}, r), r
}

// NoteSkippedRetrievalStage records on ctx's report that stage was skipped. No
// report on ctx: nothing is recorded (the stage is still logged by its caller).
func NoteSkippedRetrievalStage(ctx context.Context, stage string) {
	r, _ := ctx.Value(retrievalStageReportKey{}).(*RetrievalStageReport)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.skipped, stage) {
		r.skipped = append(r.skipped, stage)
	}
}

// SkippedStages returns the skipped stages, each once, in the order first seen.
func (r *RetrievalStageReport) SkippedStages() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.skipped)
}
