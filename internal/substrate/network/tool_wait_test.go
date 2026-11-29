package network

import (
	"context"
	"testing"
	"time"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

// ENG-3240: the wait budget comes from the run's own settings, never a fixed
// length.
func TestLaneRunWait_FollowsTheRunBudget(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	// No ceiling deadline: the wall cap ends the run; the idle timeout is the
	// answer reserve and a third of it the beat.
	w := laneRunWait(context.Background(), now, time.Hour, 3*time.Minute, 5*time.Second, func() {})
	if !w.until.Equal(now.Add(57*time.Minute)) || w.beatEvery != time.Minute {
		t.Fatalf("wall-bounded: %+v", w)
	}
	// A nearer ceiling (caller deadline, plan maximum) wins.
	ctx, cancel := context.WithDeadline(context.Background(), now.Add(10*time.Minute))
	defer cancel()
	if w := laneRunWait(ctx, now, time.Hour, 3*time.Minute, 5*time.Second, nil); !w.until.Equal(now.Add(7 * time.Minute)) {
		t.Fatalf("ceiling-bounded: %+v", w)
	}
	// No idle watchdog: the caller reserve is the answer reserve, no beat.
	if w := laneRunWait(ctx, now, time.Hour, 0, 5*time.Second, nil); !w.until.Equal(now.Add(10*time.Minute-5*time.Second)) || w.beatEvery != 0 {
		t.Fatalf("no idle: %+v", w)
	}
}

type waitProbeHandler struct{ got *domain.ToolWait }

func (h waitProbeHandler) Execute(ctx context.Context, _ domain.ToolCall) ([]byte, error) {
	if w, ok := domain.ToolWaitFromContext(ctx); ok {
		*h.got = w
	}
	return []byte(`{"ok":1}`), nil
}

// ExecuteTool stamps the budget on a call made under a lease that has one, and
// nothing on any other call; the run's end removes it.
func TestExecuteTool_StampsTheRunsWaitBudget(t *testing.T) {
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "get_study_record"})
	grants := domain.NewInMemoryGrantsStore()
	grants.Set("agent-a", []domain.ToolGrant{{Tool: "get_study_record", Policy: domain.ToolResourcePolicy{AllowAll: true}}})
	var got domain.ToolWait
	srv := &Server{ToolExecutor: &domain.ToolExecutor{Registry: reg, Grants: grants, Handler: waitProbeHandler{got: &got}}}
	beats := 0
	until := time.Now().Add(time.Minute)
	release := srv.registerRunWait("lease-1", runWait{until: until, beatEvery: time.Second, beat: func() { beats++ }})
	call := func(lease string) {
		t.Helper()
		got = domain.ToolWait{}
		if resp, err := srv.ExecuteTool(ctxWithAgentID("agent-a"), &pb.ExecuteToolRequest{ToolName: "get_study_record", ArgsJson: `{}`, LeaseId: lease}); err != nil || resp.Denied || resp.Error != "" {
			t.Fatalf("ExecuteTool: %+v %v", resp, err)
		}
	}
	call("lease-1")
	if !got.Until.Equal(until) || got.BeatEvery != time.Second {
		t.Fatalf("stamped budget: %+v", got)
	}
	got.Beat()
	if beats != 1 {
		t.Fatal("Beat must mark the run live")
	}
	call("lease-2")
	if !got.Until.IsZero() {
		t.Fatalf("another lease gets no budget: %+v", got)
	}
	release()
	call("lease-1")
	if !got.Until.IsZero() {
		t.Fatalf("an ended run's lease gets no budget: %+v", got)
	}
}

// ENG-3238: a budget computed by the chat lane is attached under the turn's
// lease the same way, and removed by its release.
func TestRegisterToolWait_AttachesAComputedBudget(t *testing.T) {
	srv := &Server{}
	until := time.Now().Add(time.Minute)
	release := srv.RegisterToolWait("turn-lease", domain.ToolWait{Until: until, BeatEvery: time.Second})
	w, ok := domain.ToolWaitFromContext(srv.withToolWait(context.Background(), "turn-lease"))
	if !ok || !w.Until.Equal(until) || w.Beat == nil {
		t.Fatalf("attached budget: %+v %v", w, ok)
	}
	w.Beat() // a nil Beat is made safe
	release()
	if _, ok := domain.ToolWaitFromContext(srv.withToolWait(context.Background(), "turn-lease")); ok {
		t.Fatal("released: no budget")
	}
}
