package domain

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// A tool call whose outcome nobody knows (ENG-812, owner decision 2026-11-24:
// narrowed to core MCP tool calls).
//
// A call that was sent to its target and got no answer — the kernel's call
// deadline passed, or the connection broke while it was in flight — may have
// taken effect. It is not a failure and it is not a success: its outcome is
// unknown. Such a call is recorded as such, and the kernel never runs it again
// blindly: a retry with the same action key is answered "outcome unknown"
// instead of being sent a second time (ADR-0169 D5: ambiguous reaches
// reconciliation before any retry; D10: with no dependable correlation, stop
// after an ambiguous result and a person investigates). A call the target
// answered — even with an error — has a known outcome and keeps its behaviour.

// ErrOutcomeUnknown marks a tool call that was sent and got no answer.
var ErrOutcomeUnknown = errors.New("outcome unknown")

// OutcomeUnknownPrefix starts the error text of every call whose outcome is
// unknown. The durable action record keeps the text (ActionUpdate.Error), so a
// retry after a restart still knows the call must not run again.
const OutcomeUnknownPrefix = "outcome unknown: "

// OutcomeUnknownError is a call that was sent to its target and got no answer.
type OutcomeUnknownError struct {
	Tool string
	// Cause is what ended the wait (the deadline, a broken connection).
	Cause error
}

func (e *OutcomeUnknownError) Error() string {
	return fmt.Sprintf("%s%s was sent but no answer came back (%v); it may have taken effect. "+
		"It is not run again: check the target before acting on it", OutcomeUnknownPrefix, e.Tool, e.Cause)
}

// Is makes errors.Is(err, ErrOutcomeUnknown) hold.
func (e *OutcomeUnknownError) Is(target error) bool { return target == ErrOutcomeUnknown }

// Unwrap returns the cause.
func (e *OutcomeUnknownError) Unwrap() error { return e.Cause }

// outcomeUnknownText reports whether a recorded error says the outcome is unknown.
func outcomeUnknownText(msg string) bool { return strings.HasPrefix(msg, OutcomeUnknownPrefix) }

// NotRunAgainResponse answers a retry of a call whose outcome is unknown.
func NotRunAgainResponse(recorded string) ToolCallResponse {
	msg := recorded
	if !outcomeUnknownText(msg) {
		msg = OutcomeUnknownPrefix + msg
	}
	return ToolCallResponse{Error: msg + " (an identical earlier call is unresolved; not sent again)", OutcomeUnknown: true,
		ResultHash: hashString(msg)}
}

// newCallKey is the idempotency key of an MCP call the kernel has no durable
// identity for (not a plan step's, a subtask's or a chat turn's side-effecting
// call): a fresh random key naming this one dispatch, so a target or transport
// that de-duplicates by key never runs the same request twice, and two calls
// the caller made on purpose are never taken for one. Random, not clock-derived
// (AGENTS.md §2.6), and never persisted as a record id.
func newCallKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; without it the
		// call still runs, keyless, as before ENG-812.
		return ""
	}
	return "call:" + hex.EncodeToString(b[:])
}
