package storage

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cambrian-sh/core/domain"
	bolt "go.etcd.io/bbolt"
)

// ENG-2480: PutMany stages a page of bodies in ONE bbolt write transaction.
// These tests hold it to Put's semantics (same CIDs, bytes, dedup, promotion),
// to all-or-nothing on failure, and to one commit per call.

// commitID is the store's last committed write transaction id: bbolt's meta
// txid, which grows by exactly one per committed write transaction.
func commitID(t *testing.T, cs *BBoltContentStore) int {
	t.Helper()
	var id int
	if err := cs.db.View(func(tx *bolt.Tx) error { id = tx.ID(); return nil }); err != nil {
		t.Fatal(err)
	}
	return id
}

// records returns every stored record keyed by CID, with its blob bytes resolved,
// and the write sequence zeroed (it orders writes, which the two paths make in
// different numbers of transactions but the same order).
func records(t *testing.T, cs *BBoltContentStore) map[domain.CID]domain.ContextNode {
	t.Helper()
	var cids []domain.CID
	if err := cs.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(contentStoreBucket)).ForEach(func(k, _ []byte) error {
			cids = append(cids, domain.CID(k))
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	out := map[domain.CID]domain.ContextNode{}
	for _, c := range cids {
		n, err := cs.Get(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		out[c] = *n
	}
	return out
}

func pageItems() []domain.ContentPut {
	big := bytes.Repeat([]byte("x"), fsSizeThreshold+10) // routed to the filesystem
	return []domain.ContentPut{
		{Data: []byte(`{"id":1}`), NodeType: "evidence", Snippet: `{"id":1}`},
		{Data: []byte(`{"id":2}`), NodeType: "evidence", Labels: []string{"a"}, Snippet: `{"id":2}`},
		{Data: big, NodeType: "evidence"},
		{Data: []byte(`{"id":1}`), NodeType: "evidence", Snippet: `{"id":1}`}, // repeated in the page
		{Data: []byte(`{"id":3}`), NodeType: "evidence", Snippet: `{"id":3}`},
	}
}

func TestContentStore_PutMany_EqualsPerItemPut(t *testing.T) {
	ctx := context.Background()
	perItem, batch := newTestContentStore(t), newTestContentStore(t)
	items := pageItems()

	want := make([]domain.CID, len(items))
	for i, it := range items {
		cid, err := perItem.Put(ctx, it.Data, it.NodeType, it.Labels, it.Snippet)
		if err != nil {
			t.Fatal(err)
		}
		want[i] = cid
	}
	got, err := batch.PutMany(ctx, items)
	if err != nil {
		t.Fatalf("PutMany: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CIDs differ:\n batch    %v\n per-item %v", got, want)
	}
	if got[0] != got[3] {
		t.Fatal("a body repeated in the page must dedup to one CID")
	}
	a, b := records(t, perItem), records(t, batch)
	if len(a) != 4 || !reflect.DeepEqual(a, b) {
		t.Fatalf("stored records differ (per-item %d, batch %d):\n%v\n%v", len(a), len(b), a, b)
	}
	for i, it := range items {
		n, err := batch.Get(ctx, got[i])
		if err != nil || !bytes.Equal(n.Data, it.Data) {
			t.Fatalf("item %d: bytes not readable back (%v)", i, err)
		}
	}
	if _, err := os.Stat(filepath.Join(batch.FsDir, string(got[2]))); err != nil {
		t.Fatalf("the large body must be routed to the filesystem: %v", err)
	}
}

func TestContentStore_PutMany_OneCommitPerPage(t *testing.T) {
	ctx := context.Background()
	cs := newTestContentStore(t)
	items := pageItems()

	before := commitID(t, cs)
	if _, err := cs.PutMany(ctx, items); err != nil {
		t.Fatal(err)
	}
	if d := commitID(t, cs) - before; d != 1 {
		t.Fatalf("PutMany of a %d-item page committed %d write transactions, want 1", len(items), d)
	}

	// The per-item path pays one commit per new body — what ENG-2480 removes.
	other := newTestContentStore(t)
	before = commitID(t, other)
	for _, it := range items {
		if _, err := other.Put(ctx, it.Data, it.NodeType, it.Labels, it.Snippet); err != nil {
			t.Fatal(err)
		}
	}
	if d := commitID(t, other) - before; d != 4 {
		t.Fatalf("per-item Put committed %d write transactions for 4 new bodies, want 4", d)
	}
}

func TestContentStore_PutMany_AllStoredDurableWritesNothing(t *testing.T) {
	ctx := context.Background()
	cs := newTestContentStore(t)
	items := pageItems()
	first, err := cs.PutMany(ctx, items)
	if err != nil {
		t.Fatal(err)
	}
	before := commitID(t, cs)
	again, err := cs.PutMany(ctx, items) // a page re-staged on resume
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, again) {
		t.Fatal("re-staging must answer the same CIDs")
	}
	if d := commitID(t, cs) - before; d != 0 {
		t.Fatalf("re-staging stored durable bodies committed %d write transactions, want 0", d)
	}
	// Put's dedup fast path likewise.
	if _, err := cs.Put(ctx, items[0].Data, "evidence", nil, ""); err != nil {
		t.Fatal(err)
	}
	if d := commitID(t, cs) - before; d != 0 {
		t.Fatalf("a durable dedup Put committed %d write transactions, want 0", d)
	}
}

// A failure before the batch commits stores nothing — not even the items the
// transaction had already written — so a caller that journals only after
// PutMany returned nil journals nothing of a failed page.
func TestContentStore_PutMany_FailureBeforeCommitStoresNothing(t *testing.T) {
	ctx := context.Background()
	cs := newTestContentStore(t)
	// Make the blob directory unusable: the large item's file write fails
	// mid-transaction, after the small item was put in it.
	if err := os.RemoveAll(cs.FsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cs.FsDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	small := domain.ContentPut{Data: []byte(`{"id":"small"}`), NodeType: "evidence"}
	big := domain.ContentPut{Data: bytes.Repeat([]byte("y"), fsSizeThreshold), NodeType: "evidence"}

	before := commitID(t, cs)
	cids, err := cs.PutMany(ctx, []domain.ContentPut{small, big})
	if err == nil {
		t.Fatal("PutMany must fail when a body cannot be written")
	}
	if cids != nil {
		t.Fatalf("a failed PutMany must answer no CIDs, got %v", cids)
	}
	if ok, _ := cs.Has(ctx, computeCID(small.Data)); ok {
		t.Fatal("the small item written before the failure must be rolled back")
	}
	if d := commitID(t, cs) - before; d != 0 {
		t.Fatalf("a failed PutMany committed %d write transactions, want 0", d)
	}
}

func TestContentStore_PutMany_PromotesScratchLikePut(t *testing.T) {
	ctx := context.Background()
	cs := newTestContentStore(t)
	data := []byte("first stored as plan scratch")
	if _, err := cs.Put(ctx, data, domain.NodeTypeToolResult, nil, ""); err != nil {
		t.Fatal(err)
	}
	cids, err := cs.PutMany(ctx, []domain.ContentPut{{Data: data, NodeType: "evidence"}})
	if err != nil {
		t.Fatal(err)
	}
	n, err := cs.Get(ctx, cids[0])
	if err != nil {
		t.Fatal(err)
	}
	if n.Type != "evidence" {
		t.Fatalf("a durable batch write over scratch must promote it, type = %q", n.Type)
	}
	// And GC no longer evicts it.
	if err := cs.GC(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if ok, _ := cs.Has(ctx, cids[0]); !ok {
		t.Fatal("promoted node was evicted by GC")
	}
}

func TestContentStore_PutMany_OwnerFromContextLikePut(t *testing.T) {
	cs := newTestContentStore(t)
	ctx := domain.WithSessionID(context.Background(), "sess-1")
	cids, err := cs.PutMany(ctx, []domain.ContentPut{{Data: []byte("owned"), NodeType: "agent_offload"}})
	if err != nil {
		t.Fatal(err)
	}
	n, err := cs.Get(context.Background(), cids[0])
	if err != nil {
		t.Fatal(err)
	}
	if n.OwnerSession != "sess-1" {
		t.Fatalf("owner = %q, want sess-1", n.OwnerSession)
	}
}
