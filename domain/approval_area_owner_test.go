package domain

import (
	"context"
	"errors"
	"testing"
)

// areaOwnersFunc adapts a function to ApprovalAreaOwners.
type areaOwnersFunc func(ctx context.Context, it ApprovalItem) (PrincipalRef, bool, error)

func (f areaOwnersFunc) AreaOwner(ctx context.Context, it ApprovalItem) (PrincipalRef, bool, error) {
	return f(ctx, it)
}

func areaOwnerHub(t *testing.T) *AddressedHub {
	t.Helper()
	cfg, err := DefaultApprovalPolicyConfig().WithDeclared([]ApprovalClassRule{{Class: "area_test", Approvers: []string{"area_owner"}}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewConfigApprovalPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return NewAddressedHub(AddressedHubConfig{Policy: p})
}

func TestParseApprovalRule_AreaOwner(t *testing.T) {
	r, err := ParseApprovalRule("area_owner")
	if err != nil || r.Kind != ApprovalRuleAreaOwner || r.String() != "area_owner" {
		t.Fatalf("parse area_owner: %+v %v", r, err)
	}
	if _, err := ParseApprovalRule("area_owner:x"); err == nil {
		t.Fatal("area_owner takes no value")
	}
}

// ADR-0165 D6: an area_owner rule is answered by the person the class's
// resolver names as the owner of the item's area, at answer time — not by the
// beneficiary, not by an operator, and by nobody without a resolver.
func TestAddressedHub_AreaOwnerRule(t *testing.T) {
	ctx := context.Background()
	h := areaOwnerHub(t)
	req := ApprovalRequest{Kind: "area_test", ActionClass: "area_test", Object: "model/m@1#h", Beneficiary: UserPrincipal("someone")}

	// No resolver: the request fails closed at raise, visibly.
	it, err := h.Raise(ctx, req)
	if err != nil || it.State != ApprovalUnroutable {
		t.Fatalf("raise without a resolver: %+v %v", it, err)
	}

	owner := UserPrincipal("area-lead")
	current := owner
	resolveErr := error(nil)
	h.SetAreaOwners("area_test", areaOwnersFunc(func(_ context.Context, got ApprovalItem) (PrincipalRef, bool, error) {
		if got.Object != req.Object {
			t.Errorf("resolver saw object %q", got.Object)
		}
		return current, !current.IsZero(), resolveErr
	}))
	req.Object = "model/m@1#h"
	req.Resource = "model/m-2"
	it, err = h.Raise(ctx, req)
	if err != nil || it.State != ApprovalPending || RulesString(it.Rules) != "area_owner" {
		t.Fatalf("raise with a resolver: %+v %v", it, err)
	}
	for _, by := range []Approver{{Principal: UserPrincipal("someone")}, OperatorApprover("op-1"), {Principal: AgentPrincipal("trainer")}} {
		if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: by}); !errors.Is(err, ErrApprovalNotAddressee) {
			t.Fatalf("%s answered an area_owner item: %v", by.Principal, err)
		}
	}
	// A resolver error and an owner that is no person both fail closed.
	resolveErr = errors.New("registry down")
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: owner}}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("answered while the resolver errs: %v", err)
	}
	resolveErr = nil
	current = PrincipalRef{Kind: PrincipalSystem, ID: "kernel"}
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: owner}}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("answered while the owner is no person: %v", err)
	}
	// The area changed hands: the new owner answers, resolved at answer time.
	current = UserPrincipal("new-lead")
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: owner}}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("the former owner answered: %v", err)
	}
	got, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: current}})
	if err != nil || got.State != ApprovalApproved {
		t.Fatalf("the area owner approves: %+v %v", got, err)
	}
}

// areaOwnerSet resolves an area to several people (ApprovalAreaOwnerSet).
type areaOwnerSet struct {
	owners []PrincipalRef
	err    error
}

func (s *areaOwnerSet) AreaOwner(context.Context, ApprovalItem) (PrincipalRef, bool, error) {
	return UserPrincipal("never-asked"), true, nil
}

func (s *areaOwnerSet) AreaOwners(context.Context, ApprovalItem) ([]PrincipalRef, error) {
	return s.owners, s.err
}

// ADR-0179 D7: an area owned by a role is answered by any person who holds
// it; the set form replaces AreaOwner, keeps non-persons out and fails
// closed on an error or an empty set.
func TestAddressedHub_AreaOwnerSet(t *testing.T) {
	ctx := context.Background()
	h := areaOwnerHub(t)
	set := &areaOwnerSet{owners: []PrincipalRef{UserPrincipal("ana"), {Kind: PrincipalSystem, ID: "kernel"}, UserPrincipal("ben")}}
	h.SetAreaOwners("area_test", set)
	raise := func() ApprovalItem {
		t.Helper()
		it, err := h.Raise(ctx, ApprovalRequest{Kind: "area_test", ActionClass: "area_test", Object: "metric/m@1"})
		if err != nil || it.State != ApprovalPending {
			t.Fatalf("raise: %+v %v", it, err)
		}
		return it
	}
	it := raise()
	for _, by := range []Approver{{Principal: UserPrincipal("never-asked")}, {Principal: PrincipalRef{Kind: PrincipalSystem, ID: "kernel"}}, OperatorApprover("op")} {
		if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: by}); !errors.Is(err, ErrApprovalNotAddressee) {
			t.Fatalf("%s answered: %v", by.Principal, err)
		}
	}
	set.err = errors.New("directory down")
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: UserPrincipal("ben")}}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("answered while the resolver errs: %v", err)
	}
	set.err = nil
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: UserPrincipal("ben")}}); err != nil {
		t.Fatalf("a holder of the role answers: %v", err)
	}
	set.owners = nil
	it = raise()
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: UserPrincipal("ana")}}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("answered with nobody holding the role: %v", err)
	}
}
