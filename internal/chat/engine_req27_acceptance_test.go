package chat

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// Scenario: ENGINE-REQ-27 Schedule waits for approval
// Given a person asks an agent to "send me the stock report every Monday"
// When the agent calls schedule_task
// Then a schedule approval waits for the person
// And nothing runs before the person approves
//
// Real path: the chat TurnService, the agent's schedule_task call on its turn
// lease through the agent-plane RPC (network.Server.ProposeScheduledTask), the
// scheduled-task service and the addressed approval hub (newApprovalE2E). The
// approval is watched as the person u1, the lease's principal, not as an
// operator: the person must be able to see and answer it.
func TestAcceptance_EngineReq27_ScheduleWaitsForApproval(t *testing.T) {
	e := newApprovalE2E(t, e2eLongWindow)
	person := domain.Approver{Principal: domain.PersonPrincipal("u1")}
	events, stop := e.hub.Watch(domain.ApprovalWatch{For: person})
	defer stop()

	type result struct {
		reply domain.Message
		err   error
	}
	done := make(chan result, 1)
	go func() {
		m, err := e.svc.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "send me the stock report every Monday"})
		done <- result{m, err}
	}()

	// A schedule approval reaches the person.
	var raised domain.ApprovalItem
	for raised.ID == "" {
		select {
		case ev := <-events:
			if ev.Type == domain.ApprovalEventRaised {
				raised = ev.Item
			}
		case r := <-done:
			t.Fatalf("the turn ended before a schedule approval reached the person: %+v, %v", r.reply, r.err)
		case <-time.After(10 * time.Second):
			t.Fatal("no schedule approval reached the person")
		}
	}
	if raised.Kind != domain.ApprovalKindSchedule {
		t.Fatalf("approval kind = %q, want %q", raised.Kind, domain.ApprovalKindSchedule)
	}

	// While it waits, nothing has been scheduled and the turn is still open.
	time.Sleep(5 * e.svc.stallPoll)
	if n := e.store.count(); n != 0 {
		t.Fatalf("%d task(s) exist before the person approved", n)
	}
	select {
	case r := <-done:
		t.Fatalf("the turn ended while the approval waited: %+v, %v", r.reply, r.err)
	default:
	}

	// The person approves: only now is the task created, approved by the person.
	e.clock.markProgress()
	if _, err := e.hub.Answer(context.Background(), raised.ID, domain.ApprovalAnswer{Approved: true, By: person}); err != nil {
		t.Fatalf("the person could not answer their own schedule approval: %v", err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("turn: %v", r.err)
	}
	if !strings.HasPrefix(r.reply.Content, "Done: your weekly task") {
		t.Fatalf("reply %q", r.reply.Content)
	}
	tasks, _ := e.store.List(context.Background(), "u1")
	if len(tasks) != 1 || tasks[0].ApprovedBy == "" {
		t.Fatalf("tasks after the approve = %+v, want one approved task owned by u1", tasks)
	}
}
