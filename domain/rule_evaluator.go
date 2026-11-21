package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Core references to rules (ADR-0163 D10, accepted rev 2304; M2-T8, ENG-2356).
//
// A core declaration that needs a precondition (action types, ADR A9) names a
// rule id and asks this port whether it holds. The port carries no rule
// semantics: the rule language, the store, the evaluator and the budgets are
// premium (ADR-0163 D11), registered through app.Registry.SetRuleEvaluator.
// Without premium the kernel holds FailClosedRuleEvaluator, which answers every
// evaluation unknown, so a precondition without premium blocks — a rule nobody
// can evaluate is never read as satisfied.

// RuleTruth is a rule's three-valued answer (ADR-0163 D3).
type RuleTruth string

const (
	RuleTrue    RuleTruth = "true"
	RuleFalse   RuleTruth = "false"
	RuleUnknown RuleTruth = "unknown"
)

// RuleReasonUnavailable is the stable reason of an unknown answered because no
// rule evaluator is registered (an OSS kernel).
const RuleReasonUnavailable = "rule_evaluator_unavailable"

// RuleReason is one cause of an unknown answer (ADR-0163 D3: missing, stale,
// access_denied, error; RuleReasonUnavailable here), naming the input it comes
// from when there is one.
type RuleReason struct {
	Kind   string `json:"kind"`
	Input  string `json:"input,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// RuleEvaluationRequest is one evaluation: rule@version (Version > 0) or the
// version of RuleID in effect at At (Version 0), for the subject objects, as
// Principal, at the explicit time At, in the history view View ("" = observed).
type RuleEvaluationRequest struct {
	RuleID    string
	Version   int
	Subjects  []string
	Principal PrincipalRef
	At        time.Time
	View      string
}

// RuleDecision is one evaluation's recordable outcome (ADR-0163 D8): the rule
// version that answered, the evaluation time and view, a digest of the inputs
// it read, the result and, for unknown, the reasons.
type RuleDecision struct {
	Rule        string       `json:"rule"` // rule@version; "" when none answered
	At          time.Time    `json:"at"`
	View        string       `json:"view"`
	InputDigest string       `json:"input_digest,omitempty"`
	Result      RuleTruth    `json:"result"`
	Reasons     []RuleReason `json:"reasons,omitempty"`
}

// RuleEvaluator is the core port to the rule evaluator (ADR-0163 D10). An
// error means the request could not be answered at all (no such rule version
// in effect, the rule closed to the principal, an invalid request); every
// evaluation failure past that is an unknown decision, never false.
type RuleEvaluator interface {
	EvaluateRule(ctx context.Context, req RuleEvaluationRequest) (RuleDecision, error)
}

// FailClosedRuleEvaluator is the OSS default: no rule can be evaluated, so
// every answer is unknown with RuleReasonUnavailable.
type FailClosedRuleEvaluator struct{}

// EvaluateRule implements RuleEvaluator.
func (FailClosedRuleEvaluator) EvaluateRule(_ context.Context, req RuleEvaluationRequest) (RuleDecision, error) {
	view := req.View
	if view == "" {
		view = ObjectViewObserved
	}
	return RuleDecision{At: req.At.UTC(), View: view, Result: RuleUnknown, Reasons: []RuleReason{{
		Kind: RuleReasonUnavailable, Detail: "no rule evaluator is registered in this deployment (rules are a premium part, ADR-0163 D11)",
	}}}, nil
}

// ErrRulePreconditionBlocked is a precondition that does not hold: the rule
// answered false or unknown, or could not be evaluated.
var ErrRulePreconditionBlocked = errors.New("rule precondition blocks")

// RulePrecondition decides a precondition that references a rule: it holds
// only when the evaluator answers true. A nil evaluator is the OSS default
// (fail closed). The decision is returned either way, for the record.
func RulePrecondition(ctx context.Context, ev RuleEvaluator, req RuleEvaluationRequest) (RuleDecision, error) {
	if ev == nil {
		ev = FailClosedRuleEvaluator{}
	}
	d, err := ev.EvaluateRule(ctx, req)
	if err != nil {
		return d, fmt.Errorf("%w: %s: %w", ErrRulePreconditionBlocked, req.RuleID, err)
	}
	if d.Result != RuleTrue {
		return d, fmt.Errorf("%w: %s answered %s", ErrRulePreconditionBlocked, req.RuleID, d.Result)
	}
	return d, nil
}
