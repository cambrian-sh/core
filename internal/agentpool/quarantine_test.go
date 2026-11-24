package agentpool

import (
	"context"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2275: the pool's self-heal is a restart too, so it respects the restart
// policy's quarantine (ADR-0070): a lost worker whose stream is quarantined is
// not respawned, and the turn reports both the loss and the quarantine.
func TestPool_SelfHealDoesNotRespawnAQuarantinedWorker(t *testing.T) {
	f := newFake()
	p := testPool(t, f, Config{AgentID: "a", Size: 1})
	// The worker dies under the turn and the policy quarantines its stream.
	f.set(func(f *fakeDispatcher) {
		f.callErr = errors.New("no daemon registered for stream")
		for k := range f.live {
			delete(f.live, k) // the worker is gone
		}
	})
	var stream string
	f.set(func(f *fakeDispatcher) { stream = f.spawned[0] })

	// Mark the stream quarantined at the moment CallDaemon fails.
	q := &quarantineOnCall{fakeDispatcher: f, stream: stream}
	p.disp = q
	_, err := p.Dispatch(context.Background(), &domain.Handoff{})
	if !errors.Is(err, ErrWorkerLost) || !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("want ErrWorkerLost and ErrWorkerQuarantined, got %v", err)
	}
	if spawned, _, _ := f.counts(); spawned != 1 {
		t.Fatalf("the quarantined worker was respawned: spawn count %d, want 1", spawned)
	}
	// Without the quarantine the self-heal still respawns (unchanged).
	f.set(func(f *fakeDispatcher) { f.quarantined[stream] = false })
	q.off = true
	if _, err := p.Dispatch(context.Background(), &domain.Handoff{}); !errors.Is(err, ErrWorkerLost) || errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("a lost worker that is not quarantined: %v", err)
	}
	if spawned, _, _ := f.counts(); spawned != 2 {
		t.Fatalf("spawn count %d, want 2 (one respawn)", spawned)
	}
}

// quarantineOnCall quarantines its stream when CallDaemon runs: the stream
// passed acquisition healthy and the policy quarantined it under the turn.
type quarantineOnCall struct {
	*fakeDispatcher
	stream string
	off    bool
}

func (q *quarantineOnCall) CallDaemon(ctx context.Context, streamID string, h *domain.Handoff) (*domain.Handoff, error) {
	if !q.off && streamID == q.stream {
		q.set(func(f *fakeDispatcher) { f.quarantined[streamID] = true })
	}
	return q.fakeDispatcher.CallDaemon(ctx, streamID, h)
}

// A quarantined worker is passed over: turns go to its healthy siblings, and
// when every worker is quarantined the turn ends at once as quarantined.
func TestPool_QuarantinedWorkersArePassedOver(t *testing.T) {
	f := newFake()
	p := testPool(t, f, Config{AgentID: "a", Size: 2})
	f.set(func(f *fakeDispatcher) { f.quarantined[f.spawned[0]] = true })
	for i := 0; i < 4; i++ {
		if _, err := p.Dispatch(context.Background(), &domain.Handoff{}); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}
	f.mu.Lock()
	for _, s := range f.called {
		if s == f.spawned[0] {
			f.mu.Unlock()
			t.Fatalf("the quarantined worker %s was served a turn", s)
		}
	}
	f.mu.Unlock()
	f.set(func(f *fakeDispatcher) { f.quarantined[f.spawned[1]] = true })
	if _, err := p.Dispatch(context.Background(), &domain.Handoff{}); !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("every worker quarantined: %v", err)
	}
	if spawned, _, _ := f.counts(); spawned != 2 {
		t.Fatalf("spawn count %d: nothing may be respawned", spawned)
	}
	// An operator's respawn lifts the quarantine; the worker serves again.
	f.set(func(f *fakeDispatcher) { f.quarantined[f.spawned[0]] = false })
	if _, err := p.Dispatch(context.Background(), &domain.Handoff{}); err != nil {
		t.Fatalf("after the operator acted: %v", err)
	}
}
