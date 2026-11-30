package network

import (
	"context"
	"errors"
	"strings"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
)

// recordingIntake records the requests it saw and how many dispatches the
// agent had received by then.
type recordingIntake struct {
	agent  *scriptedAgent
	notice string
	err    error
	seen   []domain.RequestFacts
	before []int
}

func (i *recordingIntake) Name() string { return "intake" }
func (i *recordingIntake) OpenRequest(_ context.Context, r domain.RequestFacts) (domain.RequestIntakeNote, error) {
	i.seen = append(i.seen, r)
	i.before = append(i.before, len(i.agent.got))
	return domain.RequestIntakeNote{Notice: i.notice}, i.err
}

// ENG-3271 (layer 1): a caller's own request reaches the request intakes
// before the agent's first step, with its origin, the kind the caller
// declared and its text; the intake's notice is added to what the agent
// reads.
func TestSingleAgentLane_RequestIntakeRunsBeforeTheAgent(t *testing.T) {
	t.Parallel()
	agent := &scriptedAgent{replies: []*domain.Handoff{textReply("done")}}
	intake := &recordingIntake{agent: agent, notice: "Investigation case:investigation:01 is open for this question."}
	s := laneServer(agent, domain.FinalAnswerChecks{}, 0)
	s.intake = domain.RequestIntakes{intake}
	_, err := s.Execute(context.Background(), &pb.Handoff{Payload: &pb.Object{Type: "task", Data: []byte("why did yield drop?")},
		Metadata: map[string]string{domain.HandoffKeyRequestKind: "question"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(intake.seen) != 1 || intake.before[0] != 0 {
		t.Fatalf("the intake must run once, before the agent's first step: %+v before=%v", intake.seen, intake.before)
	}
	r := intake.seen[0]
	if r.Origin != domain.RequestOriginCaller || r.Kind != "question" || r.Text != "why did yield drop?" || r.RunID == "" || r.AgentID != "study-designer" {
		t.Fatalf("request facts: %+v", r)
	}
	body := string(agent.got[0].Payload.Data)
	if !strings.HasPrefix(body, "why did yield drop?") || !strings.Contains(body, "case:investigation:01 is open") {
		t.Fatalf("the agent must read the request and the intake's notice: %q", body)
	}
}

// An authored plan (a monitor's, a schedule's, an operator's) is not a
// caller's request: its origin says so and it declares no kind.
func TestSingleAgentLane_AuthoredPlanIsNotACallersRequest(t *testing.T) {
	t.Parallel()
	agent := &scriptedAgent{replies: []*domain.Handoff{textReply("done")}}
	intake := &recordingIntake{agent: agent}
	s := laneServer(agent, domain.FinalAnswerChecks{}, 0)
	s.intake = intake
	_, err := s.Execute(context.Background(), &pb.Handoff{Payload: &pb.Object{Data: []byte("")},
		Metadata: map[string]string{AuthoredPlanMetadataKey: authoredPlanJSON(t, twoStepPlan()), domain.HandoffKeyRequestKind: "question"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(intake.seen) != 1 || intake.seen[0].Origin != domain.RequestOriginAuthored || intake.seen[0].Kind != "" {
		t.Fatalf("an authored plan's request: %+v", intake.seen)
	}
}

// An intake error refuses the request; the agent never runs.
func TestSingleAgentLane_RequestIntakeFailsClosed(t *testing.T) {
	t.Parallel()
	agent := &scriptedAgent{replies: []*domain.Handoff{textReply("done")}}
	s := laneServer(agent, domain.FinalAnswerChecks{}, 0)
	s.intake = domain.RequestIntakes{&recordingIntake{agent: agent, err: errors.New("db down")}}
	_, err := s.Execute(context.Background(), &pb.Handoff{Payload: &pb.Object{Data: []byte("why?")}})
	if err == nil || !strings.Contains(err.Error(), "db down") || len(agent.got) != 0 {
		t.Fatalf("an intake failure must refuse the request before the agent: %v (dispatches %d)", err, len(agent.got))
	}
}

func TestRequestOrigin(t *testing.T) {
	t.Parallel()
	md := map[string]string{domain.HandoffKeyRequestKind: " question "}
	for _, c := range []struct {
		authored bool
		depth    int
		origin   domain.RequestOrigin
		kind     string
	}{
		{false, 0, domain.RequestOriginCaller, "question"},
		{true, 0, domain.RequestOriginAuthored, ""},
		{false, 1, domain.RequestOriginDelegated, ""},
	} {
		if o, k := requestOrigin(c.authored, c.depth, md); o != c.origin || k != c.kind {
			t.Errorf("requestOrigin(%v, %d) = %q %q, want %q %q", c.authored, c.depth, o, k, c.origin, c.kind)
		}
	}
}

// ENG-3271 (layer 2): a tool call recorder sees the request of the run the
// call's lease belongs to, and whom the run acts for, from the kernel's
// binding — never from the call.
func TestExecuteTool_RecordedFactsCarryTheRunsRequest(t *testing.T) {
	gw := meteredGateway(llm.NewSpendMeter(0, nil, nil), &usageStreamer{text: "x"})
	lease, _ := gw.Acquire(context.Background(), domain.StepAllocation{}, 4096, 0)
	gw.BindLease(lease, domain.LeaseBinding{SessionID: "ses-1", RunID: "run-1", AgentID: "agent-a",
		Origin: domain.RequestOriginCaller, RequestKind: "question", Request: "why did yield drop?"})
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "check_study_design"})
	rec := &factsRecorder{}
	srv := &Server{LLMGateway: gw, toolCalls: domain.ToolCallRecorders{rec},
		RunPrincipal: func(_ context.Context, b domain.LeaseBinding) string {
			if b.RunID == "run-1" {
				return "user:ada"
			}
			return ""
		},
		ToolExecutor: &domain.ToolExecutor{Registry: reg, Grants: domain.NewInMemoryGrantsStore(), Handler: staticToolHandler{result: []byte(`{}`)}}}
	if _, err := srv.ExecuteTool(ctxWithAgentID("agent-a"), &pb.ExecuteToolRequest{ToolName: "check_study_design", ArgsJson: `{}`, LeaseId: string(lease)}); err != nil {
		t.Fatal(err)
	}
	if len(rec.seen) != 1 {
		t.Fatalf("recorded %d calls", len(rec.seen))
	}
	f := rec.seen[0]
	if f.Origin != domain.RequestOriginCaller || f.RequestKind != "question" || f.Request != "why did yield drop?" || f.ActingFor != "user:ada" {
		t.Fatalf("recorded request facts: %+v", f)
	}
}
