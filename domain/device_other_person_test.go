package domain

import (
	"context"
	"strings"
	"testing"
)

// ENGINE-REQ-58: The engine shall bind a device-located tool to the person
// who enrolled the device, and refuse it to anyone else.
//
// Given a device enrolled by person A
// When an agent serving person B asks for a tool of that device
// Then the kernel refuses the call
//
// Real path: the kernel's tool executor over the live fleet, as an agent call
// reaches it. Person A's machine is live and offers read_file; the agent's
// task serves person B. A's own call reaches the machine, so the refusal is
// about B, not a dead device.
//
// Scenario: ENGINE-REQ-58 Another person cannot reach the device
func TestAcceptance_AnotherPersonCannotReachTheDevice(t *testing.T) {
	t.Parallel()
	f := NewInMemoryFleet()
	if err := f.RegisterWorker(WorkerRegistration{
		Machine: "laptop-7", Owner: UserPrincipal("ayse"),
		Tools:   []SystemTool{{Name: "read_file", Description: "Read one file.", Effects: []ToolEffect{EffectRead}}},
		Consent: ConsentAuto,
	}); err != nil {
		t.Fatalf("enrol: %v", err)
	}
	f.SetLive("laptop-7", true)
	e := contributionExec(f)
	var decisions []AccessDecision
	e.FleetDecisions = func(d AccessDecision) { decisions = append(decisions, d) }
	call := func(person string) ToolCallResponse {
		ctx := WithTaskBeneficiary(context.Background(), UserPrincipal(person))
		return e.Execute(ctx, ToolCallRequest{AgentID: "assistant", ToolName: "local:laptop-7/read_file", ArgsJSON: []byte(`{}`)})
	}

	if r := call("ayse"); r.Denied {
		t.Fatalf("the enrolling person's own call was refused: %s", r.DenyReason)
	}
	r := call("burak")
	if !r.Denied {
		t.Fatalf("an agent serving another person reached the device: %+v", r)
	}
	if strings.Contains(r.DenyReason, "ayse") {
		t.Errorf("the refusal names the device's owner: %q", r.DenyReason)
	}
	last := decisions[len(decisions)-1]
	if last.Allowed || last.Reason != ReasonWorkerNotOwned {
		t.Errorf("the refusal is not recorded as a not-owned decision: %+v", last)
	}
}
