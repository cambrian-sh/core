package memory

// CAMBR-DF203: a skipped rerank is logged but never noted in the run ledger.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENGINE-REQ-45: recall shall still answer when an optional stage (rerank,
// graph expansion) fails, and shall record which stage failed.
//
// Given the reranker agent is not running
// When an agent searches memory
// Then it gets results from the dense and lexical stages
// And the run ledger notes the skipped rerank
//
// Scenario: ENGINE-REQ-45 Reranker down, recall answers
func TestAcceptance_RerankerDownRecallAnswersAndNotesTheSkip(t *testing.T) {
	q := &QueryService{}
	q.EnableReranker(&fakeReranker{err: errors.New("reranker agent not running")}, 0, 0.5)
	ctx, report := domain.WithRetrievalStageReport(context.Background())

	in := []domain.SearchResult{res("a", "alpha", 0.8), res("b", "bravo", 0.6)}
	out := q.applyStageBRerank(ctx, "q", in)
	if len(out) != 2 || out[0].Document.ID != "a" {
		t.Fatalf("recall must answer in Stage-A order, got %+v", out)
	}
	if !slices.Contains(report.SkippedStages(), "rerank") {
		t.Fatalf("the skipped rerank was not reported: %v", report.SkippedStages())
	}
}
