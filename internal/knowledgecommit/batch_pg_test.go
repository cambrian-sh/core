package knowledgecommit

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/ontology"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ADR-0166 I1 and X2 through the real store (ENG-2386): span citations stored
// and read back by the Postgres knowledge store (migration 0086), one batch
// review committed through the approval hub in one transaction, a failing item
// rolling the whole batch back, two concurrent reviews of one set decided by
// the pending index, and an erased cited evidence row taking its items with it
// (ADR-0166 D11).
func TestPg_A6_BatchCommitThroughTheStore(t *testing.T) {
	pool, ctx := pgscratch.Pool(t, "kc_batch_test", pgscratch.Options{Shadow: true,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
	const ns = "kcbatch-test"
	clean := func() {
		bg := context.Background()
		for _, q := range []string{`DELETE FROM resolutions WHERE namespace_id = $1`, `DELETE FROM knowledge_items WHERE namespace_id = $1`,
			`DELETE FROM knowledge_commit_batches WHERE namespace_id = $1`} {
			_, _ = pool.Exec(bg, q, ns) // best-effort cleanup of the test namespace
		}
		_, _ = pool.Exec(bg, `DELETE FROM evidence WHERE namespace_id = $1`, ns) // best-effort, as above
	}
	clean()
	t.Cleanup(clean)
	// The archived source file the spans cite (two evidence rows).
	for _, ev := range []domain.EvidenceID{evFMEA, evFMEA2} {
		if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
			VALUES (evidence_id_key($1), $2, 'pfmea-upload', $1, 'sha256:test', '{}', '{}', now())`, string(ev), ns); err != nil {
			t.Fatal(err)
		}
	}
	kind := domain.KindSpec{
		Kind: "kcbcase", Policy: domain.ResolutionPolicyDesignatedActor, ResolutionScope: domain.ResolutionScopeEntity,
		Designated: &domain.DesignatedActors{ApprovedViaCommit: true},
		Predicates: map[string]domain.ValueSpec{"status": {Type: "text", Enum: []string{"open", "closed"}}},
	}
	onto, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: []domain.KindSpec{kind}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.NewPgKnowledgeStore(pool, onto)
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	hub := domain.NewAddressedHub(domain.AddressedHubConfig{Now: func() time.Time { return now }})
	const evBad domain.EvidenceID = "ev_not-a-uuid" // readable to the bridge's check, refused by the store
	svc, err := New(store, onto, nil, hub, nil, nil, WithEvidence(memEvidence{evFMEA: {ID: evFMEA}, evFMEA2: {ID: evFMEA2}, evBad: {ID: evBad}}))
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return now }

	propose := func(entity string, cites ...domain.Citation) domain.KnowledgeItemID {
		t.Helper()
		res, err := svc.Propose(ctx, scout, alice, Proposal{NamespaceID: ns, Kind: "kcbcase", EntityID: entity,
			Values: []domain.StatementValue{{Predicate: "status", Type: "text", Text: "open"}}, Citations: cites}, false, "")
		if err != nil {
			t.Fatal(err)
		}
		return res.CandidateID
	}
	commits := func() []domain.KnowledgeItem {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT id FROM knowledge_items WHERE namespace_id = $1 AND source_ref LIKE 'knowledge_commit:%' ORDER BY entity_id`, ns)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		var out []domain.KnowledgeItem
		for _, id := range ids {
			it, err := store.GetItem(ctx, domain.KnowledgeItemID(id))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, *it)
		}
		return out
	}
	approve := func(id string) {
		t.Helper()
		now = now.Add(time.Minute)
		if _, err := hub.Answer(ctx, id, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}}); err != nil {
			t.Fatal(err)
		}
	}

	// Citations round-trip through the store, in order.
	c1 := propose("kcbcase/1", domain.Citation{EvidenceID: evFMEA, Span: "PFMEA!B7:B9"}, domain.Citation{EvidenceID: evFMEA2, Span: "Controls!C3"})
	c2 := propose("kcbcase/2", domain.Citation{EvidenceID: evFMEA, Span: "PFMEA!B10"})
	c3 := propose("kcbcase/3", domain.Citation{EvidenceID: evFMEA, Span: "PFMEA!B11"})
	got, err := store.GetItem(ctx, c1)
	if err != nil {
		t.Fatal(err)
	}
	if got.EvidenceID != evFMEA || len(got.Citations) != 2 || got.Citations[0].Span != "PFMEA!B7:B9" || got.Citations[1].EvidenceID != evFMEA2 {
		t.Fatalf("stored citations = %+v (evidence %s)", got.Citations, got.EvidenceID)
	}

	// One review, one approval, committed in one transaction.
	r := BatchReview{NamespaceID: ns, SetID: "pfmea-1", ClassificationFloor: []string{"quality"}, Decisions: []domain.KnowledgeCommitDecision{
		{Candidate: c1, Action: keep},
		{Candidate: c2, Action: fix, Values: []domain.StatementValue{{Predicate: "status", Type: "text", Text: "closed"}}},
		{Candidate: c3, Action: reject},
	}}
	ap, err := svc.RequestBatchCommit(ctx, scout, alice, r, "")
	if err != nil {
		t.Fatal(err)
	}
	approve(ap.ID)
	cs := commits()
	if len(cs) != 2 {
		t.Fatalf("committed %d items, want the kept and the fixed one", len(cs))
	}
	if cs[0].EntityID != "kcbcase/1" || cs[0].AssertedBy != "user:alice" || cs[0].SourceRef != domain.KnowledgeCommitSourceRefPrefix+ap.ID+":"+string(c1) ||
		len(cs[0].Citations) != 2 || cs[0].Citations[1].Span != "Controls!C3" {
		t.Fatalf("the kept item = %+v", cs[0])
	}
	if cs[1].EntityID != "kcbcase/2" || cs[1].Values[0].Text != "closed" || cs[1].SourceRef != domain.KnowledgeCommitSourceRefPrefix+ap.ID+":"+string(c2)+":fixed" {
		t.Fatalf("the fixed item = %+v", cs[1])
	}
	// ENGINE-REQ-50 (CAMBR-DF206): the proposing agent round-trips through the store
	// beside the approving person.
	for _, c := range cs {
		if c.ProposedBy != scout.String() || c.AssertedBy != alice.String() {
			t.Fatalf("%s: proposed by %q, asserted by %q; want %s and %s", c.EntityID, c.ProposedBy, c.AssertedBy, scout, alice)
		}
	}
	if got, err := store.GetItem(ctx, c1); err != nil || got.ProposedBy != "" {
		t.Fatalf("a candidate is asserted directly and names no proposer: %+v %v", got, err)
	}
	for _, c := range cs {
		tags := append([]string(nil), c.Classification...)
		sort.Strings(tags)
		if i := sort.SearchStrings(tags, "quality"); i == len(tags) || tags[i] != "quality" {
			t.Fatalf("%s: the batch's classification floor is not on the committed item: %v", c.EntityID, c.Classification)
		}
	}
	b, err := store.GetBatch(ctx, ap.Object)
	if err != nil || b.State != domain.KnowledgeBatchApplied || b.ApprovalID != ap.ID {
		t.Fatalf("batch record = %+v %v", b, err)
	}
	// ENG-2389: the applied review is found by its candidates; a second review
	// of a decided candidate is refused and told who answered and when.
	if got, err := store.AppliedBatchFor(ctx, ns, "pfmea-1", c3); err != nil || got == nil || got.ID != b.ID {
		t.Fatalf("applied batch for a rejected candidate = %+v %v", got, err)
	}
	if got, err := store.AppliedBatchFor(ctx, ns, "pfmea-other", c1); err != nil || got != nil {
		t.Fatalf("applied batch of another set = %+v %v", got, err)
	}
	var reviewed *domain.KnowledgeSetReviewedError
	if _, err := svc.RequestBatchCommit(ctx, scout, alice, BatchReview{NamespaceID: ns, SetID: "pfmea-1",
		Decisions: []domain.KnowledgeCommitDecision{{Candidate: c1, Action: reject}}}, ""); !errors.As(err, &reviewed) || reviewed.ReviewedBy != "user:alice" {
		t.Fatalf("a second review of a decided candidate: %v", err)
	}

	// Atomic: the fix of the 2nd item cites evidence the store refuses — the
	// 1st item, written first in the same transaction, is rolled back too.
	d1 := propose("kcbcase/4", domain.Citation{EvidenceID: evFMEA, Span: "PFMEA!B12"})
	d2 := propose("kcbcase/5", domain.Citation{EvidenceID: evFMEA, Span: "PFMEA!B13"})
	ap2, err := svc.RequestBatchCommit(ctx, scout, alice, BatchReview{NamespaceID: ns, SetID: "pfmea-2", Decisions: []domain.KnowledgeCommitDecision{
		{Candidate: d1, Action: keep},
		{Candidate: d2, Action: fix, Values: []domain.StatementValue{{Predicate: "status", Type: "text", Text: "closed"}},
			Citations: []domain.Citation{{EvidenceID: evBad, Span: "X1"}}},
	}}, "")
	if err != nil {
		t.Fatal(err)
	}
	approve(ap2.ID)
	if n := len(commits()); n != 2 {
		t.Fatalf("a batch with a failing item committed something: %d commits, want the first batch's 2", n)
	}
	if b2, _ := store.GetBatch(ctx, ap2.Object); b2 == nil || b2.State != domain.KnowledgeBatchFailed {
		t.Fatalf("the failed batch is recorded as failed: %+v", b2)
	}

	// Two concurrent reviews of one set: the pending index lets one through.
	e1 := propose("kcbcase/6", domain.Citation{EvidenceID: evFMEA, Span: "PFMEA!B14"})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, act := range []domain.KnowledgeCommitAction{keep, reject} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = svc.RequestBatchCommit(ctx, scout, alice, BatchReview{NamespaceID: ns, SetID: "pfmea-3",
				Decisions: []domain.KnowledgeCommitDecision{{Candidate: e1, Action: act}}}, fmt.Sprint(i))
		}()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("exactly one of two concurrent reviews is accepted: %v / %v", errs[0], errs[1])
	}
	for _, err := range errs {
		if err != nil && !errors.Is(err, domain.ErrKnowledgeBatchPending) {
			t.Fatalf("the refused review is told a review is pending: %v", err)
		}
	}

	// ADR-0166 D11: erasing an evidence row cited by a span (not the item's
	// primary evidence) erases the items that cite it.
	n, err := store.EraseItems(ctx, ns, "kcbcase", domain.KnowledgeErasure{EvidenceIDs: []string{string(evFMEA2)}})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 { // the candidate c1 and its commit
		t.Fatalf("erasing the cited evidence erased %d items, want the candidate and the commit citing it", n)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM knowledge_item_citations c JOIN knowledge_items k ON k.id = c.item_id
		WHERE k.namespace_id = $1 AND c.evidence_id = evidence_id_key($2)`, ns, string(evFMEA2)).Scan(&left); err != nil || left != 0 {
		t.Fatalf("citations of the erased evidence left: %d %v", left, err)
	}
}
