package knowledgecommit

// Acceptance tests of ADR-0166 (operations brain domain knowledge, revision 2,
// accepted rev 2303) owned by the knowledge-commit bridge — written before the
// feature code (M5-T1, ENG-2375; working procedure: tests written and agreed before
// code). Each test's name carries its acceptance-test ID.
//
// Where the rest is: the premium halves and every other ID in cambrian-premium
// domainknowledge/acceptance_adr0166_test.go; F1, S1, B1 as harness entries in
// cambrian-benchmarks tests/test_opsbrain_domainknowledge_acceptance.py.
//
// I1 and X2 pass since M5-T2 (ENG-2386): span citations on knowledge items and
// the atomic batch commit (batch.go). The Postgres half of both is
// TestPg_A6_BatchCommitThroughTheStore (batch_pg_test.go).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// I1 (core half) Confirmation runs through the knowledge-commit bridge: an agent
// Proposes candidates (each citing one or more spans — evidence id + sheet!range);
// one review per knowledge set raises ONE hub approval carrying every item's keep /
// fix / reject decision; the handler applies it atomically (all items or none), each
// committed item asserted by the reviewer and traceable individually; an agent's
// commit is refused (D2, D3) [1, 12].
func TestA6_I1_BatchCommitOneApprovalAtomic(t *testing.T) {
	ctx := context.Background()
	f := newBatchFixture(t)
	ids := f.proposeSet(t, 5)
	ap, err := f.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-1", ids, keep, fix, reject, keep, keep), "the PFMEA review")
	if err != nil {
		t.Fatal(err)
	}
	if f.hub.count() != 1 || ap.Kind != domain.ApprovalKindKnowledgeCommit || !strings.HasPrefix(ap.Object, domain.KnowledgeBatchIDPrefix) ||
		!strings.Contains(ap.ArgsPreview, "3 keep, 1 fix, 1 reject") {
		t.Fatalf("one approval for the whole set: raised %d, %+v", f.hub.count(), ap)
	}
	if len(f.store.commits()) != 0 {
		t.Fatal("nothing commits before the person answers")
	}
	// The agent cannot answer the review (the self rule names alice).
	if _, err := f.hub.Answer(ctx, ap.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: scout}}); !errors.Is(err, domain.ErrApprovalNotAddressee) {
		t.Fatalf("an agent answering the review: %v", err)
	}
	if _, err := f.hub.Answer(ctx, ap.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}}); err != nil {
		t.Fatal(err)
	}
	cs := commitsBy(f.store.commits())
	if len(cs) != 4 {
		t.Fatalf("committed %d items, want the 4 kept or fixed", len(cs))
	}
	if _, ok := cs["case/3"]; ok {
		t.Fatal("the rejected candidate was committed")
	}
	for i, e := range []string{"case/1", "case/2", "case/4", "case/5"} {
		c := cs[e]
		cand, _ := f.store.GetItem(ctx, ids[map[int]int{0: 0, 1: 1, 2: 3, 3: 4}[i]])
		want := string(cand.ID)
		if e == "case/2" {
			want += ":fixed"
		}
		if c.AssertedBy != "user:alice" || refSuffix(c, ap.ID) != want {
			t.Errorf("%s: asserted by %s, source ref %q; want the reviewer and %q (traceable to its candidate)", e, c.AssertedBy, c.SourceRef, want)
		}
		if len(c.Citations) != len(cand.Citations) || c.Citations[0] != cand.Citations[0] || c.EvidenceID != cand.EvidenceID {
			t.Errorf("%s: citations %+v, want the candidate's %+v unchanged", e, c.Citations, cand.Citations)
		}
	}
	if cs["case/2"].Values[0].Text != "closed" || cs["case/1"].Values[0].Text != "open" {
		t.Fatalf("a fix commits the amended values, a keep the candidate's: %+v / %+v", cs["case/2"].Values, cs["case/1"].Values)
	}
	b, _ := f.store.GetBatch(ctx, ap.Object)
	if b.State != domain.KnowledgeBatchApplied || b.Detail != "3 kept, 1 fixed, 1 rejected" || b.ApprovalID != ap.ID {
		t.Fatalf("batch record = %+v", b)
	}
	// Re-running the handler is a replay.
	it, _ := f.hub.Get(ctx, ap.ID)
	if err := f.svc.Apply(ctx, it); err != nil || len(f.store.commits()) != 4 {
		t.Fatalf("re-run: %v, commits=%d", err, len(f.store.commits()))
	}

	// Atomic: when one item cannot be written, none is.
	g := newBatchFixture(t)
	gids := g.proposeSet(t, 5)
	g.store.failOn = func(it domain.KnowledgeItem) error {
		if it.EntityID == "case/4" {
			return errors.New("store refused case/4")
		}
		return nil
	}
	gap, err := g.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-2", gids, keep, fix, reject, keep, keep), "")
	if err != nil {
		t.Fatal(err)
	}
	answered, err := g.hub.Answer(ctx, gap.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(g.store.commits()); n != 0 {
		t.Fatalf("a batch with one failing item committed %d items", n)
	}
	if it, _ := g.hub.Get(ctx, answered.ID); !strings.Contains(it.Detail, "store refused case/4") {
		t.Fatalf("the approval records the failure: %q", it.Detail)
	}

	// An agent's answer commits nothing even when it reaches the handler.
	h := newBatchFixture(t)
	hids := h.proposeSet(t, 1)
	hap, err := h.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-3", hids, keep), "")
	if err != nil {
		t.Fatal(err)
	}
	it, _ = h.hub.Get(ctx, hap.ID)
	it.State, it.ResolvedBy = domain.ApprovalApproved, "agent:scout"
	if err := h.svc.Apply(ctx, it); err == nil || len(h.store.commits()) != 0 {
		t.Fatalf("an agent-answered review: %v, commits=%d", err, len(h.store.commits()))
	}
}

// X2 (core half) A review submitted while another review of the same set is
// pending, or a partial batch that fails on one item: the batch applies atomically
// or not at all, the second reviewer is told, nothing is lost (D3) [12].
func TestA6_X2_ConcurrentReviewAndPartialFailure(t *testing.T) {
	ctx := context.Background()
	f := newBatchFixture(t)
	ids := f.proposeSet(t, 5)
	// (a) Two reviews of one set at once: one approval, the other told.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	aps := make([]domain.ApprovalItem, 2)
	for i, acts := range [][]domain.KnowledgeCommitAction{{keep, keep, keep, keep, keep}, {reject, keep, keep, keep, keep}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			aps[i], errs[i] = f.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-x", ids, acts...), "")
		}()
	}
	wg.Wait()
	ok, refused := 0, 0
	var won domain.ApprovalItem
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
			won = aps[i]
		case errors.Is(err, domain.ErrKnowledgeBatchPending):
			refused++
		default:
			t.Fatalf("review %d: %v", i, err)
		}
	}
	if ok != 1 || refused != 1 || f.hub.count() != 1 {
		t.Fatalf("two concurrent reviews: %d accepted, %d refused, %d approvals; want 1, 1, 1", ok, refused, f.hub.count())
	}
	// A later reviewer is told which review is pending.
	if _, err := f.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-x", ids, keep, keep, keep, keep, reject), ""); !errors.Is(err, domain.ErrKnowledgeBatchPending) ||
		!strings.Contains(err.Error(), won.ID) {
		t.Fatalf("the second reviewer is told: %v (pending %s)", err, won.ID)
	}

	// (b) The 3rd of 5 items fails at apply: nothing committed, the candidates
	// stay proposed, the set can be reviewed again and then commits.
	f.store.failOn = func(it domain.KnowledgeItem) error {
		if it.EntityID == "case/3" {
			return errors.New("case/3 failed validation")
		}
		return nil
	}
	if _, err := f.hub.Answer(ctx, won.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.store.commits()); n != 0 {
		t.Fatalf("a partial batch committed %d items", n)
	}
	b, _ := f.store.GetBatch(ctx, won.Object)
	if b.State != domain.KnowledgeBatchFailed || !strings.Contains(b.Detail, "case/3") {
		t.Fatalf("the failed batch is recorded: %+v", b)
	}
	for _, id := range ids {
		if c, err := f.store.GetItem(ctx, id); err != nil || c.AssertedBy != "agent:scout" {
			t.Fatalf("candidate %s lost: %+v %v", id, c, err)
		}
	}
	f.store.failOn = nil
	again, err := f.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-x", ids, keep, keep, reject, keep, keep), "second review")
	if err != nil {
		t.Fatalf("after a failed apply the set takes a new review: %v", err)
	}
	if _, err := f.hub.Answer(ctx, again.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.store.commits()); n != 4 {
		t.Fatalf("the second review committed %d items, want 4", n)
	}
}
