package domain

// Acceptance test of ADR-0163 (operations brain rule language, revision 3,
// accepted rev 2304) that belongs to core — written before the feature code
// (M2-T1, ENG-2348). ADR-0163 D10/D11 put exactly one rule part in core: the
// domain.RuleEvaluator port, registered by premium through app.Registry, whose
// OSS default fails closed (a precondition without premium blocks). The rest of
// ADR-0163's tests are in cambrian-premium pipeline/acceptance_adr0163_test.go.
//
// This is the "open-core test (OSS precondition blocks)" named by M2-T8; it has
// no ID in the ADR's list, so it is named by its decision (D10).
//
// Green since M2-T8 (ENG-2356): the port and its fail-closed default exist.

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// D10 Core references to rules: a core port domain.RuleEvaluator, registered by
// premium through app.Registry (app TestRegistry_SetRuleEvaluator...); its OSS
// default fails closed; no rule semantics in core.
func TestA3_D10_OSSRuleEvaluatorFailsClosed(t *testing.T) {
	// The port is an interface declared in package domain.
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	found := false
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			if ts, ok := n.(*ast.TypeSpec); ok && ts.Name.Name == "RuleEvaluator" {
				if _, isIface := ts.Type.(*ast.InterfaceType); isIface {
					found = true
				}
			}
			return !found
		})
	}
	if !found {
		t.Fatal("ADR-0163 D10: package domain declares no interface RuleEvaluator")
	}

	ctx := context.Background()
	at := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	req := RuleEvaluationRequest{RuleID: "line3.overheat", Subjects: []string{"line/3"},
		Principal: AgentPrincipal("monitor"), At: at}

	// The OSS default answers every evaluation unknown with a stable reason.
	d, err := FailClosedRuleEvaluator{}.EvaluateRule(ctx, req)
	if err != nil {
		t.Fatalf("the fail-closed default answers, it does not error: %v", err)
	}
	if d.Result != RuleUnknown || len(d.Reasons) != 1 || d.Reasons[0].Kind != RuleReasonUnavailable ||
		!d.At.Equal(at) || d.View != ObjectViewObserved {
		t.Fatalf("OSS default decision = %+v", d)
	}

	// A core precondition referencing a rule blocks without premium: with the
	// default and with no evaluator at all.
	for name, ev := range map[string]RuleEvaluator{"default": FailClosedRuleEvaluator{}, "nil": nil} {
		if _, err := RulePrecondition(ctx, ev, req); !errors.Is(err, ErrRulePreconditionBlocked) {
			t.Fatalf("%s evaluator: a precondition without premium must block, got %v", name, err)
		}
	}

	// With an evaluator registered, the precondition follows its answer: true
	// holds; false, unknown and an evaluation error block.
	for result, holds := range map[RuleTruth]bool{RuleTrue: true, RuleFalse: false, RuleUnknown: false} {
		ev := fixedRuleEvaluator{d: RuleDecision{Rule: "line3.overheat@2", At: at, View: ObjectViewObserved, Result: result}}
		d, err := RulePrecondition(ctx, ev, req)
		if holds != (err == nil) || d.Rule != "line3.overheat@2" {
			t.Fatalf("%s: holds=%v err=%v decision=%+v", result, holds, err, d)
		}
	}
	if _, err := RulePrecondition(ctx, fixedRuleEvaluator{err: errors.New("no version in effect")}, req); !errors.Is(err, ErrRulePreconditionBlocked) {
		t.Fatalf("an evaluation error must block: %v", err)
	}
}

type fixedRuleEvaluator struct {
	d   RuleDecision
	err error
}

func (f fixedRuleEvaluator) EvaluateRule(context.Context, RuleEvaluationRequest) (RuleDecision, error) {
	return f.d, f.err
}
