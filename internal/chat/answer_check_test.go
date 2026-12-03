package chat

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// seqPool answers each dispatch with the next scripted reply (the last one
// repeats) and keeps every handoff.
type seqPool struct {
	mu       sync.Mutex
	replies  []string
	handoffs []*domain.Handoff
}

func (p *seqPool) Dispatch(_ context.Context, h *domain.Handoff) (*domain.Handoff, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handoffs = append(p.handoffs, h)
	i := len(p.handoffs) - 1
	if i >= len(p.replies) {
		i = len(p.replies) - 1
	}
	return &domain.Handoff{Payload: &domain.Payload{Data: []byte(p.replies[i])}}, nil
}

// needsStudy accepts a reply that names want.
type needsStudy struct {
	want string
	err  error
	seen []domain.FinalAnswer
}

func (c *needsStudy) Name() string { return "study" }

func (c *needsStudy) CheckFinalAnswer(_ context.Context, a domain.FinalAnswer) (domain.FinalAnswerVerdict, error) {
	c.seen = append(c.seen, a)
	if c.err != nil {
		return domain.FinalAnswerVerdict{}, c.err
	}
	if strings.Contains(a.Text, c.want) {
		return domain.FinalAnswerVerdict{}, nil
	}
	return domain.FinalAnswerVerdict{Refusal: "design a study from formulation version 2, then name it"}, nil
}

func checkedTurns(t *testing.T, pool Dispatcher, check domain.FinalAnswerCheck, repeats int) (*TurnService, *memStore) {
	t.Helper()
	store := newMemStore()
	if err := store.CreateConversation(context.Background(), domain.Conversation{
		ID: "c1", OwnerID: "u1", Status: domain.ConversationOpen, Profile: domain.ProfileEmployee,
	}); err != nil {
		t.Fatal(err)
	}
	svc := NewTurnService(store, pool, nil, domain.FinalAnswerChecks{check})
	svc.Lane = LaneTurn{SingleAgent: true, Limits: domain.LaneLimits{SameResultRepeats: repeats}}
	return svc, store
}

// ENG-3238: a refused reply goes back to the agent with the refusal and the
// person's message; the accepted one is the turn's reply.
func TestTurn_RefusedReplyGoesBackToTheAgent(t *testing.T) {
	pool := &seqPool{replies: []string{"yield dropped in week 12", "study study:abc reported: worn tips"}}
	check := &needsStudy{want: "study:abc"}
	svc, _ := checkedTurns(t, pool, check, 4)
	got, err := svc.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "why did yield drop?"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "study study:abc reported: worn tips" {
		t.Fatalf("reply = %q, want the accepted one", got.Content)
	}
	if len(pool.handoffs) != 2 {
		t.Fatalf("dispatches = %d, want 2", len(pool.handoffs))
	}
	retry := string(pool.handoffs[1].Payload.Data)
	for _, w := range []string{"design a study from formulation version 2", "why did yield drop?", "yield dropped in week 12", "answer check 1"} {
		if !strings.Contains(retry, w) {
			t.Errorf("retry lacks %q:\n%s", w, retry)
		}
	}
	if pool.handoffs[1].Payload.Metadata[turnKeyAnswerCheckRound] != "1" {
		t.Errorf("round key: %v", pool.handoffs[1].Payload.Metadata)
	}
}

// The same reply under the same refusal same_result_repeats times is stuck:
// the person gets the refusal statement, never the refused reply.
func TestTurn_StillRefusedReplyNeverReachesThePerson(t *testing.T) {
	pool := &seqPool{replies: []string{"no study is needed: tool wear did it"}}
	svc, _ := checkedTurns(t, pool, &needsStudy{want: "study:"}, 3)
	got, err := svc.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "why did yield drop?"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got.Content, "tool wear did it") || !strings.Contains(got.Content, "design a study from formulation version 2") ||
		!strings.HasPrefix(got.Content, "I cannot give a final answer to this yet") {
		t.Fatalf("reply = %q", got.Content)
	}
	if len(pool.handoffs) != 3 {
		t.Fatalf("dispatches = %d, want 3", len(pool.handoffs))
	}
}

// A check error refuses (fail closed); the empty list accepts everything.
func TestTurn_AnswerCheckErrorFailsClosed(t *testing.T) {
	pool := &seqPool{replies: []string{"anything"}}
	svc, _ := checkedTurns(t, pool, &needsStudy{err: errors.New("db down")}, 2)
	got, err := svc.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "hi"})
	if err != nil || !strings.Contains(got.Content, "db down") {
		t.Fatalf("reply %q err %v", got.Content, err)
	}
	open, _ := checkedTurns(t, &seqPool{replies: []string{"hello"}}, domain.FinalAnswerChecks{}, 2)
	if got, err := open.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "hi"}); err != nil || got.Content != "hello" {
		t.Fatalf("no checks: %q %v", got.Content, err)
	}
}

func TestNewTurnService_RequiresTheChecks(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewTurnService without final-answer checks must refuse")
		}
	}()
	NewTurnService(newMemStore(), &seqPool{}, nil, nil)
}

// claimPool replies with a final answer whose result context carries claims,
// as the SDK's final_answer claims do (ENG-3274).
type claimPool struct{ claims string }

func (p claimPool) Dispatch(context.Context, *domain.Handoff) (*domain.Handoff, error) {
	return &domain.Handoff{Context: map[string]string{domain.HandoffKeyAnswerClaims: p.claims},
		Payload: &domain.Payload{Data: []byte("study study:abc reported: worn tips")}}, nil
}

// ENG-3274: the check sees the reply's claims raw and the turn's request, a
// caller's own.
func TestTurn_TheCheckSeesTheReplysClaimsAndRequest(t *testing.T) {
	claims := `[{"text":"worn tips","type":"causal","backed_by":{"study":"study:abc"}}]`
	check := &needsStudy{want: "study:abc"}
	svc, _ := checkedTurns(t, claimPool{claims: claims}, check, 4)
	if _, err := svc.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "why did yield drop?"}); err != nil {
		t.Fatal(err)
	}
	if len(check.seen) != 1 {
		t.Fatalf("checks = %d", len(check.seen))
	}
	a := check.seen[0]
	if string(a.Claims) != claims || a.Origin != domain.RequestOriginCaller || a.Request != "why did yield drop?" {
		t.Fatalf("the check saw %+v", a)
	}
}

// composer accepts every reply and composes the answer itself (ADR-0195 D6).
type composer struct{}

func (composer) Name() string { return "compose" }

func (composer) CheckFinalAnswer(context.Context, domain.FinalAnswer) (domain.FinalAnswerVerdict, error) {
	return domain.FinalAnswerVerdict{Answer: "Study s1 reported: the platform's sentence."}, nil
}

// A reply a check composed reaches the person in place of the agent's text.
func TestTurn_ComposedReplyReplacesTheAgentsText(t *testing.T) {
	pool := &seqPool{replies: []string{"worn tips probably explain most of it"}}
	svc, _ := checkedTurns(t, pool, composer{}, 4)
	got, err := svc.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "why did yield drop?"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "Study s1 reported: the platform's sentence." {
		t.Fatalf("reply = %q, want the composed text", got.Content)
	}
}
