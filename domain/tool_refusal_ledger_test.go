package domain

import (
	"context"
	"encoding/json"
	"testing"
)

// CAMBR-DF76: a refused tool call leaves an entry in the run ledger, so a
// person reading the run sees what the agent tried and why it was refused.
//
// ENGINE-REQ-52: The engine shall refuse a tool call that has no grant, and a
// grant-store error shall deny the call.
//
// Given an agent without a grant for send_email
// When the agent calls send_email
// Then the call is refused and the ledger records the refusal
//
// Scenario: ENGINE-REQ-52 No grant, no call
func TestToolExecutor_UngrantedCallRefusalIsInTheRunLedger(t *testing.T) {
	reg := NewInMemoryToolRegistry()
	reg.Register(SystemTool{Name: "send_email", Effects: []ToolEffect{EffectWrite, EffectEgressSend}})
	reg.Register(SystemTool{Name: "crm_get", Effects: []ToolEffect{EffectRead}})
	h := &fakeHandler{result: []byte(`{}`)}
	led := &recordingLedger{}
	e, err := NewToolExecutor(
		ToolExecutorControls{Registry: reg, Grants: grantStore("agent-hr", ToolGrant{Tool: "crm_get"}), Authz: AllowAllAuthorizer{}},
		ToolExecutor{Handler: h, Ledger: led, InlineThreshold: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	prov := LedgerProvenance{ConversationID: "c", TurnID: "m", RunID: "r", StepIndex: 1, Owner: "alice"}
	ctx := WithLedgerProvenance(context.Background(), prov)
	out := e.Execute(ctx, ToolCallRequest{AgentID: "agent-hr", ToolName: "send_email", ArgsJSON: []byte(`{"to":"x@example.com"}`)})
	if !out.Denied || h.called {
		t.Fatalf("send_email without a grant ran: %+v", out)
	}
	for _, r := range led.recs {
		if r.ToolName != "send_email" || r.Provenance.RunID != "r" {
			continue
		}
		var body struct {
			Refused string `json:"refused"`
		}
		if err := json.Unmarshal(r.Body, &body); err != nil || body.Refused != out.DenyReason {
			t.Fatalf("the refusal entry must carry the reason %q: %s", out.DenyReason, r.Body)
		}
		if r.Kind != LedgerToolResult {
			t.Fatalf("the refusal is a tool result of the call, got kind %q", r.Kind)
		}
		return
	}
	t.Fatalf("the refusal of send_email is not in the run ledger (%d records)", len(led.recs))
}

// An operator ScopeSystem call is audited by the operator command handler, not
// the run ledger; a refused one stays out of it too (recordToLedger's rule).
func TestToolExecutor_SystemRefusalIsNotInTheRunLedger(t *testing.T) {
	reg := NewInMemoryToolRegistry()
	led := &recordingLedger{}
	e, err := NewToolExecutor(
		ToolExecutorControls{Registry: reg, Grants: grantStore("op"), Authz: AllowAllAuthorizer{}},
		ToolExecutor{Handler: &fakeHandler{}, Ledger: led, InlineThreshold: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithLedgerProvenance(context.Background(), LedgerProvenance{RunID: "r"})
	out := e.Execute(ctx, ToolCallRequest{AgentID: "op", ToolName: "no_such_tool", ArgsJSON: []byte(`{}`), System: true})
	if !out.Denied && out.Error == "" {
		t.Fatalf("an unknown tool must not run: %+v", out)
	}
	if len(led.recs) != 0 {
		t.Fatalf("a system call's refusal must not be in the run ledger: %d records", len(led.recs))
	}
}
