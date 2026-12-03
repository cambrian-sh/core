package domain

import (
	"context"
	"time"
)

// Tool waits (ENG-3240). A tool may block on purpose — a study agent waiting
// for its study to report, instead of spending tool rounds polling — but only
// inside the budget of the run it serves: the run's own deadline (the caller's
// deadline less its reserve, the plan's maximum duration, the lane's wall cap)
// less time to answer afterwards. The kernel computes that budget from the
// run's settings and hands it to the tool on its context; there is no fixed
// wait length anywhere. A call with no ToolWait on its context must not block.
//
// A silent call trips the run's idle watchdog (execution.plan.
// plan_idle_timeout_ms): a tool's in-flight time is not activity. A tool that
// waits deliberately calls Beat every BeatEvery while it waits, so the run
// stays live for the bounded wait and a hung tool still trips the watchdog.

// ToolWait is the wait budget of one tool call.
type ToolWait struct {
	// Until is the latest instant the call may block until.
	Until time.Time
	// BeatEvery is how often a waiting tool calls Beat (a fraction of the
	// run's idle timeout); 0 means the run has no idle watchdog.
	BeatEvery time.Duration
	// Beat marks the run live. Never nil on a ToolWait the kernel stamped.
	Beat func()
}

type toolWaitKey struct{}

// WithToolWait carries w on ctx.
func WithToolWait(ctx context.Context, w ToolWait) context.Context {
	return context.WithValue(ctx, toolWaitKey{}, w)
}

// ToolWaitFromContext returns the call's wait budget; ok is false when the
// call may not block.
func ToolWaitFromContext(ctx context.Context) (ToolWait, bool) {
	w, ok := ctx.Value(toolWaitKey{}).(ToolWait)
	if !ok || w.Until.IsZero() || !time.Now().Before(w.Until) {
		return ToolWait{}, false
	}
	if w.Beat == nil {
		w.Beat = func() {}
	}
	return w, true
}

// ToolWaitSpent reports whether the call had a wait budget and it has run
// out: the run's time to wait is over and only its time to answer is left.
// It tells that apart from a call that never had a budget (a plan step, a
// subtask), whose tools must not block but whose run has not ended
// (ENG-3550: a study tool that cannot wait any more hands over to the
// platform's ending instead of saying "read it again later").
func ToolWaitSpent(ctx context.Context) bool {
	w, ok := ctx.Value(toolWaitKey{}).(ToolWait)
	return ok && !w.Until.IsZero() && !time.Now().Before(w.Until)
}
