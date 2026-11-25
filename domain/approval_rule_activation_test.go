package domain

import (
	"context"
	"errors"
	"testing"
)

// ruleOwnersFake resolves every rule_activation item to a fixed set of owners,
// as the premium rules plugin's resolver does from the rule's record.
type ruleOwnersFake struct{ owners []PrincipalRef }

func (f ruleOwnersFake) AreaOwners(context.Context, ApprovalItem) ([]PrincipalRef, error) {
	return f.owners, nil
}

func (f ruleOwnersFake) AreaOwner(ctx context.Context, it ApprovalItem) (PrincipalRef, bool, error) {
	if len(f.owners) == 0 {
		return PrincipalRef{}, false, nil
	}
	return f.owners[0], true, nil
}

// ADR-0163 D6, ADR-0142 D18 (ENG-2915): a rule activation is routed to the
// owner of the rule's area through the area_owner resolver the rules plugin
// installs — a person, or every holder of an owning role — never pre-approved
// by a standing approval, and an operator who is not an owner cannot answer
// it under the shipped policy.
func TestDefaultApprovalPolicy_RuleActivationGoesToTheOwnerWithoutStanding(t *testing.T) {
	p, err := NewConfigApprovalPolicy(DefaultApprovalPolicyConfig())
	if err != nil {
		t.Fatal(err)
	}
	route, err := p.Route(context.Background(), ApprovalItem{Kind: ApprovalKindRuleActivation})
	if err != nil {
		t.Fatal(err)
	}
	if route.ActionClass != ApprovalKindRuleActivation || RulesString(route.Rules) != "area_owner" || route.AllowStanding {
		t.Fatalf("route = %+v", route)
	}
	lead, deputy := UserPrincipal("quality-lead"), UserPrincipal("deputy")
	h := NewAddressedHub(AddressedHubConfig{})
	h.SetAreaOwners(ApprovalKindRuleActivation, ruleOwnersFake{owners: []PrincipalRef{lead, deputy}})
	it, err := h.Raise(context.Background(), ApprovalRequest{Kind: ApprovalKindRuleActivation, Object: "r@2#abc", AgentID: "proposer"})
	if err != nil || it.State != ApprovalPending || it.AllowStanding {
		t.Fatalf("raise: %+v %v", it, err)
	}
	if _, err := h.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, By: OperatorApprover("op-1")}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("an operator who is not an owner answered: %v", err)
	}
	if _, err := h.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, Standing: true, By: Approver{Principal: lead}}); !errors.Is(err, ErrStandingNotAllowed) {
		t.Fatalf("a standing approval of a rule activation: %v", err)
	}
	if got, err := h.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: deputy}}); err != nil || got.State != ApprovalApproved {
		t.Fatalf("a holder of the owning role approves: %+v %v", got, err)
	}
}

// Without the rules plugin's resolver nobody can answer a rule activation
// (fail closed): the raise is refused or the item has no addressee.
func TestDefaultApprovalPolicy_RuleActivationWithoutAResolverAddressesNobody(t *testing.T) {
	h := NewAddressedHub(AddressedHubConfig{})
	owner := UserPrincipal("quality-lead")
	it, err := h.Raise(context.Background(), ApprovalRequest{Kind: ApprovalKindRuleActivation, Object: "r@2#abc",
		Beneficiary: owner, AgentID: "proposer"})
	if err != nil || it.State != ApprovalPending {
		return
	}
	if _, err := h.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: owner}}); !errors.Is(err, ErrApprovalNotAddressee) {
		t.Fatalf("answered without a resolver: %v", err)
	}
}
