package knowledgecommit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENGINE-REQ-50: Each committed knowledge item shall carry who asserted it,
// who approved it and the evidence it rests on.
//
// Given an agent proposes "supplier X is a subsidiary of Y" with two evidence ids
// When a domain expert approves it
// Then the committed item names the agent, the expert and the two evidence ids
//
// Real path: the knowledge-commit service (Propose with commit, the approval
// hub's answer, the knowledge_commit handler) and the item it writes to the
// knowledge store.
//
// Scenario: ENGINE-REQ-50 Commit is stamped
// CAMBR-DF206: a committed knowledge item does not name the agent that proposed it
func TestCommit_TheCommittedItemNamesTheAgentTheExpertAndTheEvidence(t *testing.T) {
	f := newBatchFixture(t)
	ctx := context.Background()
	res, err := f.svc.Propose(ctx, scout, alice, Proposal{Kind: "case", EntityID: "case/1",
		Values:    []domain.StatementValue{{Predicate: "status", Type: "text", Text: "closed"}},
		Citations: []domain.Citation{{EvidenceID: evFMEA, Span: "A1"}, {EvidenceID: evFMEA2, Span: "B2"}}}, true, "")
	if err != nil || res.ApprovalID == "" {
		t.Fatalf("propose: %+v %v", res, err)
	}
	*f.now = f.now.Add(time.Minute)
	if _, err := f.hub.Answer(ctx, res.ApprovalID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}}); err != nil {
		t.Fatal(err)
	}
	cs := f.store.commits()
	if len(cs) != 1 {
		t.Fatalf("commits = %d, want 1", len(cs))
	}
	c := cs[0]
	if c.AssertedBy != alice.String() {
		t.Errorf("the committed item does not name the expert: asserted by %q", c.AssertedBy)
	}
	cited := map[domain.EvidenceID]bool{}
	for _, ct := range c.Citations {
		cited[ct.EvidenceID] = true
	}
	if !cited[evFMEA] || !cited[evFMEA2] {
		t.Errorf("the committed item does not name both evidence ids: %+v", c.Citations)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), scout.String()) {
		t.Errorf("the committed item does not name the agent %s that proposed it: %s", scout, raw)
	}
}
