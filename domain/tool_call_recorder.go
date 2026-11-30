package domain

import (
	"context"
	"encoding/json"
	"fmt"
)

// Tool call recorders (ENG-3244). A recorder sees every tool call an agent
// attempts through ExecuteTool, BEFORE the tool executor decides anything, with
// the call's raw arguments and the kernel's lineage facts: the task session,
// the conversation, the lease and the agent. A plugin uses it to record facts a
// later decision rests on, which must include calls that a policy, an approver
// or the tool itself refuses afterwards — the premium study answer gate records
// which questions a run touched, so a follow-up run cannot close a question
// the earlier run left open (live run R-20261129T121707Z-e1-rerun13).
//
// Recording is required to succeed: a recorder error refuses the call
// (ExecuteTool answers with a recording-failure error, never a policy denial),
// because a fact that could not be recorded could later let a decision
// through. A recorder must return promptly; it runs on the call's goroutine.
// The kernel names no recorder: plugins add them through
// app.Registry.AddToolCallRecorder, and the composition root hands the server
// the list as a required constructor argument (AGENTS.md §2.3).

// ToolCallFacts is one attempted tool call as the kernel knows it.
type ToolCallFacts struct {
	Tool string
	// Args is the call's raw JSON arguments as the agent sent them.
	Args json.RawMessage
	// AgentID is the calling agent (x-agent-id).
	AgentID string
	// LeaseID is the lease the call was made under; SessionID the task session
	// and ConversationID the conversation the kernel resolved from it (never
	// from the request). Any may be empty.
	LeaseID        LeaseID
	SessionID      SessionID
	ConversationID string
	// Origin, RequestKind and Request are the request of the run the lease
	// belongs to, from its binding (LeaseBinding; ENG-3271); ActingFor is the
	// run principal. Empty when the lease carries no request (a planner-lane
	// step, a direct call without a run).
	Origin      RequestOrigin
	RequestKind string
	Request     string
	ActingFor   string
}

// ToolCallRecorder records facts about an attempted tool call.
type ToolCallRecorder interface {
	Name() string
	// RecordToolCall records what the recorder needs from the call; an error
	// refuses the call.
	RecordToolCall(ctx context.Context, f ToolCallFacts) error
}

// ToolCallRecorders runs every recorder in order and stops at the first
// error, naming the recorder. The empty list records nothing and is the OSS
// kernel's explicit default.
type ToolCallRecorders []ToolCallRecorder

// Name implements ToolCallRecorder.
func (rs ToolCallRecorders) Name() string { return "tool_call_recorders" }

// RecordToolCall implements ToolCallRecorder.
func (rs ToolCallRecorders) RecordToolCall(ctx context.Context, f ToolCallFacts) error {
	for _, r := range rs {
		if r == nil {
			continue
		}
		if err := r.RecordToolCall(ctx, f); err != nil {
			return fmt.Errorf("%s: %w", r.Name(), err)
		}
	}
	return nil
}
