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
// Pending tests skip naming their M2 ticket; with CAMBRIAN_ACCEPTANCE_RED=1 they
// run on and fail on the missing behaviour.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const a3RedEnv = "CAMBRIAN_ACCEPTANCE_RED"

const a3T8 = "ENG-2356 (M2-T8 rule-reference step; core RuleEvaluator port)"

func a3Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv(a3RedEnv) == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// D10 Core references to rules: a core port domain.RuleEvaluator, registered by
// premium through app.Registry; its OSS default fails closed; no rule semantics
// in core.
func TestA3_D10_OSSRuleEvaluatorFailsClosed(t *testing.T) {
	a3Pending(t, a3T8, "no domain.RuleEvaluator port")
	// Real today: the port is declared nowhere in package domain. A source scan
	// keeps this file compiling before the type exists.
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
	// Intended once the port exists: the OSS default evaluator (no premium)
	// answers every Evaluate with unknown and a stable reason, and a core action
	// precondition referencing a rule id blocks; with a premium evaluator
	// registered through app.Registry the precondition follows its answer.
	t.Fatal("ADR-0163 D10: fail-closed default not checked yet")
}
