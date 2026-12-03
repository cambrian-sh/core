package network

import (
	"context"
	"sync"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
)

// narrowingIntake binds the run's own lease to one tool, as the premium
// investigation binding does (ADR-0195 D1, decision Q-B (a)).
type narrowingIntake struct {
	scope domain.StepToolScope
	lease domain.LeaseID
}

func (i *narrowingIntake) Name() string { return "narrowing" }
func (i *narrowingIntake) OpenRequest(_ context.Context, r domain.RequestFacts) (domain.RequestIntakeNote, error) {
	i.lease = r.LeaseID
	i.scope.BindStepTools(r.LeaseID, []string{"follow_investigation"})
	return domain.RequestIntakeNote{}, nil
}

// boundAgent records, while it runs, what the kernel's tool ceiling allows on
// the lease it was handed.
type boundAgent struct {
	mu       sync.Mutex
	exec     *domain.ToolExecutor
	lease    domain.LeaseID
	follow   bool
	readFile bool
}

func (a *boundAgent) CallAgent(_ context.Context, _ string, h *domain.Handoff, _ string) (*domain.Handoff, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lease = domain.LeaseID(h.Context["_session_token_id"])
	a.follow = a.exec.WithinLeaseCeiling(string(a.lease), "follow_investigation")
	a.readFile = a.exec.WithinLeaseCeiling(string(a.lease), "read_file")
	return textReply("the composed answer"), nil
}

func (a *boundAgent) Execute(context.Context, *domain.DispatchTask, *domain.Handoff) (*domain.DispatchResult, error) {
	return nil, nil
}

// ADR-0195 D1 (Q-B (a)): a request intake narrows the lane's own lease to
// one tool through the kernel's step tool scope; while the agent runs, the
// tool ceiling allows only that tool on its lease, and when the run ends the
// lease's completion forgets the binding, so it never outlives its run.
func TestSingleAgentLane_IntakeBindingEndsWithTheRun(t *testing.T) {
	t.Parallel()
	steps := domain.NewStepToolLeases()
	exec, err := domain.NewToolExecutor(domain.ToolExecutorControls{Registry: domain.NewInMemoryToolRegistry(),
		Grants: domain.NewInMemoryGrantsStore(), Authz: domain.AllowAllAuthorizer{}, LeaseCeiling: steps}, domain.ToolExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	agent := &boundAgent{exec: exec}
	intake := &narrowingIntake{scope: steps}
	gw := meteredGateway(llm.NewSpendMeter(0, nil, nil), &usageStreamer{text: "x"})
	cfg := laneServer(agent, domain.FinalAnswerChecks{}, 0).ExecCfg
	s, err := NewServer(nil, nil, nil, cfg, nil, nil, agent, nil, nil, nil, gw, nil, nil,
		domain.FinalAnswerChecks{}, domain.ToolCallRecorders{}, domain.RequestIntakes{intake})
	if err != nil {
		t.Fatal(err)
	}
	s.ToolExecutor = exec
	s.StepTools = steps
	if _, err := s.Execute(context.Background(), &pb.Handoff{Payload: &pb.Object{Type: "task", Data: []byte("why did yield drop?")},
		Metadata: map[string]string{domain.HandoffKeyRequestKind: "question"}}); err != nil {
		t.Fatal(err)
	}
	if intake.lease == "" || agent.lease != intake.lease {
		t.Fatalf("the intake bound lease %q, the agent ran on %q", intake.lease, agent.lease)
	}
	if !agent.follow || agent.readFile {
		t.Fatalf("while the run ran: follow_investigation allowed %v, read_file allowed %v", agent.follow, agent.readFile)
	}
	if _, bound := steps.StepTools(intake.lease); bound {
		t.Fatal("the lane lease's binding outlived its run")
	}
	if !exec.WithinLeaseCeiling(string(intake.lease), "read_file") {
		t.Fatal("the ended lease is still held by the step scope")
	}
}
