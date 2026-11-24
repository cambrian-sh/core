package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A person resolves a tool call whose outcome is unknown (ENG-2822).
//
// ENG-812 stopped the kernel from sending a call again when an earlier
// identical call was sent and got no answer: it may have taken effect. ADR-0169
// D10 says that when there is no dependable correlation a person investigates.
// This is that person's way out, the generic-tool-call twin of the delivery
// journal's ResolveAmbiguous (ENG-1657). They checked the target and say one of:
//
//   - took_effect: it did happen. The record moves to accepted with the
//     person's answer as its result; an identical retry is answered from it.
//   - no_effect: it did not happen and must not be sent. The record moves to
//     failed; an identical retry is refused, not sent.
//   - retry: it did not happen; send it again. The record moves to reconciling
//     (ADR-0169 D5: every retry from ambiguous passes through reconciling) and
//     the next identical call is sent once more under the same action key.
//
// A record a crash left in dispatched is unknown too: it was sent, and nothing
// recorded an answer. Declared actions (premium's L4 executor, tool
// "action:…") are not resolved here; their executor reconciles them.

// Operator resolutions of an unknown-outcome tool call.
const (
	ActionResolveTookEffect = "took_effect"
	ActionResolveNoEffect   = "no_effect"
	ActionResolveRetry      = "retry"
)

// DeclaredActionToolPrefix starts the Tool of a declared action's record (the
// premium L4 executor writes "action:<type>/<operation>"). Those records are
// not generic tool calls and are left to their executor.
const DeclaredActionToolPrefix = "action:"

// SubtaskToolName is the run_subtasks kernel tool (internal/subtasks). The
// record kept under a subtask's result key carries it: a subtask is read-only
// fan-out work, so one a stopped kernel left dispatched is resumed by a retry,
// never held as an unknown outcome (ENG-1760). The side-effecting calls a
// subtask makes are recorded under their own tool and are held like any other.
const SubtaskToolName = "run_subtasks"

// resumableRecord reports whether a record left dispatched re-runs on a retry.
func resumableRecord(tool string) bool { return tool == SubtaskToolName }

// NotDonePrefix starts the error of a call a person closed as not done.
const NotDonePrefix = "closed as not done: "

// RetryAllowedPrefix starts the error of a call a person released for one more
// send.
const RetryAllowedPrefix = "retry allowed: "

var (
	// ErrActionOutcomeKnown: the record is not an unresolved unknown outcome
	// (it settled, a person resolved it already, the target answered, or it is
	// a declared action).
	ErrActionOutcomeKnown = errors.New("action record: the call's outcome is not unknown")
	// ErrActionMaybeInFlight: the record is dispatched and was written after
	// this kernel started, so the call may still be running.
	ErrActionMaybeInFlight = errors.New("action record: the call may still be in flight")
	// ErrUnknownCallsOff: the kernel keeps no durable action record to resolve.
	ErrUnknownCallsOff = errors.New("action record: this kernel keeps no durable action record")
)

// UnknownOutcomeLister lists the generic tool calls whose outcome is unknown:
// ambiguous or reconciling with an outcome-unknown error, or dispatched and
// last written before since (left by a stopped kernel). Declared actions are
// left out. Least recently updated first, at most limit (0 = no limit).
type UnknownOutcomeLister interface {
	ListUnknownOutcomes(ctx context.Context, since time.Time, limit int) ([]DurableAction, error)
}

// UnknownOutcomeStore is the action record with the listing the resolver needs.
type UnknownOutcomeStore interface {
	ActionRecordStore
	UnknownOutcomeLister
}

// ActionRecordClock is a store whose timestamps come from its own clock (the
// database's now()). The kernel's start time is read from it, so "written
// before this kernel started" compares one clock with itself.
type ActionRecordClock interface {
	Now(ctx context.Context) (time.Time, error)
}

// KernelStartFor is the kernel's start time on store's clock when it has one
// (ActionRecordClock), else local. An unreadable store clock falls back to the
// local one, logged by the caller's error.
func KernelStartFor(ctx context.Context, store ActionRecordStore, local time.Time) (time.Time, error) {
	if c, ok := store.(ActionRecordClock); ok && c != nil {
		t, err := c.Now(ctx)
		if err != nil {
			return local, err
		}
		return t, nil
	}
	return local, nil
}

// UnknownToolCalls lists and resolves tool calls whose outcome is unknown.
type UnknownToolCalls struct {
	store UnknownOutcomeStore
	// since is when this kernel started: a dispatched record written before it
	// cannot be in flight here.
	since time.Time
}

// NewUnknownToolCalls builds the resolver. store nil ⇒ nil (no durable record,
// nothing to resolve). since is the kernel's start time.
func NewUnknownToolCalls(store ActionRecordStore, since time.Time) *UnknownToolCalls {
	s, ok := store.(UnknownOutcomeStore)
	if !ok || s == nil {
		return nil
	}
	return &UnknownToolCalls{store: s, since: since}
}

// UnknownOutcome reports whether rec is an unresolved unknown-outcome generic
// tool call, given the kernel started at since.
func UnknownOutcome(rec DurableAction, since time.Time) bool {
	if strings.HasPrefix(rec.Tool, DeclaredActionToolPrefix) || resumableRecord(rec.Tool) {
		return false
	}
	switch rec.State {
	case ActionStateAmbiguous, ActionStateReconciling:
		return outcomeUnknownText(rec.Error)
	case ActionStateDispatched:
		return rec.UpdatedAt.Before(since)
	}
	return false
}

// List returns the unresolved unknown-outcome calls (limit <= 0: 100).
func (u *UnknownToolCalls) List(ctx context.Context, limit int) ([]DurableAction, error) {
	if u == nil {
		return nil, ErrUnknownCallsOff
	}
	if limit <= 0 {
		limit = 100
	}
	return u.store.ListUnknownOutcomes(ctx, u.since, limit)
}

// Resolve settles one unknown-outcome call on a person's word. reason is
// required and is kept on the record.
func (u *UnknownToolCalls) Resolve(ctx context.Context, key, action, reason string) (DurableAction, error) {
	if u == nil {
		return DurableAction{}, ErrUnknownCallsOff
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return DurableAction{}, errors.New("action record: a reason is required")
	}
	rec, err := u.store.Get(ctx, key)
	if err != nil {
		return DurableAction{}, err
	}
	if rec.State == ActionStateDispatched && !strings.HasPrefix(rec.Tool, DeclaredActionToolPrefix) && !rec.UpdatedAt.Before(u.since) {
		return rec, fmt.Errorf("%w: %s was dispatched at %s", ErrActionMaybeInFlight, key, rec.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if !UnknownOutcome(rec, u.since) {
		return rec, fmt.Errorf("%w: %s is %s", ErrActionOutcomeKnown, key, rec.State)
	}
	var to ActionState
	var upd ActionUpdate
	switch action {
	case ActionResolveTookEffect:
		body, err := json.Marshal(map[string]string{"outcome": "took_effect", "resolved_by": "operator", "reason": reason})
		if err != nil {
			return rec, err
		}
		to = ActionStateAccepted
		upd = ActionUpdate{Result: &ToolCallResponse{ResultJSON: body, ResultHash: hashString(string(body))}}
	case ActionResolveNoEffect:
		to, upd = ActionStateFailed, ActionUpdate{Error: NotDonePrefix + reason}
	case ActionResolveRetry:
		to, upd = ActionStateReconciling, ActionUpdate{Error: RetryAllowedPrefix + reason}
	default:
		return rec, fmt.Errorf("action record: action must be %q, %q or %q, got %q",
			ActionResolveTookEffect, ActionResolveNoEffect, ActionResolveRetry, action)
	}
	return u.walk(ctx, rec, to, upd)
}

// walk moves rec to `to` along the lifecycle: dispatched settles directly to
// accepted or failed, and reaches reconciling through ambiguous; ambiguous
// passes through reconciling (ADR-0169 D5).
func (u *UnknownToolCalls) walk(ctx context.Context, rec DurableAction, to ActionState, upd ActionUpdate) (DurableAction, error) {
	key := rec.Key
	var err error
	if rec.State == ActionStateDispatched && to == ActionStateReconciling {
		if rec, err = u.store.Advance(ctx, key, ActionStateAmbiguous, ActionUpdate{Error: rec.Error}); err != nil {
			return rec, err
		}
	}
	if rec.State == ActionStateAmbiguous {
		if rec, err = u.store.Advance(ctx, key, ActionStateReconciling, ActionUpdate{Error: rec.Error}); err != nil {
			return rec, err
		}
	}
	return u.store.Advance(ctx, key, to, upd)
}

// heldRecord reports whether a retry of rec must be answered without sending
// it: the outcome is unknown (dispatched with nothing recorded, or ambiguous /
// reconciling with an outcome-unknown error), or a person closed it as not
// done. A record a person released (retry allowed) or one that settled is not
// held.
func heldRecord(rec DurableAction) bool {
	switch rec.State {
	case ActionStateDispatched:
		return !resumableRecord(rec.Tool)
	case ActionStateAmbiguous, ActionStateReconciling:
		return outcomeUnknownText(rec.Error)
	case ActionStateFailed:
		return strings.HasPrefix(rec.Error, NotDonePrefix)
	}
	return false
}

// closedNotDoneResponse answers a retry of a call a person closed as not done.
func closedNotDoneResponse(recorded string) ToolCallResponse {
	msg := recorded + " (a person checked the target and closed this call; it is not sent)"
	return ToolCallResponse{Error: msg, ResultHash: hashString(msg)}
}
