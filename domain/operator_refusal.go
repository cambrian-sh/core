package domain

import (
	"context"
	"time"
)

// OperatorRefusal is what the kernel observes when the operator-plane role gate
// refuses a signed-in caller (ADR-2108): a member or a viewer calling a method
// its plane role may not call. An unauthenticated call is never one: it has no
// principal to record.
//
// Declared in domain so a plugin in another module can implement
// OperatorRefusalObserver (Go forbids importing core's internal packages from
// cambrian-premium), like LoginAttempt.
type OperatorRefusal struct {
	// Method is the full gRPC method, "/pkg.Service/Method".
	Method    string
	Principal PrincipalRef
	// PlaneRole is the operator-plane role the gate derived (member, viewer).
	PlaneRole string
	// Roles is the person's full role set, as the Authenticator resolved it.
	Roles  []string
	Reason string
	At     time.Time
}

// OperatorRefusalObserver receives every operator-plane role refusal
// (ADR-2108). The premium receipts plugin chains each one as a signed
// access-decision link.
//
// Observation, never enforcement: the gate refuses the call whether or not an
// observer exists, so a missing observer weakens the record, not the gate
// (AGENTS.md 2.3). Add-many, like LoginObserver. The implementation MUST return
// promptly and MUST NOT panic: it is called synchronously on the refused
// request's path.
type OperatorRefusalObserver interface {
	ObserveOperatorRefusal(ctx context.Context, r OperatorRefusal)
}

// MultiOperatorRefusalObserver fans one refusal out to several observers, so
// the gate stays a single nil check.
type MultiOperatorRefusalObserver []OperatorRefusalObserver

func (m MultiOperatorRefusalObserver) ObserveOperatorRefusal(ctx context.Context, r OperatorRefusal) {
	for _, o := range m {
		if o != nil {
			o.ObserveOperatorRefusal(ctx, r)
		}
	}
}
