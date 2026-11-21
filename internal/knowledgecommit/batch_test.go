package knowledgecommit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// memBatchStore is memStore with the batch half: batch records with one pending
// review per set, and an all-or-nothing PutItems whose failOn can refuse an item
// (the failure an apply must roll back).
type memBatchStore struct {
	*memStore
	bmu     sync.Mutex
	batches map[string]*domain.KnowledgeCommitBatch
	failOn  func(domain.KnowledgeItem) error
}

func (m *memBatchStore) PutItems(ctx context.Context, items []domain.KnowledgeItem) ([]domain.KnowledgeItemID, error) {
	m.mu.Lock()
	for i, it := range items {
		if err := m.reg.ValidateValues(it.Kind, it.Values); err != nil {
			m.mu.Unlock()
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		if m.failOn != nil {
			if err := m.failOn(it); err != nil {
				m.mu.Unlock()
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
		}
	}
	m.mu.Unlock()
	ids := make([]domain.KnowledgeItemID, len(items))
	for i, it := range items {
		id, _, err := m.PutItem(ctx, it)
		if err != nil {
			return nil, err
		}
		ids[i] = id
	}
	return ids, nil
}

func (m *memBatchStore) OpenBatch(_ context.Context, b domain.KnowledgeCommitBatch) error {
	m.bmu.Lock()
	defer m.bmu.Unlock()
	for _, x := range m.batches {
		if x.NamespaceID == b.NamespaceID && x.SetID == b.SetID && x.State == domain.KnowledgeBatchPending {
			return &domain.KnowledgeBatchPendingError{Pending: *x}
		}
	}
	if x, ok := m.batches[b.ID]; ok {
		return &domain.KnowledgeBatchPendingError{Pending: *x}
	}
	b.State = domain.KnowledgeBatchPending
	m.batches[b.ID] = &b
	return nil
}

func (m *memBatchStore) SetBatchApproval(_ context.Context, id, approvalID string) error {
	m.bmu.Lock()
	defer m.bmu.Unlock()
	if b, ok := m.batches[id]; ok && b.State == domain.KnowledgeBatchPending {
		b.ApprovalID = approvalID
	}
	return nil
}

func (m *memBatchStore) GetBatch(_ context.Context, id string) (*domain.KnowledgeCommitBatch, error) {
	m.bmu.Lock()
	defer m.bmu.Unlock()
	b, ok := m.batches[id]
	if !ok {
		return nil, errors.New("no batch")
	}
	cp := *b
	return &cp, nil
}

func (m *memBatchStore) CloseBatch(_ context.Context, id, state, detail string) error {
	m.bmu.Lock()
	defer m.bmu.Unlock()
	if b, ok := m.batches[id]; ok && b.State == domain.KnowledgeBatchPending {
		b.State, b.Detail = state, detail
	}
	return nil
}

func (m *memBatchStore) AppliedBatchFor(_ context.Context, ns, set string, candidate domain.KnowledgeItemID) (*domain.KnowledgeCommitBatch, error) {
	m.bmu.Lock()
	defer m.bmu.Unlock()
	for _, b := range m.batches {
		if b.NamespaceID != ns || b.SetID != set || b.State != domain.KnowledgeBatchApplied {
			continue
		}
		for _, d := range b.Decisions {
			if d.Candidate == candidate {
				cp := *b
				return &cp, nil
			}
		}
	}
	return nil, nil
}

// countingHub counts raised approvals.
type countingHub struct {
	*domain.AddressedHub
	mu     sync.Mutex
	raised int
}

func (h *countingHub) Raise(ctx context.Context, req domain.ApprovalRequest) (domain.ApprovalItem, error) {
	h.mu.Lock()
	h.raised++
	h.mu.Unlock()
	return h.AddressedHub.Raise(ctx, req)
}

func (h *countingHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.raised
}

type batchFixture struct {
	svc   *Service
	store *memBatchStore
	hub   *countingHub
	now   *time.Time
}

const (
	evFMEA  domain.EvidenceID = "ev_11111111-1111-4111-8111-111111111111"
	evFMEA2 domain.EvidenceID = "ev_22222222-2222-4222-8222-222222222222"
	evHid   domain.EvidenceID = "ev_33333333-3333-4333-8333-333333333333"
)

func newBatchFixture(t *testing.T) batchFixture {
	t.Helper()
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	clock := &now
	hub := &countingHub{AddressedHub: domain.NewAddressedHub(domain.AddressedHubConfig{Now: func() time.Time { return *clock }})}
	reg := testRegistry(t)
	store := &memBatchStore{memStore: &memStore{reg: reg}, batches: map[string]*domain.KnowledgeCommitBatch{}}
	ev := memEvidence{evFMEA: {ID: evFMEA}, evFMEA2: {ID: evFMEA2}}
	svc, err := New(store, reg, nil, hub, nil, nil, WithEvidence(ev))
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return *clock }
	return batchFixture{svc: svc, store: store, hub: hub, now: clock}
}

// proposeSet proposes n case candidates, each citing one or two spans.
func (f batchFixture) proposeSet(t *testing.T, n int) []domain.KnowledgeItemID {
	t.Helper()
	var ids []domain.KnowledgeItemID
	for i := 1; i <= n; i++ {
		cites := []domain.Citation{{EvidenceID: evFMEA, Span: fmt.Sprintf("PFMEA!B%d:B%d", 6+i, 8+i)}}
		if i%2 == 0 {
			cites = append(cites, domain.Citation{EvidenceID: evFMEA2, Span: "Controls!C3"})
		}
		res, err := f.svc.Propose(context.Background(), scout, alice, Proposal{Kind: "case", EntityID: fmt.Sprintf("case/%d", i),
			Values: []domain.StatementValue{{Predicate: "status", Type: "text", Text: "open"}}, Citations: cites}, false, "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.CandidateID)
	}
	return ids
}

func review(set string, ids []domain.KnowledgeItemID, actions ...domain.KnowledgeCommitAction) BatchReview {
	r := BatchReview{SetID: set}
	for i, id := range ids {
		d := domain.KnowledgeCommitDecision{Candidate: id, Action: actions[i]}
		if d.Action == domain.KnowledgeCommitFix {
			d.Values = []domain.StatementValue{{Predicate: "status", Type: "text", Text: "closed"}}
		}
		r.Decisions = append(r.Decisions, d)
	}
	return r
}

var (
	keep   = domain.KnowledgeCommitKeep
	fix    = domain.KnowledgeCommitFix
	reject = domain.KnowledgeCommitReject
)

func TestPropose_CitationsAreCheckedAndKept(t *testing.T) {
	f := newBatchFixture(t)
	ctx := context.Background()
	ids := f.proposeSet(t, 2)
	c, _ := f.store.GetItem(ctx, ids[1])
	if c.EvidenceID != evFMEA || len(c.Citations) != 2 || c.Citations[1].Span != "Controls!C3" {
		t.Fatalf("candidate citations = %+v (evidence %s)", c.Citations, c.EvidenceID)
	}
	// A citation of evidence the proposer may not read is refused.
	if _, err := f.svc.Propose(ctx, scout, alice, Proposal{Kind: "case", EntityID: "case/9",
		Values:    []domain.StatementValue{{Predicate: "status", Type: "text", Text: "open"}},
		Citations: []domain.Citation{{EvidenceID: evFMEA, Span: "A1"}, {EvidenceID: evHid, Span: "B2"}}}, false, ""); !errors.Is(err, ErrNotProposable) {
		t.Fatalf("an unreadable citation: %v", err)
	}
	// Citations are part of the proposal's identity: another span is another candidate.
	again, err := f.svc.Propose(ctx, scout, alice, Proposal{Kind: "case", EntityID: "case/1",
		Values:    []domain.StatementValue{{Predicate: "status", Type: "text", Text: "open"}},
		Citations: []domain.Citation{{EvidenceID: evFMEA, Span: "PFMEA!Z1"}}}, false, "")
	if err != nil || !again.Inserted || again.CandidateID == ids[0] {
		t.Fatalf("a different span must be a different candidate: %+v %v", again, err)
	}
}

func TestBatch_RefusesMalformedReviews(t *testing.T) {
	f := newBatchFixture(t)
	ctx := context.Background()
	ids := f.proposeSet(t, 2)
	for name, r := range map[string]BatchReview{
		"no set":         {Decisions: []domain.KnowledgeCommitDecision{{Candidate: ids[0], Action: keep}}},
		"no decisions":   {SetID: "s"},
		"bad action":     {SetID: "s", Decisions: []domain.KnowledgeCommitDecision{{Candidate: ids[0], Action: "maybe"}}},
		"twice":          {SetID: "s", Decisions: []domain.KnowledgeCommitDecision{{Candidate: ids[0], Action: keep}, {Candidate: ids[0], Action: reject}}},
		"fix no values":  {SetID: "s", Decisions: []domain.KnowledgeCommitDecision{{Candidate: ids[0], Action: fix}}},
		"keep w/ values": {SetID: "s", Decisions: []domain.KnowledgeCommitDecision{{Candidate: ids[0], Action: keep, Values: []domain.StatementValue{{Predicate: "status", Type: "text", Text: "closed"}}}}},
		"unknown":        {SetID: "s", Decisions: []domain.KnowledgeCommitDecision{{Candidate: "ki_nope", Action: keep}}},
	} {
		if _, err := f.svc.RequestBatchCommit(ctx, scout, alice, r, ""); !errors.Is(err, ErrNotProposable) {
			t.Errorf("%s: %v, want ErrNotProposable", name, err)
		}
	}
	bad := review("s", ids[:1], fix)
	bad.Decisions[0].Values[0].Text = "maybe"
	if _, err := f.svc.RequestBatchCommit(ctx, scout, alice, bad, ""); !errors.Is(err, domain.ErrKindRefused) {
		t.Errorf("an amended value outside the enum: %v", err)
	}
	if f.hub.count() != 0 {
		t.Fatalf("a refused review raised %d approvals", f.hub.count())
	}
}

func TestBatch_DeniedReviewFreesTheSet(t *testing.T) {
	f := newBatchFixture(t)
	ctx := context.Background()
	ids := f.proposeSet(t, 2)
	ap, err := f.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-d", ids, keep, keep), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.hub.Answer(ctx, ap.ID, domain.ApprovalAnswer{Approved: false, By: domain.Approver{Principal: alice}}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.store.commits()); n != 0 {
		t.Fatalf("a denied review committed %d items", n)
	}
	// The same set can be reviewed again.
	ap2, err := f.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-d", ids, keep, reject), "")
	if err != nil || ap2.ID == ap.ID {
		t.Fatalf("after a denial the set takes a new review: %+v %v", ap2, err)
	}
	// The same review sent again is a replay of its approval.
	ap3, err := f.svc.RequestBatchCommit(ctx, scout, alice, review("fmea-d", ids, keep, reject), "")
	if err != nil || ap3.ID != ap2.ID || f.hub.count() != 2 {
		t.Fatalf("a repeated review is a replay: %+v %v (raised %d)", ap3, err, f.hub.count())
	}
}

func commitsBy(cs []domain.KnowledgeItem) map[string]domain.KnowledgeItem {
	out := map[string]domain.KnowledgeItem{}
	for _, c := range cs {
		out[c.EntityID] = c
	}
	return out
}

func refSuffix(c domain.KnowledgeItem, approval string) string {
	return strings.TrimPrefix(c.SourceRef, domain.KnowledgeCommitSourceRefPrefix+approval+":")
}

// ENG-2389 (ADR-0166 D3): Set values are written over every committed item,
// a reject that carries them is committed as a recorded rejection, and a
// candidate an applied review already decided is refused, naming who answered
// it and when.
func TestBatch_SetValuesAndAlreadyReviewed(t *testing.T) {
	f := newBatchFixture(t)
	ctx := context.Background()
	ids := f.proposeSet(t, 3)
	closed := []domain.StatementValue{{Predicate: "status", Type: "text", Text: "closed"}}
	r := BatchReview{SetID: "fmea-s", Decisions: []domain.KnowledgeCommitDecision{
		{Candidate: ids[0], Action: keep, Set: closed},
		{Candidate: ids[1], Action: reject, Set: closed},
		{Candidate: ids[2], Action: reject},
	}}
	bad := r
	bad.Decisions = []domain.KnowledgeCommitDecision{{Candidate: ids[0], Action: keep, Set: []domain.StatementValue{{Predicate: "status", Type: "text", Text: "maybe"}}}}
	if _, err := f.svc.RequestBatchCommit(ctx, scout, alice, bad, ""); !errors.Is(err, domain.ErrKindRefused) {
		t.Fatalf("a set value outside the enum: %v", err)
	}
	ap, err := f.svc.RequestBatchCommit(ctx, scout, alice, r, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.hub.Answer(ctx, ap.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}}); err != nil {
		t.Fatal(err)
	}
	cs := commitsBy(f.store.commits())
	if len(cs) != 2 {
		t.Fatalf("committed %d items, want the kept one and the recorded rejection", len(cs))
	}
	if c := cs["case/1"]; c.Values[0].Text != "closed" || refSuffix(c, ap.ID) != string(ids[0]) {
		t.Fatalf("kept item = %+v", c)
	}
	if c := cs["case/2"]; c.Values[0].Text != "closed" || refSuffix(c, ap.ID) != string(ids[1])+":rejected" {
		t.Fatalf("recorded rejection = %+v", c)
	}
	// Another review of a decided candidate: told who reviewed it and when.
	_, err = f.svc.RequestBatchCommit(ctx, scout, alice, BatchReview{SetID: "fmea-s",
		Decisions: []domain.KnowledgeCommitDecision{{Candidate: ids[0], Action: reject}}}, "")
	var re *domain.KnowledgeSetReviewedError
	if !errors.As(err, &re) || re.ReviewedBy != "user:alice" || !re.ReviewedAt.Equal(*f.now) || re.Batch.ApprovalID != ap.ID {
		t.Fatalf("a second review of a decided candidate: %v", err)
	}
	if n := len(f.store.commits()); n != 2 {
		t.Fatalf("a refused review committed something: %d", n)
	}
}
