package chat

import (
	"context"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// A chat turn's tool wait budget (ENG-3238; the single-agent lane's twin is
// network/tool_wait.go). An answerable question ends only with a study's
// recorded result, so the chat agent, like the lane's agent, waits for its
// study inside the turn (get_study_record wait=true) instead of polling. The
// budget comes from the turn's own settings, never a fixed length: it ends at
// the turn's deadline (the turn context's, or its start plus TurnTimeout when
// that is nearer; time spent waiting on a person is the person-wait
// allowance's, not this) less the stall timeout as time to answer, and the
// waiting tool beats every third of the stall timeout. A beat is a progress
// update for the turn ("running a tool"), which is exactly what the stall
// watchdog reads, so a deliberate bounded wait keeps the turn live and a hung
// tool still stalls it.

// ToolWaitRegistrar attaches a wait budget to a lease and returns the function
// that removes it (the composition root closes over network.Server.
// RegisterToolWait, which ExecuteTool reads for the lease's calls).
type ToolWaitRegistrar func(lease domain.LeaseID, w domain.ToolWait) (release func())

// SetToolWaits wires the turn's wait budget; nil leaves tools unable to wait
// on a turn.
func (s *TurnService) SetToolWaits(r ToolWaitRegistrar) { s.toolWaits = r }

// turnToolWait is the budget of a turn started at start whose context is
// turnCtx; ok is false when the turn has no deadline to bound a wait by.
func turnToolWait(turnCtx context.Context, start time.Time, turnTimeout, stall time.Duration, beat func()) (domain.ToolWait, bool) {
	end, ok := turnCtx.Deadline()
	if turnTimeout > 0 {
		if t := start.Add(turnTimeout); !ok || t.Before(end) {
			end, ok = t, true
		}
	}
	if !ok {
		return domain.ToolWait{}, false
	}
	reserve := stall
	if reserve <= 0 {
		reserve = DefaultStallTimeout
	}
	return domain.ToolWait{Until: end.Add(-reserve), BeatEvery: stall / 3, Beat: beat}, true
}
