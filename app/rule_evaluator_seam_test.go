package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0163 D10 (M2-T8, ENG-2356): premium registers the rule evaluator through
// app.Registry; without one the kernel holds the fail-closed default.

type trueRuleEvaluator struct{}

func (trueRuleEvaluator) EvaluateRule(_ context.Context, req domain.RuleEvaluationRequest) (domain.RuleDecision, error) {
	return domain.RuleDecision{Rule: req.RuleID + "@1", At: req.At, View: domain.ObjectViewObserved, Result: domain.RuleTrue}, nil
}

type rulePlugin struct {
	name string
	ev   domain.RuleEvaluator
}

func (p *rulePlugin) Manifest() PluginManifest {
	return PluginManifest{ID: p.name, DisplayName: p.name, Version: "test"}
}

func (p *rulePlugin) Register(r *Registry) error { return r.SetRuleEvaluator(p.name, p.ev) }

func TestRuleEvaluator_RegisteredReachesKernelServicesElseFailsClosed(t *testing.T) {
	ctx := context.Background()
	req := domain.RuleEvaluationRequest{RuleID: "r", Subjects: []string{"line/3"}, Principal: domain.AgentPrincipal("a"), At: time.Now()}

	// OSS: no plugin, the default blocks a precondition.
	composed, err := applyPlugins(Options{})
	if err != nil {
		t.Fatal(err)
	}
	oss := ruleEvaluatorOrDefault(composed.opts.RuleEvaluator)
	if _, ok := oss.(domain.FailClosedRuleEvaluator); !ok {
		t.Fatalf("OSS kernel rule evaluator = %T, want the fail-closed default", oss)
	}
	if _, err := domain.RulePrecondition(ctx, oss, req); !errors.Is(err, domain.ErrRulePreconditionBlocked) {
		t.Fatalf("OSS precondition: %v", err)
	}

	// Premium registers its evaluator; the precondition follows its answer.
	composed, err = applyPlugins(Options{Plugins: []Plugin{&rulePlugin{name: "reactive", ev: trueRuleEvaluator{}}}})
	if err != nil {
		t.Fatal(err)
	}
	ev := ruleEvaluatorOrDefault(composed.opts.RuleEvaluator)
	if _, err := domain.RulePrecondition(ctx, ev, req); err != nil {
		t.Fatalf("registered evaluator answering true: %v", err)
	}

	// Tier-1 replace-one; nil refused.
	if _, err := applyPlugins(Options{Plugins: []Plugin{&rulePlugin{name: "a", ev: trueRuleEvaluator{}}, &rulePlugin{name: "b", ev: trueRuleEvaluator{}}}}); err == nil {
		t.Fatal("a second plugin took ownership of rule evaluation")
	}
	if err := (&Registry{}).SetRuleEvaluator("x", nil); err == nil {
		t.Fatal("a nil rule evaluator was registered")
	}
}

type countingLedger struct{ n int }

func (c *countingLedger) Record(context.Context, domain.LedgerRecord) (domain.LedgerEntry, error) {
	c.n++
	return domain.LedgerEntry{ID: "led_x"}, nil
}

// KernelServices.RunLedger refuses until the ledger is bound (ledger off), then
// records through the kernel's writer.
func TestRunLedgerHolder_RefusesUnboundThenRecords(t *testing.T) {
	h := &runLedgerHolder{}
	if _, err := h.Record(context.Background(), domain.LedgerRecord{Kind: domain.LedgerComputed}); !errors.Is(err, domain.ErrRunLedgerUnavailable) {
		t.Fatalf("unbound holder: %v", err)
	}
	h.bind(nil)
	if _, err := h.Record(context.Background(), domain.LedgerRecord{Kind: domain.LedgerComputed}); !errors.Is(err, domain.ErrRunLedgerUnavailable) {
		t.Fatalf("holder bound to nil: %v", err)
	}
	w := &countingLedger{}
	h.bind(w)
	if e, err := h.Record(context.Background(), domain.LedgerRecord{Kind: domain.LedgerComputed}); err != nil || e.ID != "led_x" || w.n != 1 {
		t.Fatalf("bound holder: %+v %v (records %d)", e, err, w.n)
	}
}
