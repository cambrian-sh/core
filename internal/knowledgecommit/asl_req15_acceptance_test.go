package knowledgecommit

import (
	"context"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// resolveCase resolves the current value of case/1 over every item the
// store holds, with the kind's declared authority, the way the Postgres
// knowledge store computes the current resolution a substrate query reads.
func resolveCase(t *testing.T, f fixture) *domain.KnowledgeItem {
	t.Helper()
	spec, ok := f.store.reg.Spec("case")
	if !ok {
		t.Fatal("kind case is not declared")
	}
	auth, ok := f.store.reg.Authority(spec.Policy)
	if !ok {
		t.Fatalf("no authority for policy %q", spec.Policy)
	}
	f.store.mu.Lock()
	var items []domain.KnowledgeItem
	for _, it := range f.store.items {
		if it.Kind == "case" && it.EntityID == "case/1" {
			items = append(items, it)
		}
	}
	f.store.mu.Unlock()
	if ka, ok := auth.(domain.KindAwareAuthority); ok {
		w, _ := ka.ResolveKind(spec, items)
		return w
	}
	w, _ := auth.Resolve(items)
	return w
}

// Given a study proposes a knowledge item
// When nobody has approved it
// Then a query of the substrate does not return the item
// The study agent proposes "case/1 status closed" through the real
// knowledge-commit service and asks for a commit. While the approval waits
// the store holds the agent's candidate, and the kind's authority resolves
// no current value from it. Only after the addressed person approves does
// the value resolve, as the person's commit.
//
// Scenario: ASL-REQ-15 Proposal waits for a person
func TestAcceptance_AslReq15_ProposalWaitsForAPerson(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	study := domain.AgentPrincipal("study-designer")
	res, err := f.svc.Propose(ctx, study, alice, closeProposal(), true, "study s1 proposes closing the case")
	if err != nil || res.ApprovalID == "" || res.ApprovalState != domain.ApprovalPending {
		t.Fatalf("propose: %+v %v", res, err)
	}
	if cand, err := f.store.GetItem(ctx, res.CandidateID); err != nil || cand.AssertedBy != study.String() {
		t.Fatalf("the candidate is not stored as the study's proposal: %+v %v", cand, err)
	}
	if w := resolveCase(t, f); w != nil {
		t.Fatalf("an unapproved proposal resolves as the current value: %+v", w)
	}

	*f.now = f.now.Add(time.Minute)
	if _, err := f.hub.Answer(ctx, res.ApprovalID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}}); err != nil {
		t.Fatal(err)
	}
	w := resolveCase(t, f)
	if w == nil || w.AssertedBy != alice.String() || len(w.Values) != 1 || w.Values[0].Text != "closed" {
		t.Fatalf("after the person's approval the value is %+v, want alice's commit of closed", w)
	}
}
