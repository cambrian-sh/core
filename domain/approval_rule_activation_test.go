package domain

import (
	"context"
	"errors"
	"testing"
)

// ADR-0163 D6: a rule activation is routed to the rule's owner (the item's
// beneficiary, the self rule), never pre-approved by a standing approval, and
// an operator who is not the owner cannot answer it under the shipped policy.
func TestDefaultApprovalPolicy_RuleActivationGoesToTheOwnerWithoutStanding(t *testing.T) {
	p, err := NewConfigApprovalPolicy(DefaultApprovalPolicyConfig())
	if err != nil {
		t.Fatal(err)
	}
	route, err := p.Route(context.Background(), ApprovalItem{Kind: ApprovalKindRuleActivation})
	if err != nil {
		t.Fatal(err)
	}
	if route.ActionClass != ApprovalKindRuleActivation || RulesString(route.Rules) != "self" || route.AllowStanding {
		t.Fatalf("route = %+v", route)
	}
	h := NewAddressedHub(AddressedHubConfig{})
	owner := UserPrincipal("quality-lead")
	it, err := h.Raise(context.Background(), ApprovalRequest{Kind: ApprovalKindRuleActivation, Object: "r@2#abc", Beneficiary: owner, AgentID: "proposer"})
	if err != nil || it.State != ApprovalPending || it.AllowStanding {
		t.Fatalf("raise: %+v %v", it, err)
	}
	if _, err := h.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, By: OperatorApprover("op-1")}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("an operator who is not the owner answered: %v", err)
	}
	if _, err := h.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, Standing: true, By: Approver{Principal: owner}}); !errors.Is(err, ErrStandingNotAllowed) {
		t.Fatalf("a standing approval of a rule activation: %v", err)
	}
	if got, err := h.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: owner}}); err != nil || got.State != ApprovalApproved {
		t.Fatalf("the owner approves: %+v %v", got, err)
	}
}
