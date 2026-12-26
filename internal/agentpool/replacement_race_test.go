package agentpool

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cambrian-sh/core/domain"
)

// CAMBR-DF312: a failed Dispatch must name the worker the turn could have failed on,
// not a worker that boots after the failure. The restart policy can boot a
// replacement between CallDaemon's failure and the pool's DaemonInstanceID read. The
// pool then named the healthy replacement as the failed worker, and AwaitReplacement
// waited for a replacement of that replacement: with a worker that sends no
// heartbeat, until the caller's deadline (TestE2E_Redrive_AllWorkersKilledThePoolOfTwoStillAnswers
// waited its full 240 s). The fake below boots the replacement inside CallDaemon,
// after the failure is decided and before it returns, so the window is hit every time.
//
// A stale recycle (ADR-0157 D7.10.2) can also swap the stream's instance after the
// pool's read before the call: CallDaemon waits for the new process and the turn runs
// there. The last two tests cover that order: a lost turn on the new instance is
// caught by NotDelivered on the re-sent turn, and holdWorker still holds the new,
// busy instance (ENG-1348).

// raceDispatcher is the fake dispatcher whose CallDaemon can swap the stream's
// instance before the turn runs (a recycle) and after the failure is decided (a
// replacement booting before the pool looks).
type raceDispatcher struct {
	*fakeDispatcher
	runOn     string             // when set, the call runs on this instance (a recycle swapped it in)
	fail      func() error       // the call's error; nil answers the turn
	bootAfter string             // when set, this instance boots after the failure, before CallDaemon returns
	giveUp    context.CancelFunc // the caller giving up while the worker runs the turn
}

func (d *raceDispatcher) CallDaemon(ctx context.Context, streamID string, _ *domain.Handoff) (*domain.Handoff, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.called = append(d.called, streamID)
	if d.runOn != "" {
		d.live[streamID] = true
		d.instance[streamID] = d.runOn
	}
	err := d.fail()
	if err == nil {
		return &domain.Handoff{Payload: &domain.Payload{Data: []byte("ok")}}, nil
	}
	if errors.Is(err, context.Canceled) {
		d.mu.Unlock()
		d.giveUp()
		<-ctx.Done()
		d.mu.Lock()
		err = ctx.Err()
	}
	if d.bootAfter != "" {
		d.live[streamID] = true
		d.instance[streamID] = d.bootAfter
		d.tracked[streamID] = false
		d.idle[streamID] = false
	}
	return nil, err
}

// df312Stream is the pool's one worker stream (Start names it <prefix>-<agent>-<i>).
const df312Stream = "pool-a-0"

func newRace(t *testing.T, d *raceDispatcher) *Pool {
	t.Helper()
	p := New(d, Config{AgentID: "a", Size: 1, AcquireTimeout: 300 * time.Millisecond,
		RecoverTimeout: 10 * time.Second, RecoverPoll: 2 * time.Millisecond})
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(p.Stop)
	return p
}

// awaitWithin reports whether AwaitReplacement returned nil within d.
func awaitWithin(p *Pool, err error, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return p.AwaitReplacement(ctx, err)
}

func failureOf(t *testing.T, err error) *WorkerFailure {
	t.Helper()
	var wf *WorkerFailure
	if !errors.As(err, &wf) {
		t.Fatalf("err = %v, want a WorkerFailure", err)
	}
	return wf
}

// A call the daemon layer refused because no worker was live: the turn reached no
// worker, and the replacement that boots meanwhile serves the next try at once.
func TestDF312_ARefusedCallNamesNoWorkerWhenTheReplacementBootsMeanwhile(t *testing.T) {
	d := &raceDispatcher{fakeDispatcher: newFake(), bootAfter: "inst-new",
		fail: func() error { return fmt.Errorf("CallDaemon: %w", domain.ErrDaemonUnavailable) }}
	p := newRace(t, d)
	d.set(func(f *fakeDispatcher) { f.live[df312Stream] = false }) // killed and deregistered

	_, err := p.Dispatch(context.Background(), &domain.Handoff{})
	wf := failureOf(t, err)
	if !NotDelivered(err) {
		t.Fatalf("a refused call must read as not delivered: %v", err)
	}
	if wf.InstanceID == "inst-new" {
		t.Errorf("the failure names the replacement inst-new, which never saw the turn")
	}
	if werr := awaitWithin(p, err, 300*time.Millisecond); werr != nil {
		t.Errorf("the replacement inst-new was live, but AwaitReplacement waited: %v", werr)
	}
}

// A worker killed under the turn: the failure names that worker, not its replacement.
func TestDF312_AWorkerKilledUnderTheTurnIsNamedNotItsReplacement(t *testing.T) {
	d := &raceDispatcher{fakeDispatcher: newFake(), bootAfter: "inst-new",
		fail: func() error { return status.Error(codes.Unavailable, "connection reset by peer") }}
	p := newRace(t, d)
	d.set(func(f *fakeDispatcher) { f.instance[df312Stream] = "inst-old" })

	_, err := p.Dispatch(context.Background(), &domain.Handoff{})
	wf := failureOf(t, err)
	if NotDelivered(err) {
		t.Fatalf("a worker killed under the turn must not read as not delivered: %v", err)
	}
	if wf.InstanceID != "inst-old" {
		t.Errorf("the failure names %q, want inst-old, the worker the turn ran on", wf.InstanceID)
	}
	if werr := awaitWithin(p, err, 300*time.Millisecond); werr != nil {
		t.Errorf("the replacement inst-new was live, but AwaitReplacement waited: %v", werr)
	}
}

// A recycle swapped inst-old for inst-rec after the pool's read, the turn ran on
// inst-rec, and inst-rec was killed under it but is still registered. The failure
// may name inst-old, so the wait can end at once; the re-sent turn then dials
// inst-rec's dead socket. That failure reads as not delivered and names inst-rec, so the
// caller waits for inst-rec's replacement before it sends the turn again.
func TestDF312_ATurnLostOnARecycledWorkerIsCaughtWhenItIsSentAgain(t *testing.T) {
	d := &raceDispatcher{fakeDispatcher: newFake(), runOn: "inst-rec",
		fail: func() error { return status.Error(codes.Unavailable, "connection reset by peer") }}
	p := newRace(t, d)
	d.set(func(f *fakeDispatcher) { f.instance[df312Stream] = "inst-old" })

	_, err := p.Dispatch(context.Background(), &domain.Handoff{})
	if NotDelivered(err) {
		t.Fatalf("a turn lost under a worker must not read as not delivered: %v", err)
	}
	// Whether this wait ends at once (inst-old named) or lasts until inst-rec is
	// replaced, the turn is not lost: the next step shows the re-send is caught.
	_ = awaitWithin(p, err, 300*time.Millisecond)

	// The re-sent turn dials inst-rec, which is dead but still registered.
	d.set(func(*fakeDispatcher) {
		d.runOn = ""
		d.fail = func() error {
			return status.Error(codes.Unavailable, "connection error: desc = \"transport: Error while dialing: dial unix: connect: no such file\"")
		}
	})
	_, err = p.Dispatch(context.Background(), &domain.Handoff{})
	if !NotDelivered(err) {
		t.Fatalf("a dial of the dead worker must read as not delivered: %v", err)
	}
	if wf := failureOf(t, err); wf.InstanceID != "inst-rec" {
		t.Fatalf("the failed dial names %q, want inst-rec", wf.InstanceID)
	}
	if werr := awaitWithin(p, err, 50*time.Millisecond); !errors.Is(werr, context.DeadlineExceeded) {
		t.Fatalf("the dead inst-rec is still registered; the caller must wait for its replacement: %v", werr)
	}
	d.set(func(f *fakeDispatcher) { f.instance[df312Stream] = "inst-3" })
	if werr := awaitWithin(p, err, 300*time.Millisecond); werr != nil {
		t.Fatalf("inst-3 replaced inst-rec: %v", werr)
	}
}

// A recycle swapped inst-old for inst-rec after the pool's read, and the caller gave
// up while inst-rec still ran the turn. holdWorker must keep the stream out of
// rotation until inst-rec reports idle (ENG-1348), not take it as replaced.
func TestDF312_AnAbandonedTurnOnARecycledWorkerHoldsTheBusyWorker(t *testing.T) {
	d := &raceDispatcher{fakeDispatcher: newFake(), runOn: "inst-rec",
		fail: func() error { return context.Canceled }}
	p := newRace(t, d)
	d.set(func(f *fakeDispatcher) { f.instance[df312Stream] = "inst-old"; f.tracked[df312Stream] = true })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.set(func(*fakeDispatcher) { d.giveUp = cancel })
	if _, err := p.Dispatch(ctx, &domain.Handoff{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the caller's cancellation", err)
	}
	d.set(func(*fakeDispatcher) { d.runOn = ""; d.fail = func() error { return nil } })
	if _, err := p.Dispatch(context.Background(), &domain.Handoff{}); !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("the busy inst-rec went back into rotation: err = %v, want ErrPoolBusy", err)
	}
	d.set(func(f *fakeDispatcher) { f.idle[df312Stream] = true })
	if _, err := p.Dispatch(context.Background(), &domain.Handoff{}); err != nil {
		t.Fatalf("inst-rec reported idle, so the stream serves again: %v", err)
	}
}
