package domain

import (
	"context"
	"fmt"
	"strings"
)

// Request origin and request intake (ENG-3271; owner, Telegram 521–525,
// 30 Nov 2026; decision draft decisions/an-answerable-question-never-ends-
// without-a-study.md, amendment layers 1 and 2).
//
// A plugin rule may bind only a caller's own request — an Execute or a chat
// turn someone asked — and never an authored plan (a monitor, a scheduled
// check, an operator's or plugin's plan), which runs its own brief. The
// kernel knows which one a run is where it binds the run's lease, so it
// records the origin there (LeaseBinding.Origin), with the request text and
// the kind the caller declared, and hands them to every tool call recorder
// (ToolCallFacts) and to the request intakes below. The kernel names no
// plugin concept: what a kind means, and what a recorder or an intake does
// with a request, is the plugin's.

// RequestOrigin says who ordered a run.
type RequestOrigin string

const (
	// RequestOriginCaller is a caller's own top-level request: an Execute that
	// is not an authored plan and not a worker delegation, or a chat turn.
	RequestOriginCaller RequestOrigin = "caller"
	// RequestOriginAuthored is an authored plan (contract 0074): a plugin's
	// plan (monitors, scheduled checks, pipelines' start_plan) or an
	// operator's SubmitPlan.
	RequestOriginAuthored RequestOrigin = "authored"
	// RequestOriginDelegated is a worker's delegation through Execute (a
	// delegation depth above 0).
	RequestOriginDelegated RequestOrigin = "delegated"
)

// HandoffKeyRequestKind is the Execute metadata key a caller declares its
// request's kind with (for example "question"). The kernel only carries it;
// a plugin decides what a kind means. A worker's or an authored plan's kind
// is ignored: only a caller's own request declares one.
const HandoffKeyRequestKind = "request_kind"

// RequestFacts is a run's request as the kernel knows it.
type RequestFacts struct {
	Origin RequestOrigin
	// Kind is the kind the caller declared (HandoffKeyRequestKind), "" when
	// none.
	Kind string
	// Text is the request as the caller gave it.
	Text string
	// ActingFor is the run principal: whom the run acts for, "" when unknown.
	ActingFor string
	// The run's lineage and identity.
	SessionID      SessionID
	RunID          RunID
	LeaseID        LeaseID
	ConversationID string
	AgentID        string
}

// RequestIntakeNote is what an intake tells the run's agent before its first
// step; "" says nothing.
type RequestIntakeNote struct {
	Notice string
}

// RequestIntake is platform code that runs when a request starts, after the
// run's lease is bound and before the agent's first step (the single-agent
// lane). A plugin contributes one through app.Registry.AddRequestIntake and
// the composition root hands the lane the list as a required constructor
// argument (AGENTS.md §2.3). An intake prepares what the run's rules rest
// on, so it fails closed: an error refuses the request.
type RequestIntake interface {
	Name() string
	OpenRequest(ctx context.Context, r RequestFacts) (RequestIntakeNote, error)
}

// RequestIntakes runs every intake in order, stops at the first error
// (naming the intake) and joins their notices. The empty list does nothing
// and is the OSS kernel's explicit default.
type RequestIntakes []RequestIntake

// Name implements RequestIntake.
func (is RequestIntakes) Name() string { return "request_intakes" }

// OpenRequest implements RequestIntake.
func (is RequestIntakes) OpenRequest(ctx context.Context, r RequestFacts) (RequestIntakeNote, error) {
	var notices []string
	for _, i := range is {
		if i == nil {
			continue
		}
		n, err := i.OpenRequest(ctx, r)
		if err != nil {
			return RequestIntakeNote{}, fmt.Errorf("%s: %w", i.Name(), err)
		}
		if s := strings.TrimSpace(n.Notice); s != "" {
			notices = append(notices, s)
		}
	}
	return RequestIntakeNote{Notice: strings.Join(notices, "\n\n")}, nil
}
