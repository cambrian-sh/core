package domain

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ENGINE-REQ-57: The engine shall ask the person on the machine before a
// step reads a file that needs consent, and shall park the step while the
// machine is offline.
//
// Given an agent step that reads ~/Documents/budget.xlsx on a person's machine
// When the step runs
// Then the person sees a consent prompt and the file is read only after "allow"
//
// Real path: the kernel's tool executor, the worker hub the person's machine
// polls, and the consent hub the person's chat surface answers. The machine's
// consent setting asks for every step (any_surface). The machine records when
// it is handed the step; the prompt records when the person answers.
//
// Scenario: ENGINE-REQ-57 Consent before read
func TestAcceptance_LocalReadWaitsForThePersonsAllow(t *testing.T) {
	t.Parallel()
	h := hubForTest()
	ctrl := newConsentHub(2 * time.Second)
	e, decisions := consentExec(h, ctrl)
	person := UserPrincipal("ayse")
	var handedOver, allowedBeforeRead atomic.Bool
	prompts, stop := answerPrompts(ctrl, ConsentPromptApprove, func(p ConsentPrompt) ConsentAnswer {
		allowedBeforeRead.Store(!handedOver.Load())
		return ConsentAnswer{Approved: true, AnsweredBy: "chat"}
	})
	defer stop()

	reg := WorkerRegistration{Machine: "home-pc", Owner: person, Tools: readFileManifest, Consent: ConsentAnySurface}
	served := serveSteps(t, h, reg, func(s WorkerStep) {
		handedOver.Store(true)
		_ = h.Report("home-pc", s.ID, []byte(`{"bytes":4096}`), "")
	})
	waitLive(t, h, person, "home-pc")

	ctx := WithTaskBeneficiary(context.Background(), person)
	resp := e.Execute(ctx, ToolCallRequest{AgentID: "assistant", ToolName: "local:home-pc/read_file",
		ArgsJSON: []byte(`{"path":"~/Documents/budget.xlsx"}`)})
	if resp.Denied || resp.Error != "" {
		t.Fatalf("the allowed read failed: %+v", resp)
	}
	step := <-served
	if !strings.Contains(string(step.ArgsJSON), "budget.xlsx") {
		t.Fatalf("the machine got another step: %+v", step)
	}
	ps := prompts.ofKind(ConsentPromptApprove)
	if len(ps) != 1 || ps[0].Beneficiary != person {
		t.Fatalf("the person saw %d consent prompts (%+v), want one addressed to them", len(ps), ps)
	}
	if !allowedBeforeRead.Load() {
		t.Fatal("the machine was handed the read before the person allowed it")
	}
	if _, ok := decisions.find(ReasonConsentApproved); !ok {
		t.Fatalf("no consent_approved decision; decisions = %v", decisions.reasons())
	}
}

// ENGINE-REQ-57: The engine shall ask the person on the machine before a
// step reads a file that needs consent, and shall park the step while the
// machine is offline.
//
// Given the machine is offline
// When the step needs it
// Then the step is parked and resumes when the machine returns
//
// Real path: the kernel's tool executor and the worker hub; the person's
// machine is enrolled, falls offline, and polls back in.
//
// Scenario: ENGINE-REQ-57 Offline machine parks the step
func TestAcceptance_OfflineMachineParksTheStepUntilItReturns(t *testing.T) {
	t.Parallel()
	h := hubForTest()
	ctrl := newConsentHub(2 * time.Second)
	e, decisions := consentExec(h, ctrl)
	person := UserPrincipal("ayse")
	_, stop := answerPrompts(ctrl, ConsentPromptApprove, nil)
	defer stop()

	reg := WorkerRegistration{Machine: "home-pc", Owner: person, Tools: readFileManifest, Consent: ConsentAuto}
	parkOffline(t, h, reg)

	out := make(chan ToolCallResponse, 1)
	go func() {
		ctx := WithTaskBeneficiary(context.Background(), person)
		out <- e.Execute(ctx, ToolCallRequest{AgentID: "assistant", ToolName: "local:home-pc/read_file", ArgsJSON: []byte(`{"path":"a.txt"}`)})
	}()
	waitFor(t, "the step to park", func() bool { _, ok := decisions.find(ReasonStepParked); return ok })
	select {
	case r := <-out:
		t.Fatalf("the step ended while the machine was offline: %+v", r)
	default:
	}

	served := serveSteps(t, h, reg, func(s WorkerStep) { _ = h.Report("home-pc", s.ID, []byte(`{"ok":true}`), "") })
	if step := <-served; step.Tool != "read_file" {
		t.Fatalf("the returning machine got another step: %+v", step)
	}
	if r := <-out; r.Denied || r.Error != "" {
		t.Fatalf("the parked step did not resume when the machine returned: %+v", r)
	}
	if _, ok := decisions.find(ReasonParkDispatched); !ok {
		t.Fatalf("no park_dispatched decision; decisions = %v", decisions.reasons())
	}
}
