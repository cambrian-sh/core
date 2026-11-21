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
// today's ActionState table. U1 runs (ENG-2527 built the declaration type).

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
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
	complete := func() ActionType {
		return ActionType{
			ID: "expedite_order", Version: 1,
			IntendedOutcome: "the order ships by its promised date",
			Operations: []ActionOperation{{Name: "sale.order.write",
				ParameterSchema: json.RawMessage(`{"type":"object","properties":{"commitment_date":{"type":"string"}}}`)}},
			AffectedKinds:         []string{"order"},
			CostModel:             ActionCostModel{Basis: "fixed", Amount: 40, Currency: "EUR"},
			RequiredPermissions:   []string{"sales.order.edit"},
			ExpectedTransitions:   []ActionTransition{{Kind: "order", Property: "commitment_date", To: "requested"}},
			Cancellation:          "before dispatch: withdraw; after: none",
			RiskClass:             "moderate",
			HazardClass:           "none",
			ConfirmationPredicate: "order.commitment_date_matches",
			ConfirmationDeadline:  2 * time.Hour,
			Compensation:          "restore_commitment_date",
			Preconditions:         []string{"order.not_shipped"},
		}
	}
	if err := complete().Validate(); err != nil {
		t.Fatalf("a complete declaration is refused: %v", err)
	}
	if got := complete().Key(); got != "expedite_order@1" {
		t.Errorf("key = %q", got)
	}
	// Without a confirmation predicate: the sentinel, whatever else is there.
	a := complete()
	a.ConfirmationPredicate = "  "
	if err := a.Validate(); !errors.Is(err, ErrActionTypeNoConfirmation) || !errors.Is(err, ErrActionTypeInvalid) {
		t.Fatalf("no confirmation predicate: %v, want ErrActionTypeNoConfirmation", err)
	}
	// Each required field removed in turn is refused, naming the field.
	for field, drop := range map[string]func(*ActionType){
		"id":                             func(a *ActionType) { a.ID = "" },
		"version":                        func(a *ActionType) { a.Version = 0 },
		"intended_outcome":               func(a *ActionType) { a.IntendedOutcome = "" },
		"operations":                     func(a *ActionType) { a.Operations = nil },
		"operations[0].name":             func(a *ActionType) { a.Operations[0].Name = "" },
		"operations[0].parameter_schema": func(a *ActionType) { a.Operations[0].ParameterSchema = nil },
		"affected_kinds":                 func(a *ActionType) { a.AffectedKinds = nil },
		"affected_kinds[0]":              func(a *ActionType) { a.AffectedKinds = []string{"Order/X"} },
		"cost_model":                     func(a *ActionType) { a.CostModel = ActionCostModel{} },
		"required_permissions":           func(a *ActionType) { a.RequiredPermissions = nil },
		"expected_transitions":           func(a *ActionType) { a.ExpectedTransitions = nil },
		"expected_transitions[0]":        func(a *ActionType) { a.ExpectedTransitions[0].Property = "" },
		"cancellation":                   func(a *ActionType) { a.Cancellation = "" },
		"risk_class":                     func(a *ActionType) { a.RiskClass = "" },
		"hazard_class":                   func(a *ActionType) { a.HazardClass = "" },
		"confirmation_deadline":          func(a *ActionType) { a.ConfirmationDeadline = 0 },
		"compensation":                   func(a *ActionType) { a.Compensation = "" },
		"preconditions[0]":               func(a *ActionType) { a.Preconditions = []string{""} },
	} {
		a := complete()
		drop(&a)
		err := a.Validate()
		if !errors.Is(err, ErrActionTypeInvalid) || errors.Is(err, ErrActionTypeNoConfirmation) {
			t.Errorf("without %s: %v, want ErrActionTypeInvalid", field, err)
			continue
		}
		if !strings.Contains(err.Error(), field+":") {
			t.Errorf("without %s: %q does not name the field", field, err)
		}
	}
	// A cost declared by an estimating method instead of a fixed amount.
	m := complete()
	m.CostModel = ActionCostModel{Basis: "estimated", Method: "expedite_cost@2"}
	if err := m.Validate(); err != nil {
		t.Errorf("a method-estimated cost is refused: %v", err)
	}
	// Preconditions are optional.
	p := complete()
	p.Preconditions = nil
	if err := p.Validate(); err != nil {
		t.Errorf("no preconditions is refused: %v", err)
	}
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
