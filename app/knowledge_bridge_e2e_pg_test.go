package app

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// knowledgeBridgeProbe declares one designated-actor kind and captures the
// KernelServices it is handed at Build — the shape of the premium
// domainknowledge plugin.
type knowledgeBridgeProbe struct{ got *KernelServices }

func (knowledgeBridgeProbe) Manifest() PluginManifest {
	return PluginManifest{ID: "kbprobe", DisplayName: "Knowledge bridge probe", Version: "0"}
}
func (knowledgeBridgeProbe) Register(r *Registry) error {
	r.AddKnowledgeKinds(domain.KindSpec{
		Kind: "kbprobe.cause", Policy: domain.ResolutionPolicyDesignatedActor, ResolutionScope: domain.ResolutionScopeEntity,
		Designated: &domain.DesignatedActors{ApprovedViaCommit: true},
		Predicates: map[string]domain.ValueSpec{"rating": {Type: "number"}},
	})
	return nil
}
func (p knowledgeBridgeProbe) Build(svc KernelServices) error {
	*p.got = svc
	return nil
}

// End to end (ENG-2585, ADR-0166 D2/D3): a plugin in a real boot reaches the
// kernel's one knowledge-commit bridge through KernelServices. It proposes two
// candidates citing spans of preserved evidence, submits one review of the set
// (keep one, reject one), and a person's answer on the kernel's approval hub
// commits the kept candidate as that person, with its citations — the same
// handler the agent plane's ProposeKnowledge reaches.
func TestPg_E2E_PluginReviewsAKnowledgeSetThroughTheBridge(t *testing.T) {
	cfg := retrievalScratchConfig(t)
	cfg.Execution.Ingestion.EvidenceCaptureEnabled = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }() // never served: bootstrap only
	var svc KernelServices
	k, err := bootstrapKernel(ctx, cfg, lis, Options{Plugins: []Plugin{knowledgeBridgeProbe{got: &svc}}}, nil)
	if err != nil {
		t.Fatalf("bootstrapKernel: %v", err)
	}
	t.Cleanup(func() { k.Shutdown(context.Background()) })
	if svc.KnowledgeBridge == nil || svc.EvidenceIngest == nil || svc.Approvals == nil {
		t.Fatalf("plugin seams: bridge %v, evidence %v, approvals %v", svc.KnowledgeBridge != nil, svc.EvidenceIngest != nil, svc.Approvals != nil)
	}

	const ns = "default"
	ev, _, err := svc.EvidenceIngest(ctx, domain.RawEvidence{NamespaceID: ns, SourceID: "kbprobe", SourceKey: "pfmea.xlsx",
		SourceTime: time.Now().UTC(), Bytes: []byte("PFMEA workbook bytes")})
	if err != nil {
		t.Fatal(err)
	}
	scout := domain.AgentPrincipal("drafter")
	alice := domain.UserPrincipal("alice")
	propose := func(entity, span string, rating float64) domain.KnowledgeItemID {
		t.Helper()
		res, err := svc.KnowledgeBridge.Propose(ctx, scout, alice, KnowledgeProposal{NamespaceID: ns, Kind: "kbprobe.cause", EntityID: entity,
			Values:    []domain.StatementValue{{Predicate: "rating", Type: "number", Number: rating}},
			Citations: []domain.Citation{{EvidenceID: ev, Span: span}}}, false, "")
		if err != nil {
			t.Fatalf("propose %s: %v", entity, err)
		}
		return res.CandidateID
	}
	keep := propose("cause/tool-wear", "PFMEA!B3:B5", 4)
	drop := propose("cause/feed-rate", "PFMEA!D5", 2)

	ap, err := svc.KnowledgeBridge.RequestBatchCommit(ctx, alice, alice, KnowledgeBatchReview{NamespaceID: ns, SetID: "pfmea-op20",
		Decisions: []domain.KnowledgeCommitDecision{{Candidate: keep, Action: domain.KnowledgeCommitKeep}, {Candidate: drop, Action: domain.KnowledgeCommitReject}}}, "first review")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Approvals.Answer(ctx, ap.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: alice}}); err != nil {
		t.Fatal(err)
	}

	rows, err := svc.SQL.Query(ctx, `SELECT id FROM knowledge_items WHERE source_ref LIKE $1 ORDER BY source_ref`,
		domain.KnowledgeCommitSourceRefPrefix+ap.ID+":%")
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
	if len(ids) != 1 {
		t.Fatalf("committed %d items, want the kept one", len(ids))
	}
	it, err := svc.Knowledge.GetItem(ctx, domain.KnowledgeItemID(ids[0]))
	if err != nil {
		t.Fatal(err)
	}
	if it.EntityID != "cause/tool-wear" || it.AssertedBy != alice.String() || len(it.Citations) != 1 ||
		it.Citations[0] != (domain.Citation{EvidenceID: ev, Span: "PFMEA!B3:B5"}) {
		t.Fatalf("committed item = %+v", it)
	}
}
