package network

import (
	"context"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// The single-agent lane's tool wait budget (ENG-3240; domain.ToolWait). A run
// registers, against its lease, how long a tool called under that lease may
// block: until the run's own end less time to answer. ExecuteTool stamps it on
// every call made under the lease. Nothing here is a fixed length: the end is
// the run's ceiling context deadline (the caller's deadline less its reserve,
// execution.plan.plan_max_duration_ms) or the lane's wall cap
// (execution.lane.single_agent.max_wall_seconds), whichever comes first; the
// answer reserve is the idle timeout (execution.plan.plan_idle_timeout_ms),
// the time the kernel already allows one silent step, else the caller
// reserve; the beat interval is a third of the idle timeout.
//
// Rejected: a longer max_tool_rounds or a fixed poll interval (fixed counts,
// owner 2026-11-29); counting a tool's in-flight time as run activity (a hung
// tool would then hold the run to its maximum duration instead of tripping the
// idle watchdog).

type runWait struct {
	until     time.Time
	beatEvery time.Duration
	beat      func()
}

// laneRunWait is the wait budget of a lane run whose ceiling context is
// callCtx, started now.
func laneRunWait(callCtx context.Context, now time.Time, wall, idle, callerReserve time.Duration, beat func()) runWait {
	end := now.Add(wall)
	if dl, ok := callCtx.Deadline(); ok && dl.Before(end) {
		end = dl
	}
	reserve := idle
	if reserve <= 0 {
		reserve = callerReserve
	}
	return runWait{until: end.Add(-reserve), beatEvery: idle / 3, beat: beat}
}

// registerRunWait records w for lease and returns the function that removes
// it (the run's end).
func (s *Server) registerRunWait(lease domain.LeaseID, w runWait) func() {
	if lease == "" {
		return func() {}
	}
	s.runWaits.Store(lease, w)
	return func() { s.runWaits.Delete(lease) }
}

// withToolWait stamps the lease's run wait budget on a tool call's context;
// a lease with none (a plan step, a chat turn, a subtask) gets none, and its
// tools must not block.
func (s *Server) withToolWait(ctx context.Context, lease domain.LeaseID) context.Context {
	if lease == "" {
		return ctx
	}
	v, ok := s.runWaits.Load(lease)
	if !ok {
		return ctx
	}
	w := v.(runWait)
	return domain.WithToolWait(ctx, domain.ToolWait{Until: w.until, BeatEvery: w.beatEvery, Beat: w.beat})
}

// RegisterToolWait attaches a wait budget computed elsewhere to lease — the
// chat turn's (internal/chat/tool_wait.go, ENG-3238), whose deadline and stall
// timeout the chat lane owns — and returns the function that removes it.
func (s *Server) RegisterToolWait(lease domain.LeaseID, w domain.ToolWait) func() {
	beat := w.Beat
	if beat == nil {
		beat = func() {}
	}
	return s.registerRunWait(lease, runWait{until: w.Until, beatEvery: w.BeatEvery, beat: beat})
}
