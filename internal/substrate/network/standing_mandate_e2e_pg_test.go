package network

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/substrate/operator"
	"github.com/cambrian-sh/core/internal/substrate/operator/operatortest"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedLog) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// End to end over real Postgres (ADR-0169 D3, ENG-2683): a person grants a
// standing authorization through the operator plane's GrantStandingMandate,
// authenticated by the plane's own interceptor; the mandate is durable (a new
// hub over the same store — a kernel restart — reserves against it); an agent
// principal is refused by the hub and the refusal logged; a Viewer is refused
// by the plane role before the hub is asked.
func TestPg_E2E_PersonGrantsStandingMandateAgentRefused(t *testing.T) {
	pool, ctx := pgscratch.Pool(t, "net_mandate_grant_test", pgscratch.Options{Shadow: true})
	const actionType = "e2emand-expedite@1"
	clean := func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM standing_reservations WHERE standing_id IN
			(SELECT id FROM standing_approvals WHERE resource LIKE 'action-type/e2emand-%')`) // test-only cleanup of this test's rows
		_, _ = pool.Exec(bg, `DELETE FROM standing_approvals WHERE resource LIKE 'action-type/e2emand-%'`)
	}
	clean()
	t.Cleanup(clean)

	store := postgres.NewPgApprovalStore(pool)
	if !store.Ready(ctx) {
		t.Fatal("approval tables missing after migration")
	}
	logs := &lockedLog{}
	hub := domain.NewAddressedHub(domain.AddressedHubConfig{Store: store, Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	audit := operator.NewInMemoryAuditStore()
	op := operatortest.New(t, nil, func(d *operator.Deps, _ *operator.Options) {
		d.Audit, d.Approvals = audit, hub
	})
	auth := operator.UnaryAuthInterceptor(tokenAuth{
		"tok-alice":   {Principal: domain.UserPrincipal("alice"), Roles: []string{"member"}},
		"tok-viewer":  {Principal: domain.UserPrincipal("vera"), Roles: []string{"viewer"}},
		"tok-planner": {Principal: domain.PrincipalRef{Kind: domain.PrincipalAgent, ID: "planner"}, Roles: []string{"operator"}},
	}, nil, nil)
	grant := func(token, command string, aggregate float64) (*pb.GrantStandingMandateOpResponse, error) {
		md := metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer "+token))
		out, err := auth(md, &pb.GrantStandingMandateOpRequest{CommandId: command, Reason: "expedites within budget",
			Scope: "e2e", Mandate: &pb.ActionMandateOp{AccountableOwner: "user:alice", ActionType: actionType,
				TargetKinds: []string{"sale_order"}, Currency: "EUR", AggregateLimit: aggregate}},
			&grpc.UnaryServerInfo{FullMethod: "/cambrian.OperatorConsole/GrantStandingMandate"},
			func(c context.Context, req any) (any, error) {
				return op.GrantStandingMandate(c, req.(*pb.GrantStandingMandateOpRequest))
			})
		if err != nil {
			return nil, err
		}
		return out.(*pb.GrantStandingMandateOpResponse), nil
	}

	resp, err := grant("tok-alice", "c-alice", 35)
	if err != nil || resp.GetStanding().GetMandate().GetVersion() != 1 || resp.GetStanding().GetGrantedBy() != "user:alice" {
		t.Fatalf("alice's grant: %+v %v", resp, err)
	}
	id := resp.GetStanding().GetId()

	// The agent, even with the operator plane role, is refused by the hub and
	// the attempt is logged; the mandate keeps its version and limit.
	if _, err := grant("tok-planner", "c-planner", 1_000_000); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("agent grant must be PermissionDenied, got %v", err)
	}
	if l := logs.String(); !strings.Contains(l, `"event":"approval_mandate_refused"`) || !strings.Contains(l, "agent:planner") {
		t.Fatalf("agent refusal not logged: %s", l)
	}
	// A Viewer never reaches the hub.
	if _, err := grant("tok-viewer", "c-viewer", 1_000_000); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("viewer grant must be PermissionDenied, got %v", err)
	}

	// A restart: a new hub over the same store sees alice's mandate unchanged
	// and reserves against its aggregate limit.
	hub2 := domain.NewAddressedHub(domain.AddressedHubConfig{Store: postgres.NewPgApprovalStore(pool)})
	st, err := hub2.Standing(ctx, id)
	if err != nil || st.Mandate == nil || st.Mandate.Version != 1 || st.Mandate.AggregateLimit != 35 ||
		st.GrantedBy.Principal != domain.UserPrincipal("alice") {
		t.Fatalf("after restart: %+v %v", st, err)
	}
	use := func(key string, cost float64) error {
		_, err := hub2.ReserveMandate(ctx, id, domain.MandateUse{ActionKey: key, ActionType: actionType, TargetKind: "sale_order",
			TargetRecord: "sale_order/1", Cost: cost, Currency: "EUR"})
		return err
	}
	if err := use("k1", 30); err != nil {
		t.Fatalf("reserve within the limit: %v", err)
	}
	if err := use("k2", 10); err == nil {
		t.Fatal("a reservation past the granted aggregate limit was allowed")
	}
	rows, _ := audit.Query(ctx, operator.AuditFilter{})
	if len(rows) != 1 || rows[0].ActionType != "grant_standing_mandate" || rows[0].Actor != "alice" {
		t.Fatalf("audit = %+v", rows)
	}
}
