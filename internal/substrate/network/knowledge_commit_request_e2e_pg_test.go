package network_test

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/identity"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/knowledgecommit"
	"github.com/cambrian-sh/core/internal/ontology"
	"github.com/cambrian-sh/core/internal/substrate/network"
	"github.com/cambrian-sh/core/internal/substrate/operator"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// End to end, ENG-1768 (owner decision 2026-11-20, option A): an agent acting for
// a person asks, through the real Orchestrator gRPC surface and the interceptor
// chain app.go installs, for an EXISTING candidate to be committed. The real
// knowledgecommit bridge reads the candidate from the Postgres knowledge store
// under the live ontology and checks it is readable by the agent and by the
// person (the OSS default authorizer's owner fence). A candidate the person can
// read raises a knowledge_commit approval, and the person's approval commits it
// as theirs; another person's private candidate is refused exactly like an
// unknown id, and nothing is raised.
func TestPg_E2E_RequestKnowledgeCommitOnlyForACandidateThePersonCanRead(t *testing.T) {
	pool, ctx := pgscratch.Pool(t, "net_kc_request_test", pgscratch.Options{Shadow: true,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
	const ns = "eng1768test"
	clean := func() {
		bg := context.Background()
		for _, q := range []string{`DELETE FROM resolutions WHERE namespace_id = $1`, `DELETE FROM knowledge_items WHERE namespace_id = $1`,
			`DELETE FROM evidence WHERE namespace_id = $1`} {
			_, _ = pool.Exec(bg, q, ns) // best effort: a scratch namespace
		}
	}
	clean()
	t.Cleanup(clean)
	caseKind := domain.KindSpec{
		Kind: "rccase", Policy: domain.ResolutionPolicyDesignatedActor, ResolutionScope: domain.ResolutionScopeEntity,
		Designated: &domain.DesignatedActors{ApprovedViaCommit: true},
		Predicates: map[string]domain.ValueSpec{"status": {Type: "text", Enum: []string{"open", "closed"}}},
	}
	onto, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: []domain.KindSpec{caseKind}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.NewPgKnowledgeStore(pool, onto)
	hub := domain.NewAddressedHub(domain.AddressedHubConfig{})
	// ENG-2585: the evidence a proposal's spans cite, read by the real evidence store.
	const evFile domain.EvidenceID = "ev_6f1c2a7e-2b0d-4c55-9a51-3c1f0d9e8b21"
	if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		VALUES (evidence_id_key($1), $2, 'pfmea-upload', $1, 'sha256:test', '{}', '{}', now()) ON CONFLICT DO NOTHING`, string(evFile), ns); err != nil {
		t.Fatal(err)
	}
	bridge, err := knowledgecommit.New(store, onto, nil, hub, nil, nil, knowledgecommit.WithEvidence(postgres.NewPgEvidenceStore(pool)))
	if err != nil {
		t.Fatal(err)
	}
	candidate := func(entity string, class []string) string {
		id, _, err := store.PutItem(ctx, domain.KnowledgeItem{NamespaceID: ns, Kind: "rccase", EntityID: entity,
			AssertedBy: "agent:scout", AssertedAt: time.Now().UTC(), Classification: class,
			SourceRef: domain.KnowledgeProposalSourceRefPrefix + "agent:scout:" + entity,
			Values:    []domain.StatementValue{{Predicate: "status", Type: "text", Text: "closed"}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(id)
	}
	readable := candidate("rccase/open", []string{"ops"})
	bobsPrivate := candidate("rccase/bob", []string{domain.OwnerTag("bob")})

	// The agent plane, wired as app.go wires it.
	gw := network.NewLLMGateway(config.ExecutionConfig{
		Session: config.SessionConfig{SessionTokenTTLMultiplier: 5},
		LLM:     config.LLMConfig{LLMGatewayMaxConcurrency: 4},
	}, llm.NewSpendMeter(0, nil, nil))
	grants := domain.NewInMemoryGrantsStore()
	grants.Set("planner", []domain.ToolGrant{{Tool: domain.VerbProposeKnowledge}})
	srvImpl := &network.Server{LLMGateway: gw, Knowledge: bridge, ToolExecutor: &domain.ToolExecutor{Grants: grants},
		RunPrincipal: func(context.Context, domain.LeaseBinding) string { return "alice" }}
	secrets := map[string]string{authz.AgentTokenSecretName("planner"): "tok-planner"}
	verifier, err := authz.NewAgentCredentialVerifier(func(n string) (string, bool) { v, ok := secrets[n]; return v, ok },
		authz.NewInstanceTokens(), func(context.Context, string) (bool, error) { return false, nil }, false)
	if err != nil {
		t.Fatal(err)
	}
	idp := identity.NewChain(identity.NewLocalAccounts(identity.NewMemRegistry(), identity.NewMemRegistry()), nil)
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(
		authz.UnarySurfaceInterceptor(nil),
		authz.UnaryAgentAuthInterceptor(verifier, nil),
		operator.UnaryAuthInterceptor(idp, nil, nil)))
	pb.RegisterOrchestratorServer(srv, srvImpl)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := pb.NewOrchestratorClient(conn)
	lease, err := gw.Acquire(context.Background(), domain.StepAllocation{}, 4096, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	gw.BindLease(lease, domain.LeaseBinding{RunID: "r", AgentID: "planner"})
	asPlanner := withMD("authorization", "Bearer tok-planner", "x-agent-id", "planner")

	// Another person's private candidate: refused, worded exactly as an unknown id,
	// and no approval exists.
	for _, id := range []string{bobsPrivate, "ki_does_not_exist"} {
		resp, err := c.RequestKnowledgeCommit(asPlanner, &pb.RequestKnowledgeCommitRequest{LeaseId: string(lease), CandidateId: id, Reason: "confirm"})
		if err != nil || resp.GetAccepted() || !strings.Contains(resp.GetDetail(), "unknown or not readable by agent:planner") {
			t.Fatalf("candidate %s: %+v %v — want a refusal that says nothing about whether it exists", id, resp, err)
		}
	}
	if raised, _ := hub.List(ctx, domain.ApprovalQuery{}); len(raised) != 0 {
		t.Fatalf("a refused request raised %d approval(s)", len(raised))
	}

	// The readable candidate: a knowledge_commit approval for alice, naming it.
	resp, err := c.RequestKnowledgeCommit(asPlanner, &pb.RequestKnowledgeCommitRequest{LeaseId: string(lease), CandidateId: readable, Reason: "confirm"})
	if err != nil || !resp.GetAccepted() || resp.GetApprovalId() == "" {
		t.Fatalf("readable candidate: %+v %v", resp, err)
	}
	ap, err := hub.Get(ctx, resp.GetApprovalId())
	if err != nil || ap.Kind != domain.ApprovalKindKnowledgeCommit || ap.Object != readable || ap.Beneficiary != domain.UserPrincipal("alice") {
		t.Fatalf("approval = %+v %v", ap, err)
	}
	// Alice approves; the commit is asserted by her, never by the agent.
	if _, err := hub.Answer(ctx, ap.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: domain.UserPrincipal("alice")}}); err != nil {
		t.Fatal(err)
	}
	var assertedBy string
	if err := pool.QueryRow(ctx, `SELECT asserted_by FROM knowledge_items WHERE namespace_id = $1 AND entity_id = 'rccase/open' AND source_ref = $2`,
		ns, domain.KnowledgeCommitSourceRefPrefix+ap.ID).Scan(&assertedBy); err != nil || assertedBy != "user:alice" {
		t.Fatalf("committed item asserted by %q (%v), want user:alice", assertedBy, err)
	}

	// ENG-2585 (ADR-0166 D2): a proposal's span citations travel the agent plane
	// end to end and are stored with the candidate, in order.
	presp, err := c.ProposeKnowledge(asPlanner, &pb.ProposeKnowledgeRequest{LeaseId: string(lease), ClientRef: "cited-1",
		Proposal: &pb.ProposeKnowledgeRequest_Item{Item: &pb.ProposedKnowledgeItem{Kind: "rccase", EntityId: "rccase/cited",
			Values:    []*pb.KnowledgeValue{{Predicate: "status", Type: "text", Text: "open"}},
			Citations: []*pb.KnowledgeCitation{{EvidenceId: string(evFile), Span: "PFMEA!B3:B5"}, {EvidenceId: string(evFile), Span: "PFMEA!D4"}}}}})
	if err != nil || !presp.GetAccepted() || presp.GetCandidateId() == "" {
		t.Fatalf("cited proposal: %+v %v", presp, err)
	}
	cited, err := store.GetItem(ctx, domain.KnowledgeItemID(presp.GetCandidateId()))
	if err != nil {
		t.Fatal(err)
	}
	if cited.EvidenceID != evFile || len(cited.Citations) != 2 || cited.Citations[0].Span != "PFMEA!B3:B5" || cited.Citations[1].Span != "PFMEA!D4" {
		t.Fatalf("stored citations = %+v (evidence %s)", cited.Citations, cited.EvidenceID)
	}
	// A citation of evidence nobody preserved is refused as data; nothing is written.
	presp, err = c.ProposeKnowledge(asPlanner, &pb.ProposeKnowledgeRequest{LeaseId: string(lease), ClientRef: "cited-2",
		Proposal: &pb.ProposeKnowledgeRequest_Item{Item: &pb.ProposedKnowledgeItem{Kind: "rccase", EntityId: "rccase/ghost",
			Values:    []*pb.KnowledgeValue{{Predicate: "status", Type: "text", Text: "open"}},
			Citations: []*pb.KnowledgeCitation{{EvidenceId: "ev_00000000-0000-4000-8000-000000000000", Span: "X1"}}}}})
	if err != nil || presp.GetAccepted() {
		t.Fatalf("a citation of unknown evidence: %+v %v — want a refusal", presp, err)
	}

	// ENG-2620 (ADR-0166 D9): a proposal citing classified evidence is stored
	// classified at least as that evidence, whatever classes it asked for.
	const evQuality domain.EvidenceID = "ev_6f1c2a7e-2b0d-4c55-9a51-3c1f0d9e8b22"
	if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties, ingested_at)
		VALUES (evidence_id_key($1), $2, 'pfmea-upload', $1, 'sha256:test-q', '{quality}', '{}', now()) ON CONFLICT DO NOTHING`, string(evQuality), ns); err != nil {
		t.Fatal(err)
	}
	presp, err = c.ProposeKnowledge(asPlanner, &pb.ProposeKnowledgeRequest{LeaseId: string(lease), ClientRef: "cited-3",
		Proposal: &pb.ProposeKnowledgeRequest_Item{Item: &pb.ProposedKnowledgeItem{Kind: "rccase", EntityId: "rccase/floored",
			Values:         []*pb.KnowledgeValue{{Predicate: "status", Type: "text", Text: "open"}},
			Classification: []string{"ops"},
			Citations:      []*pb.KnowledgeCitation{{EvidenceId: string(evFile), Span: "A1"}, {EvidenceId: string(evQuality), Span: "B2"}}}}})
	if err != nil || !presp.GetAccepted() {
		t.Fatalf("a proposal citing classified evidence: %+v %v", presp, err)
	}
	floored, err := store.GetItem(ctx, domain.KnowledgeItemID(presp.GetCandidateId()))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(floored.Classification, "quality") || !slices.Contains(floored.Classification, "ops") {
		t.Fatalf("stored classification %v; want the cited evidence's quality and the asked ops", floored.Classification)
	}
}
