package domain

// Acceptance tests of ADR-0169 (operations brain actions and the Odoo writer,
// accepted 2026-11-21, rev 2295) that belong to the domain package — the
// action-type declaration (D1) and the extended action lifecycle (D5, amends
// ADR-0154 D3). Written before the feature code (M8-T1, ENG-2526; working
// procedure: tests written and agreed before code). Each test's name carries
// its acceptance-test ID (TestA9_<ID>_...). Z1 is excluded (milestone
// M-full-loops-on-the-new-world).
//
// Where the rest is: the stored state set (I1) in
// internal/infrastructure/postgres/acceptance_adr0169_pg_test.go; the premium
// executor, authority, risk, target identity, confirmation, decision records and
// the Odoo writer in cambrian-premium actions/acceptance_adr0169_test.go; S1, B1
// and B2 as harness entries in cambrian-benchmarks
// src/cambrian_bench/opsbrain_acceptance_a9.py.
//
// A pending test skips naming the M8 ticket that turns it green; with
// CAMBRIAN_ACCEPTANCE_RED=1 it runs on and fails: U5 is a real assertion over
// today's ActionState table, U1 an explicit failure (no declaration type yet).

import (
	"os"
	"testing"
)

const (
	a9T2 = "ENG-2527 (M8-T2 core action-type declaration)"
	a9T3 = "ENG-2528 (M8-T3 extended ActionRecord lifecycle in core)"
)

func a9Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv("CAMBRIAN_ACCEPTANCE_RED") == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// U1 An action type declaration validates: intended outcome, connector
// operation(s), affected kinds, cost model, required permissions, expected
// source transitions, cancellation behaviour, risk class, hazard class,
// confirmation predicate (an A3 rule), compensation path; a missing
// confirmation predicate is refused (D1).
func TestA9_U1_ActionTypeDeclarationValidates(t *testing.T) {
	a9Pending(t, a9T2, "no ActionType declaration in core")
	// Intended: a complete declaration (id, version, the fields above,
	// confirmation deadline, preconditions as A3 rule ids) validates; removing
	// each required field in turn is refused naming the field; a declaration
	// without a confirmation predicate is refused with a sentinel error.
	t.Fatal("ADR-0169 U1: no action-type declaration type")
}

// U5 Lifecycle: only the transitions of D5 are allowed; a timeout after the
// target may have committed is `ambiguous`, never `failed`; any retry from
// `ambiguous` passes through `reconciling` (D5).
//
// The table below is D5 read literally: proposed → approved | rejected |
// expired; approved → dispatched; dispatched → accepted | failed | ambiguous;
// ambiguous → reconciling; reconciling → accepted | failed | dispatched;
// accepted → confirmed | applied_with_changes | not_confirmed |
// partially_applied; any non-terminal → cancelled before dispatch (proposed,
// approved); confirmed | applied_with_changes | partially_applied →
// compensation_needed | superseded. Two of today's transitions are not in D5
// and are therefore refused here: proposed → dispatched and dispatched →
// not_confirmed (owner question on ENG-2526 for the first: a standing
// authorization would then pass through approved). Staying in the same state
// stays allowed (ADR-0154 idempotent re-write).
func TestA9_U5_ActionLifecycleOnlyD5Transitions(t *testing.T) {
	a9Pending(t, a9T3, "ActionState has the ADR-0154 D3 set only")
	allowed := map[ActionState][]ActionState{
		"proposed":             {"approved", "rejected", "expired", "cancelled"},
		"approved":             {"dispatched", "cancelled"},
		"dispatched":           {"accepted", "failed", "ambiguous"},
		"ambiguous":            {"reconciling"},
		"reconciling":          {"accepted", "failed", "dispatched"},
		"accepted":             {"confirmed", "applied_with_changes", "not_confirmed", "partially_applied"},
		"confirmed":            {"compensation_needed", "superseded"},
		"applied_with_changes": {"compensation_needed", "superseded"},
		"partially_applied":    {"compensation_needed", "superseded"},
		"rejected":             nil,
		"expired":              nil,
		"cancelled":            nil,
		"failed":               nil,
		"not_confirmed":        nil,
		"compensation_needed":  nil,
		"superseded":           nil,
	}
	for s := range allowed {
		if !s.Valid() {
			t.Errorf("ADR-0169 D5: state %q is not a valid ActionState", s)
		}
	}
	for from, tos := range allowed {
		ok := map[ActionState]bool{from: true}
		for _, to := range tos {
			ok[to] = true
		}
		for to := range allowed {
			if got := from.CanAdvanceTo(to); got != ok[to] {
				t.Errorf("ADR-0169 D5: %s -> %s allowed=%v; want %v", from, to, got, ok[to])
			}
		}
	}
	// A retry from ambiguous never goes straight back to dispatched.
	if ActionState("ambiguous").CanAdvanceTo("dispatched") {
		t.Error("ADR-0169 D5: ambiguous -> dispatched admitted; a retry must pass through reconciling")
	}
	// Intended (premium executor, with M8-T7): a timeout after the target may
	// have committed records ambiguous, never failed.
}
