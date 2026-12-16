package domain

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Scenario: ENGINE-REQ-6 Approval survives restart
// Given an action waiting for approval addressed to the finance lead
// When the kernel restarts
// Then the approval is still pending, still addressed to the finance lead, and approving it runs the action once
//
// Kernel run 1 and run 2 are two hubs and two tool executors over the same
// durable approval and action stores; run 1 dies while its caller waits.
func TestAcceptance_EngineReq6_ApprovalSurvivesRestart(t *testing.T) {
	cfg := DefaultApprovalPolicyConfig()
	for i := range cfg.Rules {
		if cfg.Rules[i].Class == "payment" {
			cfg.Rules[i] = ApprovalClassRule{Class: "payment", Approvers: []string{"role:finance_lead"}}
		}
	}
	cfg.ToolClasses = map[string]string{"pay_invoice": "payment"}
	policy, err := NewConfigApprovalPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	financeLead := Approver{Principal: UserPrincipal("fiona"), Roles: []string{"finance_lead"}}
	store, actions := NewMemoryApprovalStore(), NewMemActionRecordStore()
	reg := NewInMemoryToolRegistry()
	reg.Register(SystemTool{Name: "pay_invoice", Dangerous: true, Effects: []ToolEffect{EffectWrite}})
	grants := grantStore("assistant", ToolGrant{Tool: "pay_invoice"})
	const args = `{"invoice":"INV-118","amount":1250}`
	hubCfg := func() AddressedHubConfig {
		return AddressedHubConfig{Store: store, ActionRecords: actions, Policy: policy, RoleHolders: StoredApprovalRoles{},
			People: AllPeopleActive{}, DefaultTimeout: time.Minute}
	}

	// Kernel run 1: the call waits for the finance lead, then the process dies.
	h1 := NewAddressedHub(hubCfg())
	run1 := &recoveryHandler{}
	e1 := newExec(reg, grants, run1)
	e1.approval = h1
	ch, cancel := h1.Watch(ApprovalWatch{For: financeLead})
	ctx, die := context.WithCancel(WithConversationOwner(WithConversationID(context.Background(), "conv-1"), "alice"))
	done := make(chan ToolCallResponse, 1)
	go func() {
		done <- e1.Execute(ctx, ToolCallRequest{AgentID: "assistant", ToolName: "pay_invoice", ArgsJSON: []byte(args), SessionTokenID: "lease-1"})
	}()
	raised := nextRaised(t, ch)
	cancel()
	die()
	<-done
	// A crash runs no deferred code: undo the withdraw the cancel caused.
	raised.State = ApprovalPending
	if err := store.PutApproval(context.Background(), raised); err != nil {
		t.Fatal(err)
	}
	if len(run1.calls()) != 0 {
		t.Fatal("run 1 ran the action without an approval")
	}

	// Kernel run 2 over the same stores.
	h2 := NewAddressedHub(hubCfg())
	run2 := &recoveryHandler{}
	e2 := newExec(reg, grants, run2)
	e2.approval = h2
	h2.RecoverWith(ApprovalIntentTool, e2.ApprovalRecoverer(func() PrincipalDirectory { return fakeDirectory{"alice": true} }))

	pending, err := h2.List(context.Background(), ApprovalQuery{States: []ApprovalState{ApprovalPending}})
	if err != nil || len(pending) != 1 || pending[0].ID != raised.ID {
		t.Fatalf("pending after restart = %+v, %v", pending, err)
	}
	it := pending[0]
	if it.RuleSummary() != "role:finance_lead" {
		t.Fatalf("after restart the approval is addressed to %q, want role:finance_lead", it.RuleSummary())
	}
	if ok, _ := h2.Answerable(context.Background(), it, financeLead); !ok {
		t.Fatal("the finance lead cannot answer the approval after restart")
	}
	if ok, _ := h2.Answerable(context.Background(), it, OperatorApprover("op")); ok {
		t.Fatal("an operator who is not the finance lead can answer the approval")
	}

	if _, err := h2.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, By: financeLead}); err != nil {
		t.Fatalf("the finance lead's approve after restart: %v", err)
	}
	if _, err := h2.Answer(context.Background(), it.ID, ApprovalAnswer{Approved: true, By: financeLead}); !errors.Is(err, ErrApprovalResolved) {
		t.Fatalf("a second approve: %v, want ErrApprovalResolved", err)
	}
	if calls := run2.calls(); len(calls) != 1 || calls[0] != args {
		t.Fatalf("the action ran %d times (%q), want once", len(calls), calls)
	}
}
