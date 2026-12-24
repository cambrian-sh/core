package domain

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// CAMBR-DF294: invoke judged lateness only by hctx.Err(), which a runtime timer
// sets. On a busy machine the timer can run after the hook returned, so a late
// answer was accepted. timerNotFiredCtx is a context whose deadline has passed
// but whose timer has not fired yet (Err is nil, Done never closes): the state
// the busy machine produced, made without load.
type timerNotFiredCtx struct {
	context.Context
	deadline time.Time
}

func (c timerNotFiredCtx) Deadline() (time.Time, bool) { return c.deadline, true }

func TestHookChain_LateAnswerIsRefusedBeforeTheTimerFires(t *testing.T) {
	t.Parallel()
	ctx := timerNotFiredCtx{Context: context.Background(), deadline: time.Now().Add(-time.Millisecond)}
	if ctx.Err() != nil {
		t.Fatal("test context must look unexpired to Err")
	}
	obs := &recObserver{}
	h := funcHook{HookSpec{Name: "late", Points: []HookPoint{HookPreTool}, Timeout: 20 * time.Millisecond, MayRewrite: true},
		answer(HookResult{Verdict: HookAllow, Args: json.RawMessage(`{"x":1}`)})}
	out := mustChain(t, obs, h).Run(ctx, HookEvent{Point: HookPreTool, Args: json.RawMessage(`{"x":0}`)})
	if out.Verdict != HookDeny || out.ArgsRewritten {
		t.Fatalf("answer after the deadline honoured while the timer had not fired: %+v", out)
	}
	if len(obs.invs) != 1 {
		t.Fatalf("want one recorded invocation, got %d", len(obs.invs))
	}
	msg := obs.invs[0].Err
	if !strings.Contains(msg, "timed out after 20ms") || !strings.Contains(msg, "answered after its deadline (20ms)") {
		t.Fatalf("late answer message: %q", msg)
	}
}

func TestHookChain_TimelyAnswerIsKept(t *testing.T) {
	t.Parallel()
	ctx := timerNotFiredCtx{Context: context.Background(), deadline: time.Now().Add(time.Hour)}
	h := funcHook{HookSpec{Name: "ok", Points: []HookPoint{HookPreTool}, Timeout: time.Minute, MayRewrite: true},
		answer(HookResult{Args: json.RawMessage(`{"x":1}`)})}
	out := mustChain(t, nil, h).Run(ctx, HookEvent{Point: HookPreTool, Args: json.RawMessage(`{"x":0}`)})
	if out.Verdict == HookDeny || !out.ArgsRewritten {
		t.Fatalf("timely answer refused: %+v", out)
	}
}
