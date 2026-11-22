package operator_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/substrate/operator"
)

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func mandateService(t *testing.T) (*operator.Service, *domain.AddressedHub, *operator.InMemoryAuditStore, *syncBuf) {
	t.Helper()
	logs := &syncBuf{}
	hub := domain.NewAddressedHub(domain.AddressedHubConfig{DefaultTimeout: 5 * time.Second,
		Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	audit := operator.NewInMemoryAuditStore()
	svc := operator.NewService(operator.NewSpool(operator.SpoolConfig{}))
	svc.SetCommandSources(audit, domain.NewInMemoryGrantsStore())
	svc.SetSteeringSources(operator.NewExecutionControlHub(), hub)
	return svc, hub, audit, logs
}

func expediteGrant(cmd string, aggregate float64) *pb.GrantStandingMandateOpRequest {
	return &pb.GrantStandingMandateOpRequest{
		CommandId: cmd, Reason: "supplier expedites up to EUR 35", Scope: "supplier-expedites",
		Mandate: &pb.ActionMandateOp{
			ActionType: "expedite_order@1", TargetKinds: []string{"sale_order"}, Currency: "EUR",
			MaxCostPerAction: 20, AggregateLimit: aggregate, MaxPerWindow: 5, WindowSeconds: 86400,
			Parameters: []*pb.MandateParameterOp{{Name: "carrier", Values: []string{"dhl", "ups"}}},
		},
	}
}

func agentCtx(id string) context.Context {
	// Even holding the operator plane role, an agent principal never grants.
	ctx := operator.ContextWithPrincipal(context.Background(), id, operator.RoleOperator)
	return domain.WithPrincipal(ctx, domain.PrincipalRef{Kind: domain.PrincipalAgent, ID: id})
}

// ADR-0169 D3 (ENG-2683): a person grants a standing authorization through
// the operator plane; the hub records it (owner = the caller, version 1), the
// grant is audited and listed with its mandate, a second grant of the same
// action type and scope changes it (version 2), and the reservation path
// (ReserveMandate) uses what was granted.
func TestGrantStandingMandate_PersonGrantsChangesAndListsIt(t *testing.T) {
	t.Parallel()
	svc, hub, audit, _ := mandateService(t)
	bob := personCtx("bob", operator.RoleMember)

	resp, err := svc.GrantStandingMandate(bob, expediteGrant("g1", 35))
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	st := resp.GetStanding()
	m := st.GetMandate()
	if st.GetId() != domain.MandateID("expedite_order@1", "supplier-expedites") || st.GetActionClass() != domain.ActionMandateClass ||
		!st.GetActive() || st.GetGrantedBy() != "user:bob" || st.GetBeneficiary() != "user:bob" ||
		m.GetAccountableOwner() != "user:bob" || m.GetVersion() != 1 || m.GetAggregateLimit() != 35 ||
		m.GetWindowSeconds() != 86400 || len(m.GetParameters()) != 1 || m.GetParameters()[0].GetName() != "carrier" {
		t.Fatalf("granted standing = %+v", st)
	}
	list, err := svc.ListStandingApprovals(bob, &pb.ListStandingApprovalsOpRequest{})
	if err != nil || len(list.GetStanding()) != 1 || list.GetStanding()[0].GetMandate().GetActionType() != "expedite_order@1" {
		t.Fatalf("bob's list = %+v %v", list.GetStanding(), err)
	}

	resp, err = svc.GrantStandingMandate(bob, expediteGrant("g2", 50))
	if err != nil || resp.GetStanding().GetMandate().GetVersion() != 2 || resp.GetStanding().GetMandate().GetAggregateLimit() != 50 {
		t.Fatalf("change: %+v %v", resp.GetStanding(), err)
	}

	// What was granted is what the executor reserves against.
	r, err := hub.ReserveMandate(context.Background(), st.GetId(), domain.MandateUse{ActionKey: "a1", ActionType: "expedite_order@1",
		TargetKind: "sale_order", TargetRecord: "sale_order/7", Parameters: map[string]string{"carrier": "dhl"}, Cost: 12, Currency: "EUR"})
	if err != nil || r.MandateVersion != 2 {
		t.Fatalf("reserve under the granted mandate: %+v %v", r, err)
	}
	if _, err := hub.ReserveMandate(context.Background(), st.GetId(), domain.MandateUse{ActionKey: "a2", ActionType: "expedite_order@1",
		TargetKind: "sale_order", TargetRecord: "sale_order/8", Parameters: map[string]string{"carrier": "fedex"}, Cost: 1, Currency: "EUR"}); err == nil {
		t.Fatal("a parameter outside the grant was reserved")
	}

	rows, _ := audit.Query(context.Background(), operator.AuditFilter{})
	if len(rows) != 2 || rows[0].ActionType != "grant_standing_mandate" || rows[0].TargetID != st.GetId() {
		t.Fatalf("audit rows = %+v", rows)
	}

	// Revoke through the existing RPC stops it.
	if _, err := svc.RevokeStandingApproval(bob, &pb.RevokeStandingApprovalOpRequest{CommandId: "r1", Reason: "done", Id: st.GetId()}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if list, _ := svc.ListStandingApprovals(bob, &pb.ListStandingApprovalsOpRequest{}); len(list.GetStanding()) != 0 {
		t.Fatalf("revoked mandate still active: %+v", list.GetStanding())
	}
}

// An agent principal is refused (and the refusal logged) whatever it asks
// for, even with the operator plane role; nothing is recorded or audited.
func TestGrantStandingMandate_AgentRefusedAndLogged(t *testing.T) {
	t.Parallel()
	svc, hub, audit, logs := mandateService(t)
	req := expediteGrant("ga", 1_000_000)
	req.Mandate.AccountableOwner = "user:bob"
	_, err := svc.GrantStandingMandate(agentCtx("planner"), req)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("agent grant must be PermissionDenied, got %v", err)
	}
	if !strings.Contains(logs.String(), `"event":"approval_mandate_refused"`) || !strings.Contains(logs.String(), "agent:planner") {
		t.Fatalf("refusal not logged: %s", logs.String())
	}
	if _, err := hub.Standing(context.Background(), domain.MandateID("expedite_order@1", "supplier-expedites")); err == nil {
		t.Fatal("an agent's grant was recorded")
	}
	if rows, _ := audit.Query(context.Background(), operator.AuditFilter{}); len(rows) != 0 {
		t.Fatalf("a refused grant was audited: %+v", rows)
	}
}

// A member grants only mandates they answer for; an operator may grant one
// for another person; a mandate with no bound is invalid; and no caller is
// unauthenticated.
func TestGrantStandingMandate_WhoMayAndValidation(t *testing.T) {
	t.Parallel()
	svc, _, _, _ := mandateService(t)
	forOlga := expediteGrant("m1", 35)
	forOlga.Mandate.AccountableOwner = "olga"
	if _, err := svc.GrantStandingMandate(personCtx("bob", operator.RoleMember), forOlga); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a member granting for another person must be PermissionDenied, got %v", err)
	}
	opCtx := personCtx("alice", operator.RoleOperator)
	resp, err := svc.GrantStandingMandate(opCtx, forOlga)
	if err != nil || resp.GetStanding().GetMandate().GetAccountableOwner() != "user:olga" || resp.GetStanding().GetGrantedBy() != "user:alice" {
		t.Fatalf("operator grant for olga: %+v %v", resp, err)
	}
	unbounded := expediteGrant("m2", 0)
	unbounded.Mandate.MaxPerWindow = 0
	if _, err := svc.GrantStandingMandate(personCtx("bob", operator.RoleMember), unbounded); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("an unbounded mandate must be InvalidArgument, got %v", err)
	}
	noReason := expediteGrant("m3", 35)
	noReason.Reason = ""
	if _, err := svc.GrantStandingMandate(personCtx("bob", operator.RoleMember), noReason); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a grant without a reason must be InvalidArgument, got %v", err)
	}
	if _, err := svc.GrantStandingMandate(context.Background(), expediteGrant("m4", 35)); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("an unauthenticated grant must be Unauthenticated, got %v", err)
	}
}
