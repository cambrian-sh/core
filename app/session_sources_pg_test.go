package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"github.com/cambrian-sh/core/internal/records"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENG-2651 end to end in process: an agent session reads ERP rows through
// company_records (wired by the boot function over the real substrate on a
// migrated Postgres, through Server.ExecuteTool with a kernel-bound lease) and an
// email through QueryMemory; a premium agent-plane call from the same session —
// through the agent-plane session interceptor the kernel mounts — reads the
// KernelServices.SessionContent port and sees both connected sources.

const ssERPSource = "ingress:eng2651-odoo-sale-order"

type ssEmailSearcher struct{}

func (ssEmailSearcher) Search(context.Context, string, string) ([]domain.SearchResult, error) {
	return []domain.SearchResult{{Score: 0.9, Document: domain.Document{ID: "mail-1",
		Text: "Please expedite ORD-SS1, the customer is waiting.",
		Metadata: map[string]any{"document_id": "mail-doc-1",
			"tags": []any{domain.ProvenanceSourceTagPrefix + domain.SourcePrincipal("gmail", "sales-inbox").WriterID()}}}}}, nil
}

func (ssEmailSearcher) SearchProcedures(context.Context, string, string) ([]domain.SearchResult, error) {
	return nil, nil
}

func ssClean(pool *pgxpool.Pool) {
	c := context.Background()
	for _, q := range []string{
		`DELETE FROM event_roles WHERE event_id IN (SELECT id FROM events WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = $1))`,
		`DELETE FROM events WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = $1)`,
		`DELETE FROM observations WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = $1)`,
		`DELETE FROM ontology_change_outbox WHERE logical_source = $1`,
		`DELETE FROM evidence_outbox WHERE evidence_id IN (SELECT id FROM evidence WHERE source_id = $1)`,
		`DELETE FROM evidence WHERE source_id = $1`,
	} {
		_, _ = pool.Exec(c, q, ssERPSource) // best-effort cleanup of this test's own rows
	}
}

func TestPg_SessionSources_ERPRowsAndAnEmailReachThePort(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ssClean(pool)
	t.Cleanup(func() { ssClean(pool) })
	rels, err := domain.NewRelationRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	kinds, err := domain.NewKindRegistry(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub := NewSubstrate(pool, kinds, rels)

	// ERP rows, ingested under the ERP ingress's source id.
	at := time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)
	ev, _, err := sub.Evidence.Insert(ctx, domain.Evidence{NamespaceID: "default", SourceID: ssERPSource, SourceKey: "ORD-SS1",
		IngestedAt: at, ContentHash: domain.CID("sha256:eng2651-ord-ss1"), Classification: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Events.RecordObservation(ctx, domain.Observation{NamespaceID: "default", EntityID: "ORD-SS1", Predicate: "status",
		Value: domain.StatementValue{Type: "text", Text: "confirmed"}, OccurredAt: at, Confidence: 1, EvidenceID: ev,
		SourceRef: ssERPSource + ":ORD-SS1:status"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sub.Events.RecordEvent(ctx, domain.Event{NamespaceID: "default", Type: "order_confirmed_eng2651", OccurredAt: at,
		EvidenceID: ev, SourceRef: ssERPSource + ":ORD-SS1:confirmed", Roles: []domain.EventRole{{Role: "order", EntityID: "ORD-SS1"}}}); err != nil {
		t.Fatal(err)
	}

	// The kernel's tool plane: the Rule-of-Two gate built from the default
	// config the way boot builds it, the executor holding it, company_records
	// wired by the boot function, a lease gateway, the email in memory.
	gate, err := ruleOfTwoGate(config.DefaultConfig().Execution.Tools.RuleOfTwo)
	if err != nil || gate == nil {
		t.Fatalf("gate: %v", err)
	}
	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{Registry: domain.NewInMemoryToolRegistry(),
		Grants: domain.NewInMemoryGrantsStore(), Authz: domain.AllowAllAuthorizer{}, RuleOfTwo: gate}, domain.ToolExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	gw := subnetwork.NewLLMGateway(config.ExecutionConfig{Session: config.SessionConfig{SessionTokenTTLMultiplier: 5},
		LLM: config.LLMConfig{LLMGatewayMaxConcurrency: 4}}, llm.NewSpendMeter(0, nil, nil))
	srv := &subnetwork.Server{ToolExecutor: te, LLMGateway: gw, MemorySearcher: ssEmailSearcher{}}
	wireCompanyRecords(config.DefaultConfig().Execution.Tools.CompanyRecords, srv, sub)
	port := sessionContentReader(gate) // what buildKernelServices hands plugins

	bind := func(session string) domain.LeaseID {
		l, err := gw.Acquire(ctx, domain.StepAllocation{}, 4096, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		gw.BindLease(l, domain.LeaseBinding{SessionID: domain.SessionID(session), RunID: domain.RunID("run-" + session), AgentID: "ops_agent"})
		return l
	}
	agentCtx := func(pairs ...string) context.Context {
		c := metadata.NewIncomingContext(ctx, metadata.Pairs(append([]string{"x-agent-id", "ops_agent"}, pairs...)...))
		c = domain.WithSurface(c, domain.SurfaceRef{Kind: domain.SurfaceAgent, ID: "grpc"})
		return domain.WithPrincipal(c, domain.AgentPrincipal("ops_agent"))
	}
	lease := bind("ses-eng2651")

	// The agent reads the order and the email.
	out, err := srv.ExecuteTool(agentCtx(), &pb.ExecuteToolRequest{ToolName: records.ToolName,
		ArgsJson: `{"action":"get","id":"ORD-SS1"}`, LeaseId: string(lease)})
	if err != nil || out.GetError() != "" {
		t.Fatalf("company_records: %+v %v", out, err)
	}
	if _, err := srv.QueryMemory(agentCtx("x-lease-id", string(lease)), &pb.MemoryRequest{Query: "expedite"}); err != nil {
		t.Fatal(err)
	}

	// A premium agent-plane call from the session, through the interceptor.
	icpt := subnetwork.UnaryAgentPlaneSessionInterceptor(srv, map[string]bool{"cambrian.premium.actions.AgentActions": true})
	propose := &grpc.UnaryServerInfo{FullMethod: "/cambrian.premium.actions.AgentActions/ProposeAction"}
	read := func(l domain.LeaseID) domain.SessionContent {
		var got domain.SessionContent
		if _, err := icpt(agentCtx("x-lease-id", string(l)), nil, propose,
			func(c context.Context, _ any) (any, error) { got = port.SessionContent(c); return nil, nil }); err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := read(lease)
	if !got.Tracked {
		t.Fatalf("the agent-plane call carried no session: %+v", got)
	}
	names, unnamed := got.SourcesOf(domain.SourceIngested)
	if unnamed || !slices.Equal(names, []string{"gmail:sales-inbox", ssERPSource}) {
		t.Fatalf("ingested sources = %v unnamed=%v, want the email inbox and the ERP ingress (%+v)", names, unnamed, got)
	}

	// The same call from a session that read nothing knows no source.
	if got := read(bind("ses-eng2651-other")); !got.Tracked || len(got.Sources) != 0 || len(got.Classes) != 0 {
		t.Fatalf("a fresh session reports %+v", got)
	}
}
