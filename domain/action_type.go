package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Declared action types (ADR-0169 D1, ENG-2527).
//
// An action type is a declared business contract, not a tool name: what the
// action is for, which connector operations carry it out, which kinds of
// object it touches, what it costs, who may run it, what the source should
// show once it took effect, how it is cancelled, its risk and hazard class,
// the ADR-0163 rule that confirms it on the target object, by when, and how
// it is undone. It lives in core next to the ActionRecord (D13, an extension
// of ADR-0154's core part); the executor, risk computation, confirmation and
// the write-back dispatcher are premium (M8-T5..T8).
//
// Declared per company: "expedite" is not universal, and a package ships a
// template a company adopts as its own declaration (ADR-0172). Versioned and
// immutable per version: a change is a new version, and every ActionRecord
// names the (id, version) it ran under.
//
// The class words (risk, hazard, cancellation) are declared values, not a
// closed vocabulary in code (AGENTS.md §3.4): ADR-0169 D4 names what risk is
// computed from, not a fixed list, so Validate requires them present and
// leaves their meaning to the policy that reads them.

// ActionType is one version of a declared action type.
type ActionType struct {
	// ID names the action type within the company ("expedite_order").
	ID string `json:"id"`
	// Version is positive; a declared version never changes.
	Version int `json:"version"`
	// IntendedOutcome says, in the business's words, what the action is for.
	IntendedOutcome string `json:"intended_outcome"`
	// Operations are the connector operations that carry the action out,
	// each with the JSON schema of its parameters.
	Operations []ActionOperation `json:"operations"`
	// AffectedKinds are the object kinds the action changes.
	AffectedKinds []string `json:"affected_kinds"`
	// CostModel says what one execution costs and how that is estimated.
	CostModel ActionCostModel `json:"cost_model"`
	// RequiredPermissions are the permissions a person (or a standing
	// authorization) needs to approve and run it.
	RequiredPermissions []string `json:"required_permissions"`
	// ExpectedTransitions are what the source should show once the action
	// took effect — what confirmation by ingestion looks for (D7).
	ExpectedTransitions []ActionTransition `json:"expected_transitions"`
	// Cancellation says how the action is cancelled before it is dispatched
	// and what happens to a dispatched one.
	Cancellation string `json:"cancellation"`
	// RiskClass is the declared base risk class (D4 computes the risk of one
	// execution from content, recipients, volume and reversibility on top).
	RiskClass string `json:"risk_class"`
	// HazardClass is the declared physical-consequence class (D4); "none" is
	// a declaration too — empty is not.
	HazardClass string `json:"hazard_class"`
	// ConfirmationPredicate is the ADR-0163 rule id evaluated over the target
	// object; true means the action took effect (D7). Required.
	ConfirmationPredicate string `json:"confirmation_predicate"`
	// ConfirmationDeadline is how long after acceptance confirmation may take
	// before the action is not_confirmed (D7).
	ConfirmationDeadline time.Duration `json:"confirmation_deadline"`
	// Compensation says how a confirmed action is undone (an action type id
	// or a declared manual path) — compensation_needed points here (D5).
	Compensation string `json:"compensation"`
	// Preconditions are ADR-0163 rule ids that must be true before dispatch;
	// optional.
	Preconditions []string `json:"preconditions,omitempty"`
	// ApprovalExpiry is how long a per-action approval may wait for an
	// answer and then stay valid for dispatch (D14). Escalation never
	// extends it; past it an unanswered action is expired and nothing is
	// sent. Required: there is no global default.
	ApprovalExpiry time.Duration `json:"approval_expiry"`
	// EscalationWaits say how long each step of a silent approval waits
	// before the next (D14): the approver, then the beneficiary's
	// supervisor, then the Operators until the expiry.
	EscalationWaits ActionEscalationWaits `json:"escalation_waits"`
}

// ActionEscalationWaits are the declared waits of a per-action approval's
// escalation (ADR-0169 D14). The Operators step, last, waits until the
// approval expiry, so it has no wait of its own.
type ActionEscalationWaits struct {
	// Approver is how long the approvers the deployment's rules name for
	// the action class have before the supervisor is asked.
	Approver time.Duration `json:"approver"`
	// Supervisor is how long the beneficiary's supervisor has before the
	// Operators are asked.
	Supervisor time.Duration `json:"supervisor"`
}

// ActionOperation is one connector operation of an action type.
type ActionOperation struct {
	// Name is the connector operation name ("sale.order.write").
	Name string `json:"name"`
	// ParameterSchema is the JSON schema of the operation's parameters.
	ParameterSchema json.RawMessage `json:"parameter_schema"`
}

// ActionCostModel is what one execution of an action type costs.
type ActionCostModel struct {
	// Basis says how the cost is known: a fixed amount, or the ADR-0164
	// method that estimates it (by id).
	Basis string `json:"basis"`
	// Amount and Currency state a fixed cost; Method names the estimating
	// method. One of the two is declared.
	Amount   float64 `json:"amount,omitempty"`
	Currency string  `json:"currency,omitempty"`
	Method   string  `json:"method,omitempty"`
}

// ActionTransition is one change the source should show after the action:
// on an object of Kind, Property moves (from From, when stated) to To.
type ActionTransition struct {
	Kind     string `json:"kind"`
	Property string `json:"property"`
	From     string `json:"from,omitempty"`
	To       string `json:"to"`
}

// ErrActionTypeInvalid marks an action type declaration Validate refuses;
// the message names the field.
var ErrActionTypeInvalid = errors.New("action type declaration invalid")

// ErrActionTypeNoConfirmation marks a declaration without a confirmation
// predicate (D1): without one an action can never be confirmed, so it is
// refused before anything else is checked. It wraps ErrActionTypeInvalid.
var ErrActionTypeNoConfirmation = fmt.Errorf("%w: no confirmation predicate (an ADR-0163 rule id over the target object)", ErrActionTypeInvalid)

// Validate refuses a declaration with any required field missing, naming the
// field; a missing confirmation predicate is ErrActionTypeNoConfirmation.
func (a ActionType) Validate() error {
	if strings.TrimSpace(a.ConfirmationPredicate) == "" {
		return ErrActionTypeNoConfirmation
	}
	bad := func(field, format string, args ...any) error {
		return fmt.Errorf("%w: %s: %s", ErrActionTypeInvalid, field, fmt.Sprintf(format, args...))
	}
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }
	switch {
	case blank(a.ID):
		return bad("id", "required")
	case a.Version <= 0:
		return bad("version", "must be positive, got %d", a.Version)
	case blank(a.IntendedOutcome):
		return bad("intended_outcome", "required")
	case len(a.Operations) == 0:
		return bad("operations", "at least one connector operation is required")
	case len(a.AffectedKinds) == 0:
		return bad("affected_kinds", "at least one kind is required")
	case len(a.RequiredPermissions) == 0:
		return bad("required_permissions", "at least one permission is required")
	case len(a.ExpectedTransitions) == 0:
		return bad("expected_transitions", "at least one expected source transition is required")
	case blank(a.Cancellation):
		return bad("cancellation", "required")
	case blank(a.RiskClass):
		return bad("risk_class", "required")
	case blank(a.HazardClass):
		return bad("hazard_class", "required (declare \"none\" for no physical consequence)")
	case a.ConfirmationDeadline <= 0:
		return bad("confirmation_deadline", "must be positive")
	case blank(a.Compensation):
		return bad("compensation", "required")
	case a.ApprovalExpiry <= 0:
		return bad("approval_expiry", "must be positive (how long an approval may wait and stay valid)")
	case a.EscalationWaits.Approver <= 0:
		return bad("escalation_waits.approver", "must be positive")
	case a.EscalationWaits.Supervisor <= 0:
		return bad("escalation_waits.supervisor", "must be positive")
	case a.EscalationWaits.Approver+a.EscalationWaits.Supervisor >= a.ApprovalExpiry:
		return bad("escalation_waits", "the approver and supervisor waits (%s) must add up to less than the approval expiry (%s), so the Operators are asked before it",
			a.EscalationWaits.Approver+a.EscalationWaits.Supervisor, a.ApprovalExpiry)
	}
	for i, op := range a.Operations {
		if blank(op.Name) {
			return bad(fmt.Sprintf("operations[%d].name", i), "required")
		}
		if len(op.ParameterSchema) == 0 || !json.Valid(op.ParameterSchema) {
			return bad(fmt.Sprintf("operations[%d].parameter_schema", i), "a JSON schema is required")
		}
	}
	for i, k := range a.AffectedKinds {
		if err := ValidateEntityKind(k); err != nil {
			return bad(fmt.Sprintf("affected_kinds[%d]", i), "%q is not a kind name", k)
		}
	}
	for i, p := range a.RequiredPermissions {
		if blank(p) {
			return bad(fmt.Sprintf("required_permissions[%d]", i), "empty")
		}
	}
	if err := a.CostModel.validate(); err != nil {
		return bad("cost_model", "%v", err)
	}
	for i, tr := range a.ExpectedTransitions {
		if blank(tr.Kind) || blank(tr.Property) || blank(tr.To) {
			return bad(fmt.Sprintf("expected_transitions[%d]", i), "kind, property and to are required")
		}
	}
	for i, r := range a.Preconditions {
		if blank(r) {
			return bad(fmt.Sprintf("preconditions[%d]", i), "empty rule id")
		}
	}
	return nil
}

func (c ActionCostModel) validate() error {
	switch {
	case strings.TrimSpace(c.Basis) == "":
		return errors.New("basis is required")
	case c.Method == "" && c.Currency == "":
		return errors.New("declare a fixed amount with its currency, or the method that estimates it")
	case c.Amount < 0:
		return errors.New("amount is negative")
	}
	return nil
}

// Key is the declaration's identity: "<id>@<version>".
func (a ActionType) Key() string { return fmt.Sprintf("%s@%d", a.ID, a.Version) }
