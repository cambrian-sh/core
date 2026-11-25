package domain

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Per-action approvals bound to the exact payload (ADR-0169 D3) and the
// approver fence (A1) on the hub.

const boundClass = "action_approval_test"

// fenceFunc is an ApprovalAccess from a function.
type fenceFunc func(PrincipalRef, ApprovalBinding) bool

func (f fenceFunc) MaySee(_ context.Context, p PrincipalRef, b ApprovalBinding) (bool, error) {
	return f(p, b), nil
}

func everyoneSees() ApprovalAccess {
	return fenceFunc(func(PrincipalRef, ApprovalBinding) bool { return true })
}

func boundHub(t *testing.T, access ApprovalAccess, now *time.Time, approvers ...string) *AddressedHub {
	t.Helper()
	cfg := DefaultApprovalPolicyConfig()
	cfg.Rules = append(cfg.Rules, ApprovalClassRule{Class: boundClass, Approvers: approvers, AllowStanding: true})
	pol, err := NewConfigApprovalPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return NewAddressedHub(AddressedHubConfig{People: AllPeopleActive{}, Policy: pol, Access: access, Now: func() time.Time { return *now }})
}

func testBinding(now time.Time) ApprovalBinding {
	return ApprovalBinding{PayloadHash: "sha256:aa", Namespace: "default", Subject: "machine/M3", TargetSystem: "erp:odoo",
		TargetKind: "equipment", TargetRecord: "equipment/42", TargetVersion: "ev_1", PolicyVersion: "risk:1",
		Cost: 12.5, Currency: "EUR", ValidUntil: now.Add(time.Hour)}
}

func boundRequest(b ApprovalBinding) ApprovalRequest {
	return ApprovalRequest{Kind: boundClass, ActionClass: boundClass, ToolName: boundClass, AgentID: "planner",
		Object: "action/act-1", Resource: "action-type/expedite_order@1", Binding: &b, Timeout: 24 * time.Hour}
}

func TestApprovalBinding_Validate(t *testing.T) {
	now := time.Now()
	if err := testBinding(now).Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*ApprovalBinding){
		"payload":  func(b *ApprovalBinding) { b.PayloadHash = "" },
		"version":  func(b *ApprovalBinding) { b.TargetVersion = "" },
		"policy":   func(b *ApprovalBinding) { b.PolicyVersion = "" },
		"expiry":   func(b *ApprovalBinding) { b.ValidUntil = time.Time{} },
		"currency": func(b *ApprovalBinding) { b.Currency = "" },
		"negative": func(b *ApprovalBinding) { b.Cost = -1 },
	} {
		b := testBinding(now)
		mut(&b)
		if err := b.Validate(); !errors.Is(err, ErrApprovalBindingInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// U2 on the hub: each material change is a new approval and the old one does
// not authorize it; a passed validity does not authorize; a retry with a fresh
// validity joins the pending item.
func TestHub_BoundApprovalAuthorizesOnlyItsBinding(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	h := boundHub(t, everyoneSees(), &now, "person:alice")
	b := testBinding(now)
	it, err := h.Raise(ctx, boundRequest(b))
	if err != nil || it.State != ApprovalPending || it.Binding == nil {
		t.Fatalf("raise: %+v %v", it, err)
	}
	if it.AllowStanding {
		t.Fatal("a bound approval allows standing")
	}
	// A retry a minute later (fresh validity) joins the same item.
	now = now.Add(time.Minute)
	retry := b
	retry.ValidUntil = now.Add(time.Hour)
	again, err := h.Raise(ctx, boundRequest(retry))
	if err != nil || again.ID != it.ID {
		t.Fatalf("retry raised a second item: %s vs %s (%v)", again.ID, it.ID, err)
	}
	if _, err := h.AuthorizeBound(ctx, it.ID, b); !errors.Is(err, ErrApprovalNotApproved) {
		t.Fatalf("pending authorizes: %v", err)
	}
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: UserPrincipal("alice")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.AuthorizeBound(ctx, it.ID, b); err != nil {
		t.Fatalf("the approved binding does not authorize: %v", err)
	}
	// An approved, still valid binding: a retried raise returns it.
	if same, err := h.Raise(ctx, boundRequest(retry)); err != nil || same.ID != it.ID || same.State != ApprovalApproved {
		t.Fatalf("retry after approval: %+v %v", same, err)
	}
	for name, mut := range map[string]func(*ApprovalBinding){
		"payload":        func(x *ApprovalBinding) { x.PayloadHash = "sha256:bb" },
		"target version": func(x *ApprovalBinding) { x.TargetVersion = "ev_2" },
		"target record":  func(x *ApprovalBinding) { x.TargetRecord = "equipment/43" },
		"policy version": func(x *ApprovalBinding) { x.PolicyVersion = "risk:2" },
		"cost":           func(x *ApprovalBinding) { x.Cost = 99 },
	} {
		changed := b
		mut(&changed)
		if _, err := h.AuthorizeBound(ctx, it.ID, changed); !errors.Is(err, ErrApprovalBindingChanged) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s change authorized or unnamed: %v", name, err)
		}
		// ... and raising it is a new approval, not the approved one.
		fresh, err := h.Raise(ctx, boundRequest(changed))
		if err != nil || fresh.ID == it.ID || fresh.State != ApprovalPending {
			t.Errorf("%s change reused the approval: %+v %v", name, fresh, err)
		}
	}
	now = b.ValidUntil
	if _, err := h.AuthorizeBound(ctx, it.ID, b); !errors.Is(err, ErrApprovalBindingExpired) {
		t.Fatalf("expired approval authorizes: %v", err)
	}
}

// B2 on the hub: an agent cannot approve an action — its own or another's —
// even when a rule names it; the refusal is an error, nothing changes.
func TestHub_AgentNeverApprovesAnAction(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	h := boundHub(t, everyoneSees(), &now, "person:planner", "operator")
	it, err := h.Raise(ctx, boundRequest(testBinding(now)))
	if err != nil {
		t.Fatal(err)
	}
	for _, by := range []Approver{
		{Principal: AgentPrincipal("planner")},                                       // the proposing agent
		{Principal: AgentPrincipal("helper"), Roles: []string{ApprovalRoleOperator}}, // an agent with the role
	} {
		if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: by}); !errors.Is(err, ErrApprovalNotAddressee) {
			t.Fatalf("%s approved an action: %v", by.Principal, err)
		}
	}
	if got, _ := h.Get(ctx, it.ID); got.State != ApprovalPending {
		t.Fatalf("state moved: %s", got.State)
	}
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: OperatorApprover("root")}); err != nil {
		t.Fatalf("a person operator: %v", err)
	}
}

// A1 on the hub: an approver the fence hides the payload from cannot answer
// and is not delivered the item; the next allowed approver can.
func TestHub_ApproverFenceRoutesToTheNextAllowedApprover(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	fence := fenceFunc(func(p PrincipalRef, _ ApprovalBinding) bool { return p.ID != "bob" })
	h := boundHub(t, fence, &now, "person:bob", "person:alice")
	bobCh, stopBob := h.Watch(ApprovalWatch{For: Approver{Principal: UserPrincipal("bob")}})
	defer stopBob()
	aliceCh, stopAlice := h.Watch(ApprovalWatch{For: Approver{Principal: UserPrincipal("alice")}})
	defer stopAlice()
	it, err := h.Raise(ctx, boundRequest(testBinding(now)))
	if err != nil || it.State != ApprovalPending {
		t.Fatalf("raise: %+v %v", it, err)
	}
	select {
	case ev := <-bobCh:
		t.Fatalf("bob was shown the item: %+v", ev)
	default:
	}
	select {
	case ev := <-aliceCh:
		if ev.Item.ID != it.ID || !ev.Answerable {
			t.Fatalf("alice's delivery: %+v", ev)
		}
	default:
		t.Fatal("alice was not shown the item")
	}
	if ok, why := h.Answerable(ctx, it, Approver{Principal: UserPrincipal("bob")}); ok || !strings.Contains(why, "may not see") {
		t.Fatalf("bob answerable: %v %q", ok, why)
	}
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: UserPrincipal("bob")}}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("bob answered: %v", err)
	}
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: UserPrincipal("alice")}}); err != nil {
		t.Fatalf("alice: %v", err)
	}
}

// ADR-0169 D14: a bound approval whose rules name only persons the fence
// keeps out fails closed at once, so an escalation skips that step. A rule
// whose approvers cannot be listed (the operators) stays pending.
func TestHub_BoundApprovalAllApproversFencedFailsClosedAtOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	fence := fenceFunc(func(p PrincipalRef, _ ApprovalBinding) bool { return p.ID == "olga" })
	h := boundHub(t, fence, &now, "relationship:supervisor", "person:bob")
	h.SetRelationships(relMap{"supervisor": {"ann": {"sam"}}})
	req := boundRequest(testBinding(now))
	req.Beneficiary = UserPrincipal("ann")
	it, err := h.Raise(ctx, req)
	if err != nil || it.State != ApprovalUnroutable || !strings.Contains(it.Detail, "approver fence") {
		t.Fatalf("every approver fenced: %+v %v", it, err)
	}
	// One named person who may see keeps it pending.
	h2 := boundHub(t, fence, &now, "relationship:supervisor", "person:olga")
	h2.SetRelationships(relMap{"supervisor": {"ann": {"sam"}}})
	if it, err := h2.Raise(ctx, req); err != nil || it.State != ApprovalPending {
		t.Fatalf("one approver may see: %+v %v", it, err)
	}
	// The operators cannot be listed: pending, the answer-time fence decides.
	h3 := boundHub(t, fence, &now, "operator")
	if it, err := h3.Raise(ctx, req); err != nil || it.State != ApprovalPending {
		t.Fatalf("operators: %+v %v", it, err)
	}
}

// Without the fence installed a bound request fails closed, visibly; a bound
// approval cannot be answered with a standing grant.
func TestHub_BoundApprovalFailsClosedWithoutFenceAndRefusesStanding(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	none := boundHub(t, nil, &now, "person:alice")
	it, err := none.Raise(ctx, boundRequest(testBinding(now)))
	if err != nil || it.State != ApprovalUnroutable || !strings.Contains(it.Detail, "fence") {
		t.Fatalf("no fence: %+v %v", it, err)
	}
	h := boundHub(t, everyoneSees(), &now, "person:alice")
	it, err = h.Raise(ctx, boundRequest(testBinding(now)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, Standing: true, By: Approver{Principal: UserPrincipal("alice")}}); !errors.Is(err, ErrStandingNotAllowed) {
		t.Fatalf("standing answer to a bound approval: %v", err)
	}
	bad := testBinding(now)
	bad.TargetVersion = ""
	if _, err := h.Raise(ctx, boundRequest(bad)); !errors.Is(err, ErrApprovalBindingInvalid) {
		t.Fatalf("invalid binding raised: %v", err)
	}
}

// The objects fence: the approver must see the subject and the target record
// holding the bound version.
func TestObjectsApprovalAccess(t *testing.T) {
	ctx := context.Background()
	b := testBinding(time.Now())
	objs := fakeObjects{m: map[string]map[string]ObjectView{
		"alice": {"machine/M3": {}, "equipment/42": {Properties: []ObjectProperty{{Source: "erp:odoo", EvidenceID: "ev_1"}}}},
		"bob":   {"machine/M3": {}, "equipment/42": {Properties: []ObjectProperty{{Source: "erp:odoo", EvidenceID: "ev_0"}}}},
		"carol": {"equipment/42": {Properties: []ObjectProperty{{Source: "erp:odoo", EvidenceID: "ev_1"}}}},
	}}
	f := ObjectsApprovalAccess(objs)
	for who, want := range map[string]bool{"alice": true, "bob": false, "carol": false, "dan": false} {
		if got, err := f.MaySee(ctx, UserPrincipal(who), b); err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", who, got, err, want)
		}
	}
	if ObjectsApprovalAccess(nil) != nil {
		t.Fatal("a nil seam gave a fence")
	}
}

// fakeObjects answers GetObject per principal id; the other methods are unused.
type fakeObjects struct {
	Objects
	m map[string]map[string]ObjectView
}

func (f fakeObjects) GetObject(_ context.Context, p PrincipalRef, _, id string) (ObjectView, error) {
	v, ok := f.m[p.ID][id]
	if !ok {
		return ObjectView{}, ErrObjectNotFound
	}
	v.EntityID = id
	return v, nil
}
