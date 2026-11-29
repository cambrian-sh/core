package chat

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-3238: a turn's wait budget follows its own deadline and stall timeout.
func TestTurnToolWait_FollowsTheTurnBudget(t *testing.T) {
	start := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	w, ok := turnToolWait(context.Background(), start, 4*time.Minute, 90*time.Second, func() {})
	if !ok || !w.Until.Equal(start.Add(150*time.Second)) || w.BeatEvery != 30*time.Second {
		t.Fatalf("turn-timeout bounded: %+v %v", w, ok)
	}
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(2*time.Minute))
	defer cancel()
	if w, _ := turnToolWait(ctx, start, 4*time.Minute, 90*time.Second, nil); !w.Until.Equal(start.Add(30 * time.Second)) {
		t.Fatalf("a nearer context deadline wins: %+v", w)
	}
	if w, _ := turnToolWait(ctx, start, 0, 0, nil); !w.Until.Equal(start.Add(2*time.Minute-DefaultStallTimeout)) || w.BeatEvery != 0 {
		t.Fatalf("no stall watchdog: %+v", w)
	}
	if _, ok := turnToolWait(context.Background(), start, 0, time.Minute, nil); ok {
		t.Fatal("no deadline at all: no budget")
	}
}

type waitRegistry struct {
	mu       sync.Mutex
	got      map[domain.LeaseID]domain.ToolWait
	released []domain.LeaseID
}

func (r *waitRegistry) register(lease domain.LeaseID, w domain.ToolWait) func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.got == nil {
		r.got = map[domain.LeaseID]domain.ToolWait{}
	}
	r.got[lease] = w
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.released = append(r.released, lease)
	}
}

// probePool checks, while the turn is dispatched, that its lease holds a
// budget, and beats it.
type probePool struct {
	reg  *waitRegistry
	seen domain.ToolWait
}

func (p *probePool) Dispatch(_ context.Context, h *domain.Handoff) (*domain.Handoff, error) {
	lease := domain.LeaseID(h.Context["_session_token_id"])
	p.reg.mu.Lock()
	p.seen = p.reg.got[lease]
	p.reg.mu.Unlock()
	if p.seen.Beat != nil {
		p.seen.Beat()
	}
	return &domain.Handoff{Payload: &domain.Payload{Data: []byte("done")}}, nil
}

// The turn attaches its budget under its lease for the whole turn and
// removes it at the end; a beat is a progress update the stall watchdog reads.
func TestTurn_AttachesItsWaitBudgetUnderItsLease(t *testing.T) {
	store := newMemStore()
	if err := store.CreateConversation(context.Background(), domain.Conversation{
		ID: "c1", OwnerID: "u1", Status: domain.ConversationOpen, Profile: domain.ProfileEmployee,
	}); err != nil {
		t.Fatal(err)
	}
	reg := &waitRegistry{}
	pool := &probePool{reg: reg}
	svc := NewTurnService(store, pool, func(context.Context, int, time.Duration) (string, func(), error) {
		return "turn-lease-1", func() {}, nil
	}, domain.FinalAnswerChecks{})
	svc.StallTimeout = 90 * time.Second
	sink := &progressRecorder{}
	svc.SetProgressSink(sink)
	svc.SetToolWaits(reg.register)
	if _, err := svc.Turn(context.Background(), TurnRequest{ConversationID: "c1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if pool.seen.Until.IsZero() || pool.seen.BeatEvery != 30*time.Second {
		t.Fatalf("the dispatched turn's lease must hold a budget: %+v", pool.seen)
	}
	if len(reg.released) != 1 || reg.released[0] != "turn-lease-1" {
		t.Fatalf("the budget must be removed when the turn ends: %v", reg.released)
	}
	if !sink.has(domain.PhaseRunningTool) {
		t.Fatal("a beat must be a progress update for the turn")
	}
}

type progressRecorder struct {
	mu     sync.Mutex
	phases []domain.ProgressPhase
}

func (r *progressRecorder) Progress(_ context.Context, u domain.ProgressUpdate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.phases = append(r.phases, u.Phase)
}

func (r *progressRecorder) has(p domain.ProgressPhase) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.phases {
		if q == p {
			return true
		}
	}
	return false
}
