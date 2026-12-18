package memory

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// failingTripletsStore fails the graph walk, as a down chunk_triplets table does.
type failingTripletsStore struct{ *fakeChunkTripletsStore }

func (failingTripletsStore) ForChunks(context.Context, []string) (map[string][]domain.ChunkTriplet, error) {
	return nil, errors.New("chunk_triplets unavailable")
}

// CAMBR-DF203: a failed graph expansion keeps the seeds and is reported on the
// search's stage report, as a failed rerank is.
func TestKGExpand_FailedWalkKeepsSeedsAndReportsTheSkip(t *testing.T) {
	t.Parallel()
	ctx, report := domain.WithRetrievalStageReport(context.Background())
	seeds := []domain.SearchResult{{Document: domain.Document{ID: "seed-1", Text: "s"}, Score: 0.9}}
	got := kgExpand(ctx, seeds, failingTripletsStore{newFakeChunkTripletsStore()}, fakeVectorSearch{}, nil,
		&domain.TagPredicate{Bypass: true}, kgExpandOpts{Hops: 1, MaxExpanded: 10, MaxEntities: 10})
	if len(got) != 1 || got[0].Document.ID != "seed-1" {
		t.Fatalf("a failed expansion must keep the seeds, got %+v", got)
	}
	if !slices.Equal(report.SkippedStages(), []string{domain.RetrievalStageGraphExpansion}) {
		t.Fatalf("skipped stages = %v, want [graph_expansion]", report.SkippedStages())
	}
}

// A working rerank reports nothing; a search with no report on ctx still fails soft.
func TestStageBRerank_SuccessReportsNoSkipAndNoReportIsSafe(t *testing.T) {
	t.Parallel()
	q := &QueryService{}
	q.EnableReranker(&fakeReranker{scoreByText: map[string]float64{"alpha": 0.1, "bravo": 0.9}}, 0, 0.5)
	ctx, report := domain.WithRetrievalStageReport(context.Background())
	q.applyStageBRerank(ctx, "q", []domain.SearchResult{res("a", "alpha", 0.8), res("b", "bravo", 0.6)})
	if s := report.SkippedStages(); len(s) != 0 {
		t.Fatalf("a working rerank reported skips: %v", s)
	}
	q.EnableReranker(&fakeReranker{err: errors.New("down")}, 0, 0.5)
	if out := q.applyStageBRerank(context.Background(), "q", []domain.SearchResult{res("a", "alpha", 0.8)}); len(out) != 1 {
		t.Fatalf("no report on ctx must not change the fail-soft answer: %+v", out)
	}
}
