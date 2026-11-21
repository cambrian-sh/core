package domain

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// Standing authorizations as bounded mandates (ADR-0169 D3) on the hub with
// the in-process store; the Postgres store runs the same decisions under a row
// lock (internal/infrastructure/postgres approval_mandate_pg_test.go).

func testMandate() ActionMandate {
	return ActionMandate{
		AccountableOwner: UserPrincipal("olga"), ActionType: "expedite_order@1",
		TargetKinds: []string{"sale_order"}, Recipients: []string{"supplier:S-12"},
		Parameters:       map[string][]string{"priority": {"urgent"}},
		MaxCostPerAction: 100, Currency: "EUR", MaxPerWindow: 3, Window: time.Hour, AggregateLimit: 250,
		Preconditions: []string{"rule:order_open"},
	}
}

func testUse(key string, cost float64) MandateUse {
	return MandateUse{ActionKey: key, ActionType: "expedite_order@1", TargetKind: "sale_order", TargetRecord: "sale_order/7",
		Recipients: []string{"supplier:S-12"}, Parameters: map[string]string{"priority": "urgent"}, Cost: cost, Currency: "EUR"}
}

func TestActionMandate_Validate(t *testing.T) {
	if err := testMandate().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*ActionMandate){
		"agent owner": func(m *ActionMandate) { m.AccountableOwner = AgentPrincipal("planner") },
		"no type":     func(m *ActionMandate) { m.ActionType = "" },
		"no scope":    func(m *ActionMandate) { m.TargetKinds = nil },
		"unbounded":   func(m *ActionMandate) { m.MaxPerWindow, m.AggregateLimit = 0, 0 },
		"no window":   func(m *ActionMandate) { m.Window = 0 },
		"no currency": func(m *ActionMandate) { m.Currency = "" },
	} {
		m := testMandate()
		mut(&m)
		if err := m.Validate(); !errors.Is(err, ErrMandateInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func mandateHub(t *testing.T, now *time.Time) (*AddressedHub, StandingApproval) {
	t.Helper()
	h := NewAddressedHub(AddressedHubConfig{Now: func() time.Time { return *now }})
	s, err := h.GrantMandate(context.Background(), MandateGrant{Scope: "supplier-expedites", Mandate: testMandate()},
		Approver{Principal: UserPrincipal("olga")})
	if err != nil {
		t.Fatal(err)
	}
	return h, s
}

// U3: scope, recipient and payload restrictions; per-action cost.
func TestHub_MandateRestrictsScopeRecipientsAndPayload(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	h, s := mandateHub(t, &now)
	if s.Mandate.Version != 1 || s.ID != MandateID("expedite_order@1", "supplier-expedites") {
		t.Fatalf("granted: %+v", s)
	}
	for name, mut := range map[string]func(*MandateUse){
		"type":      func(u *MandateUse) { u.ActionType = "cancel_order@1" },
		"scope":     func(u *MandateUse) { u.TargetKind, u.TargetRecord = "invoice", "invoice/9" },
		"recipient": func(u *MandateUse) { u.Recipients = []string{"supplier:S-99"} },
		"parameter": func(u *MandateUse) { u.Parameters["priority"] = "low" },
		"cost":      func(u *MandateUse) { u.Cost = 101 },
		"currency":  func(u *MandateUse) { u.Currency = "USD" },
	} {
		u := testUse("act-"+name, 10)
		mut(&u)
		if _, err := h.ReserveMandate(ctx, s.ID, u); !errors.Is(err, ErrMandateOutOfScope) {
			t.Errorf("%s outside the mandate reserved: %v", name, err)
		}
	}
	r, err := h.ReserveMandate(ctx, s.ID, testUse("act-ok", 10))
	if err != nil || r.MandateVersion != 1 || len(r.Preconditions) != 1 || !r.ReservedAt.Equal(now) {
		t.Fatalf("inside the mandate: %+v %v", r, err)
	}
}

// U3: frequency and aggregate limits; a retry of the same action reserves
// once; a reused key with other values is refused.
func TestHub_MandateLimitsAndRetriesReserveOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	h, s := mandateHub(t, &now)
	for i := 0; i < 3; i++ {
		if _, err := h.ReserveMandate(ctx, s.ID, testUse(fmt.Sprintf("act-%d", i), 50)); err != nil {
			t.Fatal(err)
		}
		// The same logical action again: no second reservation.
		if _, err := h.ReserveMandate(ctx, s.ID, testUse(fmt.Sprintf("act-%d", i), 50)); err != nil {
			t.Fatalf("retry %d: %v", i, err)
		}
	}
	if _, err := h.ReserveMandate(ctx, s.ID, testUse("act-3", 50)); !errors.Is(err, ErrMandateLimit) {
		t.Fatalf("fourth in the window: %v", err)
	}
	if _, err := h.ReserveMandate(ctx, s.ID, testUse("act-0", 60)); !errors.Is(err, ErrMandateKeyReused) {
		t.Fatalf("reused key with another cost: %v", err)
	}
	// The window passes: frequency frees, the aggregate (150 of 250) still counts.
	now = now.Add(time.Hour + time.Second)
	if _, err := h.ReserveMandate(ctx, s.ID, testUse("act-4", 100)); err != nil {
		t.Fatalf("after the window: %v", err)
	}
	if _, err := h.ReserveMandate(ctx, s.ID, testUse("act-5", 1)); !errors.Is(err, ErrMandateLimit) {
		t.Fatalf("aggregate 250 exceeded: %v", err)
	}
}

// U3: revocation stops new reservations only — a retry of an action reserved
// before it still gets its reservation (the in-flight action completes).
func TestHub_MandateRevocationStopsNewReservationsOnly(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	h, s := mandateHub(t, &now)
	first, err := h.ReserveMandate(ctx, s.ID, testUse("act-1", 10))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.RevokeStanding(ctx, s.ID, Approver{Principal: UserPrincipal("olga")}, "supplier under review"); err != nil {
		t.Fatalf("the owner revokes: %v", err)
	}
	if _, err := h.ReserveMandate(ctx, s.ID, testUse("act-2", 10)); !errors.Is(err, ErrMandateInactive) {
		t.Fatalf("new action after revocation: %v", err)
	}
	if again, err := h.ReserveMandate(ctx, s.ID, testUse("act-1", 10)); err != nil || again.ReservedAt != first.ReservedAt {
		t.Fatalf("in-flight retry after revocation: %+v %v", again, err)
	}
}

// U3/B2: an agent can never grant or widen a mandate; a person who is neither
// the owner nor an operator cannot either; a change raises the version.
func TestHub_OnlyAPersonGrantsOrWidensAMandate(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	h, s := mandateHub(t, &now)
	wider := testMandate()
	wider.AggregateLimit = 1_000_000
	for _, by := range []Approver{
		{Principal: AgentPrincipal("planner")},
		{Principal: AgentPrincipal("planner"), Roles: []string{ApprovalRoleOperator}},
		{Principal: UserPrincipal("mallory")},
	} {
		if _, err := h.GrantMandate(ctx, MandateGrant{Scope: "supplier-expedites", Mandate: wider}, by); !errors.Is(err, ErrMandateGrantRefused) {
			t.Fatalf("%s widened the mandate: %v", by.Principal, err)
		}
	}
	got, _ := h.Standing(ctx, s.ID)
	if got.Mandate.AggregateLimit != 250 || got.Mandate.Version != 1 {
		t.Fatalf("mandate changed: %+v", got.Mandate)
	}
	ch, err := h.GrantMandate(ctx, MandateGrant{Scope: "supplier-expedites", Mandate: wider}, OperatorApprover("root"))
	if err != nil || ch.Mandate.Version != 2 {
		t.Fatalf("operator change: %+v %v", ch.Mandate, err)
	}
	if r, err := h.ReserveMandate(ctx, s.ID, testUse("act-v2", 10)); err != nil || r.MandateVersion != 2 {
		t.Fatalf("reservation version: %+v %v", r, err)
	}
}

// A mandate never pre-approves a hub request of its class, resource and scope.
func TestHub_MandateNeverPreApprovesARequest(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	cfg := DefaultApprovalPolicyConfig()
	cfg.Rules = append(cfg.Rules, ApprovalClassRule{Class: ActionMandateClass, Approvers: []string{"operator"}, AllowStanding: true})
	pol, err := NewConfigApprovalPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := NewAddressedHub(AddressedHubConfig{Policy: pol, Now: func() time.Time { return now }})
	if _, err := h.GrantMandate(ctx, MandateGrant{Scope: "kernel", Mandate: testMandate()}, Approver{Principal: UserPrincipal("olga")}); err != nil {
		t.Fatal(err)
	}
	it, err := h.Raise(ctx, ApprovalRequest{Kind: ActionMandateClass, ActionClass: ActionMandateClass, ToolName: "x",
		Resource: "action-type/expedite_order@1", Object: "o"})
	if err != nil || it.State == ApprovalApproved {
		t.Fatalf("a mandate pre-approved a request: %+v %v", it, err)
	}
}
