package domain

import (
	"context"
	"reflect"
	"testing"
)

// ADR-0167 agent_form (owner decision 2026-11-22, ENG-2498): a step lease
// bound to its tools reaches only those; an unbound lease is unaffected; a
// forgotten lease is unbound again.
func TestStepToolLeases_BindForgetAllows(t *testing.T) {
	s := NewStepToolLeases()
	if _, bound := s.AllowsLease("step-1", "read"); bound {
		t.Fatal("an unbound lease must not be bound")
	}
	s.BindStepTools("step-1", []string{"read", "", "query"})
	if in, bound := s.AllowsLease("step-1", "read"); !bound || !in {
		t.Fatalf("bound tool: inside=%v bound=%v", in, bound)
	}
	if in, bound := s.AllowsLease("step-1", "write"); !bound || in {
		t.Fatalf("tool outside the step: inside=%v bound=%v", in, bound)
	}
	if got, _ := s.StepTools("step-1"); !reflect.DeepEqual(got, []string{"query", "read"}) {
		t.Fatalf("step tools = %v", got)
	}
	s.BindStepTools("", []string{"read"}) // ignored
	s.ForgetStepTools("step-1")
	if _, bound := s.AllowsLease("step-1", "write"); bound {
		t.Fatal("a forgotten lease must be unbound")
	}
	var nilScope *StepToolLeases
	nilScope.BindStepTools("x", []string{"a"})
	if _, bound := nilScope.AllowsLease("x", "a"); bound {
		t.Fatal("a nil scope binds nothing")
	}
}

// I1 at the kernel's enforcement point: the executor, constructed with the
// step scope in its lease ceiling, refuses a call on a step lease to a tool
// outside the step's tools with the lease denial, and still serves a call to
// a step tool. The agent holds grants to both: the bound is the lease's.
func TestStepToolLeases_ExecutorRefusesOutsideTheStep(t *testing.T) {
	steps := NewStepToolLeases()
	r := newGateRig(t, func(c *ToolExecutorControls, _ *ToolExecutor) {
		c.LeaseCeiling = ChainLeaseCeilings(NewComposedLeases(), steps)
	})
	steps.BindStepTools("step-lease", []string{"mcp:crm/read"})

	out := r.e.Execute(gateCtx(), ToolCallRequest{AgentID: "a", ToolName: "mcp:crm/write", SessionTokenID: "step-lease",
		ArgsJSON: []byte(`{}`)})
	if !out.Denied || out.DenyReason != LeaseToolDenyReason {
		t.Fatalf("call outside the step: denied=%v reason=%q, want %q", out.Denied, out.DenyReason, LeaseToolDenyReason)
	}
	if r.h.calls != 0 {
		t.Fatal("the refused tool ran")
	}
	if out := r.e.Execute(gateCtx(), ToolCallRequest{AgentID: "a", ToolName: "mcp:crm/read", SessionTokenID: "step-lease",
		ArgsJSON: []byte(`{}`)}); out.Denied || out.Error != "" {
		t.Fatalf("step tool refused: %+v", out)
	}
	// The same agent on another lease is not held to the step's tools.
	if out := r.e.Execute(context.Background(), ToolCallRequest{AgentID: "a", ToolName: "mcp:crm/write", SessionTokenID: "other",
		ArgsJSON: []byte(`{}`)}); out.DenyReason == LeaseToolDenyReason {
		t.Fatal("an unbound lease was held to a step's tools")
	}
}
