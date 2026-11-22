package operator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

// GrantStandingMandate lets a person grant or change a standing authorization
// (ADR-0169 D3, contract 0120). The granter is the AUTHENTICATED caller
// (callerApprover), never a request field; the hub's GrantMandate decides who
// may (a person: the accountable owner or an operator) and logs every refusal,
// so an agent principal reaching this RPC is refused there, not here.
// Audited after the hub accepted the grant, like RevokeStandingApproval.
func (s *Service) GrantStandingMandate(ctx context.Context, req *pb.GrantStandingMandateOpRequest) (*pb.GrantStandingMandateOpResponse, error) {
	me, err := s.approvalCaller(ctx, false)
	if err != nil {
		return nil, err
	}
	if req.GetCommandId() == "" || req.GetReason() == "" || req.GetMandate() == nil {
		return nil, status.Error(codes.InvalidArgument, "command_id, reason and mandate are required")
	}
	g, err := mandateGrantFromOp(req, me)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	st, err := s.hitl.GrantMandate(ctx, g, me)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrMandateGrantRefused):
			return nil, status.Error(codes.PermissionDenied, err.Error())
		case errors.Is(err, domain.ErrMandateInvalid):
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, status.Errorf(codes.Unavailable, "grant standing mandate: %v", err)
	}
	actor, role, _ := PrincipalFromContext(ctx)
	deduped, err := s.recordAndEmit(ctx, domain.AuditEntry{
		ID: newAuditID(), CommandID: req.GetCommandId(), At: time.Now().UTC(),
		Actor: actor, Role: string(role), ActionType: "grant_standing_mandate",
		TargetType: "standing_approval", TargetID: st.ID, After: "granted",
		Reason: req.GetReason(), Result: "ok",
	})
	if err != nil {
		return nil, err
	}
	return &pb.GrantStandingMandateOpResponse{CommandId: req.GetCommandId(), Deduped: deduped, Standing: standingOp(st, time.Now())}, nil
}

// mandateGrantFromOp maps the wire grant onto the domain one. The accountable
// owner defaults to the caller. Principal kinds are kept as written so the
// hub's Validate refuses a non-person owner rather than this mapping hiding it.
func mandateGrantFromOp(req *pb.GrantStandingMandateOpRequest, me domain.Approver) (domain.MandateGrant, error) {
	m := req.GetMandate()
	owner := me.Principal
	if strings.TrimSpace(m.GetAccountableOwner()) != "" {
		owner = principalRefFromOp(m.GetAccountableOwner())
	}
	if m.GetWindowSeconds() < 0 {
		return domain.MandateGrant{}, errors.New("window_seconds cannot be negative")
	}
	var params map[string][]string
	for _, p := range m.GetParameters() {
		if strings.TrimSpace(p.GetName()) == "" {
			return domain.MandateGrant{}, errors.New("a parameter restriction needs its name")
		}
		if params == nil {
			params = map[string][]string{}
		}
		params[p.GetName()] = append(params[p.GetName()], p.GetValues()...)
	}
	g := domain.MandateGrant{
		Scope: strings.TrimSpace(req.GetScope()),
		Mandate: domain.ActionMandate{
			AccountableOwner: owner,
			ActionType:       strings.TrimSpace(m.GetActionType()),
			TargetKinds:      m.GetTargetKinds(),
			TargetRecords:    m.GetTargetRecords(),
			Recipients:       m.GetRecipients(),
			Parameters:       params,
			MaxCostPerAction: m.GetMaxCostPerAction(),
			Currency:         strings.TrimSpace(m.GetCurrency()),
			MaxPerWindow:     int(m.GetMaxPerWindow()),
			Window:           time.Duration(m.GetWindowSeconds()) * time.Second,
			AggregateLimit:   m.GetAggregateLimit(),
			Preconditions:    m.GetPreconditions(),
		},
		Reason: req.GetReason(),
	}
	if ms := m.GetValidFromUnixMs(); ms > 0 {
		g.Mandate.ValidFrom = time.UnixMilli(ms).UTC()
	}
	if ms := req.GetExpiresAtUnixMs(); ms > 0 {
		g.ExpiresAt = time.UnixMilli(ms).UTC()
	}
	if b := strings.TrimSpace(req.GetBeneficiary()); b != "" {
		g.Beneficiary = principalRefFromOp(b)
	}
	return g, nil
}

// principalRefFromOp reads "<kind>:<id>"; a bare id is a user.
func principalRefFromOp(s string) domain.PrincipalRef {
	s = strings.TrimSpace(s)
	if kind, id, ok := strings.Cut(s, ":"); ok && kind != "" && id != "" {
		return domain.PrincipalRef{Kind: domain.PrincipalKind(kind), ID: id}
	}
	return domain.UserPrincipal(s)
}

// mandateOp renders a mandate on the operator plane.
func mandateOp(m *domain.ActionMandate) *pb.ActionMandateOp {
	if m == nil {
		return nil
	}
	op := &pb.ActionMandateOp{
		AccountableOwner: m.AccountableOwner.String(), ActionType: m.ActionType,
		TargetKinds: m.TargetKinds, TargetRecords: m.TargetRecords, Recipients: m.Recipients,
		MaxCostPerAction: m.MaxCostPerAction, Currency: m.Currency, MaxPerWindow: int32(m.MaxPerWindow),
		WindowSeconds: int64(m.Window / time.Second), AggregateLimit: m.AggregateLimit,
		Preconditions: m.Preconditions, Version: int32(m.Version),
	}
	if !m.ValidFrom.IsZero() {
		op.ValidFromUnixMs = m.ValidFrom.UnixMilli()
	}
	for _, name := range sortedMandateParams(m.Parameters) {
		op.Parameters = append(op.Parameters, &pb.MandateParameterOp{Name: name, Values: m.Parameters[name]})
	}
	return op
}

func sortedMandateParams(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
