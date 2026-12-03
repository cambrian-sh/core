package network

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
)

// scriptedAgent answers each dispatch with the next scripted reply and keeps
// every handoff it was given.
type scriptedAgent struct {
	mu      sync.Mutex
	replies []*domain.Handoff
	got     []*domain.Handoff
}

func (a *scriptedAgent) Execute(context.Context, *domain.DispatchTask, *domain.Handoff) (*domain.DispatchResult, error) {
	return nil, nil
}

func (a *scriptedAgent) CallAgent(_ context.Context, _ string, h *domain.Handoff, _ string) (*domain.Handoff, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got = append(a.got, h)
	if len(a.got) > len(a.replies) {
		return nil, errors.New("no more scripted replies")
	}
	return a.replies[len(a.got)-1], nil
}

func textReply(s string) *domain.Handoff {
	return &domain.Handoff{Payload: &domain.Payload{Type: "text", Data: []byte(s)}}
}

// citeCheck accepts an answer that contains want, and records what it saw.
type citeCheck struct {
	want string
	err  error
	seen []domain.FinalAnswer
}

func (c *citeCheck) Name() string { return "cite" }

func (c *citeCheck) CheckFinalAnswer(_ context.Context, a domain.FinalAnswer) (domain.FinalAnswerVerdict, error) {
	c.seen = append(c.seen, a)
	if c.err != nil {
		return domain.FinalAnswerVerdict{}, c.err
	}
	if strings.Contains(a.Text, c.want) {
		return domain.FinalAnswerVerdict{}, nil
	}
	return domain.FinalAnswerVerdict{Refusal: "design a study from formulation version 3, then name it"}, nil
}

// repeats is execution.lane.stuck.same_result_repeats.
func laneServer(agent domain.StepDispatcher, check domain.FinalAnswerCheck, repeats int) *Server {
	return &Server{Dispatcher: agent, answerCheck: check, ExecCfg: config.ExecutionConfig{Lane: config.LaneConfig{
		Default:     config.LaneSingleAgent,
		SingleAgent: config.SingleAgentLaneConfig{AgentID: "study-designer"},
		Stuck:       config.LaneStuckConfig{SameResultRepeats: repeats},
	}}}
}

func runLane(t *testing.T, s *Server) *pb.Handoff {
	t.Helper()
	out, err := s.Execute(context.Background(), &pb.Handoff{Payload: &pb.Object{Type: "task", Data: []byte("why did yield drop?")}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return out
}

// A refused answer goes back to the agent with the refusal, the request and the
// draft; the next answer that passes is the run's answer.
func TestSingleAgentLane_RefusedAnswerGoesBackToTheAgent(t *testing.T) {
	t.Parallel()
	agent := &scriptedAgent{replies: []*domain.Handoff{textReply("the drop began in week 12"), textReply("study study:abc reported: tool wear")}}
	check := &citeCheck{want: "study:abc"}
	out := runLane(t, laneServer(agent, check, 0))
	if got := string(out.Payload.Data); got != "study study:abc reported: tool wear" {
		t.Fatalf("answer = %q, want the second, accepted answer", got)
	}
	if len(agent.got) != 2 {
		t.Fatalf("dispatches = %d, want 2", len(agent.got))
	}
	retry := agent.got[1]
	body := string(retry.Payload.Data)
	for _, want := range []string{"design a study from formulation version 3", "why did yield drop?", "the drop began in week 12", "answer check 1"} {
		if !strings.Contains(body, want) {
			t.Errorf("retry request lacks %q:\n%s", want, body)
		}
	}
	if retry.Context[domain.HandoffKeyAnswerCheckRound] != "1" {
		t.Errorf("retry round key = %q", retry.Context[domain.HandoffKeyAnswerCheckRound])
	}
	if retry.Context["task_id"] != agent.got[0].Context["task_id"] || retry.Context[domain.HandoffKeyLane] != domain.LaneSingleAgent {
		t.Errorf("the retry must run under the run's own handoff context: %v", retry.Context)
	}
	if out.Metadata["_partial_plan"] == "true" {
		t.Error("an accepted answer is not partial")
	}
	if check.seen[0].AgentID != "study-designer" || check.seen[0].RunID == "" {
		t.Errorf("the check must see the kernel's facts: %+v", check.seen[0])
	}
}

// The rounds have no count of their own: a changed answer gets another
// round; the same answer under the same refusal same_result_repeats times is
// stuck, and the answer still refused never reaches the caller.
func TestSingleAgentLane_AnswerStillRefusedEndsRefused(t *testing.T) {
	t.Parallel()
	agent := &scriptedAgent{replies: []*domain.Handoff{textReply("desc 1"), textReply("desc 2"), textReply("desc 3"), textReply("desc 3"), textReply("desc 3")}}
	out := runLane(t, laneServer(agent, domain.FinalAnswerChecks{&citeCheck{want: "study:"}}, 3))
	if len(agent.got) != 5 {
		t.Fatalf("dispatches = %d, want 5: two changed answers, then desc 3 three times", len(agent.got))
	}
	if !strings.Contains(string(out.Payload.Data), "same_result_repeats") {
		t.Fatalf("the stop must say why: %q", out.Payload.Data)
	}
	body := string(out.Payload.Data)
	if strings.Contains(body, "desc 3") || !strings.Contains(body, "design a study from formulation version 3") {
		t.Fatalf("refused run must carry the refusal, never the answer: %q", body)
	}
	md := out.Metadata
	if md["_partial_plan"] != "true" || md[domain.HandoffKeyExitReason] != domain.ExitReasonAnswerRefused ||
		md[domain.HandoffKeyResumable] != "true" || md[domain.HandoffKeyAnswerRefused] != "cite" {
		t.Fatalf("refused run metadata = %v", md)
	}
}

// A partial result (a D4 cap) is not a final answer and is not checked.
func TestSingleAgentLane_PartialResultIsNotChecked(t *testing.T) {
	t.Parallel()
	partial := &domain.Handoff{Payload: &domain.Payload{Type: "text", Data: []byte("summary"),
		Metadata: map[string]string{domain.AgentResultPartial: "true", domain.AgentResultExitReason: "cap"}}}
	pa := &scriptedAgent{replies: []*domain.Handoff{partial}}
	pc := &citeCheck{want: "never"}
	pout := runLane(t, laneServer(pa, pc, 0))
	if len(pc.seen) != 0 || pout.Metadata[domain.HandoffKeyExitReason] != "cap" {
		t.Fatalf("a partial result must pass unchecked: seen=%d md=%v", len(pc.seen), pout.Metadata)
	}
}

func TestSingleAgentLane_CheckErrorFailsClosed(t *testing.T) {
	t.Parallel()
	agent := &scriptedAgent{replies: []*domain.Handoff{textReply("a"), textReply("a")}}
	out := runLane(t, laneServer(agent, domain.FinalAnswerChecks{&citeCheck{err: errors.New("db down")}}, 2))
	if out.Metadata[domain.HandoffKeyExitReason] != domain.ExitReasonAnswerRefused || !strings.Contains(string(out.Payload.Data), "db down") {
		t.Fatalf("a check error must refuse: %q %v", out.Payload.Data, out.Metadata)
	}
}

// NewServer refuses to build a server without its final-answer checks.
func TestNewServer_RequiresFinalAnswerChecks(t *testing.T) {
	t.Parallel()
	if _, err := NewServer(nil, nil, nil, config.ExecutionConfig{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, domain.ToolCallRecorders{}, domain.RequestIntakes{}); err == nil {
		t.Fatal("NewServer without final-answer checks must fail")
	}
	s, err := NewServer(nil, nil, nil, config.ExecutionConfig{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, domain.FinalAnswerChecks{}, domain.ToolCallRecorders{}, domain.RequestIntakes{})
	if err != nil || s.answerCheck == nil || s.toolCalls == nil || s.intake == nil {
		t.Fatalf("NewServer with the empty lists: %v", err)
	}
	if _, err := NewServer(nil, nil, nil, config.ExecutionConfig{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, domain.FinalAnswerChecks{}, nil, domain.RequestIntakes{}); err == nil {
		t.Fatal("NewServer without tool call recorders must fail")
	}
	if _, err := NewServer(nil, nil, nil, config.ExecutionConfig{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, domain.FinalAnswerChecks{}, domain.ToolCallRecorders{}, nil); err == nil {
		t.Fatal("NewServer without request intakes must fail")
	}
}

// The rounds end when the run's own budget is spent, however the answers
// change.
func TestSingleAgentLane_RoundsEndWithTheRunBudget(t *testing.T) {
	t.Parallel()
	agent := &changingAgent{}
	s := laneServer(agent, domain.FinalAnswerChecks{&citeCheck{want: "study:"}}, 0)
	s.ExecCfg.Plan.PlanMaxDurationMs = 300
	out := runLane(t, s)
	if out.Metadata[domain.HandoffKeyExitReason] != domain.ExitReasonAnswerRefused || !strings.Contains(string(out.Payload.Data), "time budget") {
		t.Fatalf("budget end: %q %v", out.Payload.Data, out.Metadata)
	}
}

// changingAgent answers differently every time, slowly.
type changingAgent struct {
	mu sync.Mutex
	n  int
}

func (a *changingAgent) Execute(context.Context, *domain.DispatchTask, *domain.Handoff) (*domain.DispatchResult, error) {
	return nil, nil
}

func (a *changingAgent) CallAgent(ctx context.Context, _ string, _ *domain.Handoff, _ string) (*domain.Handoff, error) {
	a.mu.Lock()
	a.n++
	n := a.n
	a.mu.Unlock()
	select {
	case <-time.After(40 * time.Millisecond):
	case <-ctx.Done():
	}
	return textReply(fmt.Sprintf("answer %d", n)), nil
}

// ENG-3274: the lane's check sees the answer's claims raw, each round's own,
// and the run's request (ENG-3271's origin).
func TestSingleAgentLane_TheCheckSeesTheAnswersClaimsAndRequest(t *testing.T) {
	t.Parallel()
	first := textReply("tool wear caused it")
	first.Context = map[string]string{domain.HandoffKeyAnswerClaims: `[{"text":"tool wear caused it","type":"causal","backed_by":{}}]`}
	second := textReply("study study:abc reported: tool wear")
	second.Context = map[string]string{domain.HandoffKeyAnswerClaims: `[{"text":"tool wear","type":"causal","backed_by":{"study":"study:abc"}}]`}
	agent := &scriptedAgent{replies: []*domain.Handoff{first, second}}
	check := &citeCheck{want: "study:abc"}
	runLane(t, laneServer(agent, check, 0))
	if len(check.seen) != 2 {
		t.Fatalf("checks = %d", len(check.seen))
	}
	if string(check.seen[0].Claims) != first.Context[domain.HandoffKeyAnswerClaims] ||
		string(check.seen[1].Claims) != second.Context[domain.HandoffKeyAnswerClaims] {
		t.Fatalf("claims seen: %s / %s", check.seen[0].Claims, check.seen[1].Claims)
	}
	if a := check.seen[0]; a.Origin != domain.RequestOriginCaller || a.Request != "why did yield drop?" {
		t.Fatalf("request facts: %q %q", a.Origin, a.Request)
	}
}

// composeCheck accepts an answer that carries claims and composes the answer
// itself from them, ignoring the agent's text (ADR-0195 D6).
type composeCheck struct{}

func (composeCheck) Name() string { return "compose" }

func (composeCheck) CheckFinalAnswer(_ context.Context, a domain.FinalAnswer) (domain.FinalAnswerVerdict, error) {
	if len(a.Claims) == 0 {
		return domain.FinalAnswerVerdict{Refusal: "give your answer as structured claims"}, nil
	}
	return domain.FinalAnswerVerdict{Answer: "Composed by the platform from " + string(a.Claims)}, nil
}

// An accepted answer a check composed reaches the caller in place of the
// agent's text, marked as composed; an answer without claims is refused first.
func TestSingleAgentLane_ComposedAnswerReplacesTheAgentsText(t *testing.T) {
	t.Parallel()
	second := textReply("tool wear probably caused about half the drop")
	second.Context = map[string]string{domain.HandoffKeyAnswerClaims: `[{"kind":"finding","study":"s1"}]`}
	agent := &scriptedAgent{replies: []*domain.Handoff{textReply("tool wear caused it"), second}}
	out := runLane(t, laneServer(agent, composeCheck{}, 0))
	got := string(out.Payload.Data)
	if got != `Composed by the platform from [{"kind":"finding","study":"s1"}]` {
		t.Fatalf("answer = %q, want the composed text", got)
	}
	if strings.Contains(got, "probably") {
		t.Fatal("the agent's free text reached the caller")
	}
	if out.Metadata[domain.HandoffKeyAnswerComposed] != "true" {
		t.Errorf("the response is not marked composed: metadata %v", out.Metadata)
	}
	if len(agent.got) != 2 {
		t.Fatalf("dispatches = %d, want 2 (the claim-less answer refused first)", len(agent.got))
	}
}
