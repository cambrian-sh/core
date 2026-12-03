package ontology

import (
	"context"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// fakeDraftCheck finds one line per kind of the change, records who it ran as,
// and panics when told to.
type fakeDraftCheck struct {
	name  string
	panic bool
	as    []string
}

func (c *fakeDraftCheck) Name() string { return c.name }

func (c *fakeDraftCheck) Check(ctx context.Context, _ string, change domain.OntologyDoc, _ domain.PrincipalRef) []domain.OntologyDraftFinding {
	c.as = append(c.as, domain.PrincipalFromContext(ctx).String())
	if c.panic {
		panic("source unreachable")
	}
	var out []domain.OntologyDraftFinding
	for _, k := range change.Kinds {
		out = append(out, domain.OntologyDraftFinding{Subject: "kind " + k.Kind, Summary: "looked fine"})
	}
	return out
}

func TestDrafts_ChecksRunOnceAsTheProposerAndReachTheApprover(t *testing.T) {
	t.Parallel()
	r := draftRig{store: newMemDraftStore(), hub: newFakeHub(), onto: newFakeApplier(t), audit: &auditLog{}}
	ok, broken := &fakeDraftCheck{name: "probe"}, &fakeDraftCheck{name: "broken", panic: true}
	r.d = newDrafts(r.onto, r.store, r.hub, r.audit.record, nil, ok, broken)
	ctx := context.Background()
	res, err := r.d.Propose(ctx, agentP, aliceP, DraftProposal{Namespace: "ns1", Change: invoiceChange(), Reason: "billing"})
	if err != nil {
		t.Fatal(err)
	}
	f := res.Draft.Findings
	if len(f) != 2 || f[0].Check != "probe" || f[0].Subject != "kind invoice" || f[0].Summary != "looked fine" ||
		f[1].Check != "broken" || !strings.Contains(f[1].Refusal, "source unreachable") {
		t.Fatalf("findings: %+v", f)
	}
	if len(ok.as) != 1 || ok.as[0] != "agent:planner" {
		t.Fatalf("the check ran as %v, want once as the proposer", ok.as)
	}
	// A check that could not run does not block the draft: it is raised, and
	// the approver's preview leads with both findings.
	if res.Draft.ApprovalID == "" || len(r.hub.raised) != 1 {
		t.Fatalf("draft not raised: %+v", res)
	}
	pv := r.hub.raised[0].ArgsPreview
	if !strings.HasPrefix(pv, "CHECK: kind invoice: looked fine; draft: not checked: the check failed: source unreachable") {
		t.Fatalf("preview: %q", pv)
	}
	// Stored with the draft; a replay shows the recorded findings and runs no check again.
	again, err := r.d.Propose(ctx, agentP, aliceP, DraftProposal{Namespace: "ns1", Change: invoiceChange(), Reason: "billing"})
	if err != nil || again.Created || len(again.Draft.Findings) != 2 || len(ok.as) != 1 {
		t.Fatalf("replay: %+v runs=%d %v", again, len(ok.as), err)
	}
	view, found, err := r.d.InspectDraft(ctx, res.Draft.ID)
	if err != nil || !found || len(view.Draft.Findings) != 2 {
		t.Fatalf("view: %+v %v %v", view.Draft.Findings, found, err)
	}
}
