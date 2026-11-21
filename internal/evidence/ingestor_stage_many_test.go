package evidence

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2480: StageMany stages a page of bodies with ONE content-store batch call
// when the store can batch, answering exactly the CIDs Stage would.

// batchBlobs is fakeBlobs with the domain.ContentBatchPutter capability.
type batchBlobs struct {
	*fakeBlobs
	putManyCalls int
	putManyErr   error
	items        []domain.ContentPut
}

func (b *batchBlobs) PutMany(ctx context.Context, items []domain.ContentPut) ([]domain.CID, error) {
	b.putManyCalls++
	if b.putManyErr != nil {
		return nil, b.putManyErr
	}
	b.items = append(b.items, items...)
	cids := make([]domain.CID, len(items))
	saved := b.fakeBlobs.putCalls
	for i, it := range items {
		cid, err := b.fakeBlobs.Put(ctx, it.Data, it.NodeType, it.Labels, it.Snippet)
		if err != nil {
			return nil, err
		}
		cids[i] = cid
	}
	b.fakeBlobs.putCalls = saved // count only Put calls made by the ingestor
	return cids, nil
}

func pageBodies() [][]byte {
	return [][]byte{[]byte(`{"id":1}`), []byte(`{"id":2}`), []byte(`{"id":1}`), {0xff, 0xfe}}
}

func TestStageMany_OneBatchCallSameCIDsAsStage(t *testing.T) {
	ctx := context.Background()
	single := mustIngestor(t, newFakeBlobs(), newFakeStore())
	bodies := pageBodies()
	want := make([]domain.CID, len(bodies))
	for i, b := range bodies {
		cid, err := single.Stage(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		want[i] = cid
	}

	bb := &batchBlobs{fakeBlobs: newFakeBlobs()}
	ing := mustIngestor(t, bb, newFakeStore())
	got, err := ing.StageMany(ctx, bodies)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("StageMany CIDs %v, Stage CIDs %v", got, want)
	}
	if bb.putManyCalls != 1 || bb.putCalls != 0 {
		t.Fatalf("PutMany calls %d (want 1), Put calls %d (want 0)", bb.putManyCalls, bb.putCalls)
	}
	// The node shape Stage writes: evidence type and the same snippet.
	for i, it := range bb.items {
		if it.NodeType != contentNodeType || it.Snippet != snippet(bodies[i]) {
			t.Fatalf("item %d staged as %q / %q, want Stage's shape", i, it.NodeType, it.Snippet)
		}
	}
}

func TestStageMany_FallsBackToStagePerBody(t *testing.T) {
	blobs := newFakeBlobs()
	ing := mustIngestor(t, blobs, newFakeStore())
	cids, err := ing.StageMany(context.Background(), pageBodies())
	if err != nil {
		t.Fatal(err)
	}
	if len(cids) != 4 || blobs.putCalls != 4 {
		t.Fatalf("fallback: %d CIDs, %d Put calls, want 4 and 4", len(cids), blobs.putCalls)
	}
}

func TestStageMany_FailureAnswersNoCIDs(t *testing.T) {
	bb := &batchBlobs{fakeBlobs: newFakeBlobs(), putManyErr: errors.New("disk full")}
	ing := mustIngestor(t, bb, newFakeStore())
	cids, err := ing.StageMany(context.Background(), pageBodies())
	if err == nil || cids != nil {
		t.Fatalf("a failed batch must answer an error and no CIDs, got %v, %v", cids, err)
	}
}

func TestStageMany_RefusesAnEmptyBodyBeforeStoringAny(t *testing.T) {
	bb := &batchBlobs{fakeBlobs: newFakeBlobs()}
	ing := mustIngestor(t, bb, newFakeStore())
	if _, err := ing.StageMany(context.Background(), [][]byte{[]byte("a"), nil}); err == nil {
		t.Fatal("an empty body must be refused")
	}
	if bb.putManyCalls != 0 {
		t.Fatal("nothing may be stored for a page with an empty body")
	}
}

func TestStageMany_UnretrievableAfterPutIsAnError(t *testing.T) {
	bb := &batchBlobs{fakeBlobs: newFakeBlobs()}
	bb.hasAbsent = true
	ing := mustIngestor(t, bb, newFakeStore())
	if _, err := ing.StageMany(context.Background(), pageBodies()); err == nil {
		t.Fatal("a CID that does not resolve after the batch must fail the page")
	}
}
