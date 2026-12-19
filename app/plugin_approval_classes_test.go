package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
)

// Registry.DeclareApprovalClass (T-20261121-domain-knowledge-reviews-go-to-operators-not):
// a plugin declares who answers the approvals it raises under its own action
// class, so core's shipped policy names no plugin class (AGENTS.md §5.1). The
// row reaches the composition, the hub routes the class by it (the beneficiary
// answers first), and the operator's approvals config still replaces it.

const pluginReviewClass = "acme_area_review"

type approvalClassPlugin struct {
	name string
	rows []domain.ApprovalClassRule
}

func (p *approvalClassPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: p.name, DisplayName: p.name, Version: "test"}
}

func (p *approvalClassPlugin) Register(r *Registry) error {
	for _, row := range p.rows {
		if err := r.DeclareApprovalClass(row); err != nil {
			return err
		}
	}
	return nil
}

func reviewRow() domain.ApprovalClassRule {
	return domain.ApprovalClassRule{Class: pluginReviewClass, Approvers: []string{"self", "operator"}}
}

func TestDeclareApprovalClass_RoutesTheClassToTheBeneficiary(t *testing.T) {
	composed, err := applyPlugins(Options{Plugins: []Plugin{&approvalClassPlugin{name: "acme", rows: []domain.ApprovalClassRule{reviewRow()}}}})
	if err != nil {
		t.Fatalf("applyPlugins: %v", err)
	}
	if len(composed.opts.ApprovalClasses) != 1 || composed.opts.ApprovalClasses[0].Class != pluginReviewClass {
		t.Fatalf("composed approval classes = %+v", composed.opts.ApprovalClasses)
	}
	ctx := context.Background()
	hub, err := buildApprovalHub(ctx, memoryApprovalsConfig(), nil, composed.opts.ApprovalClasses, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := domain.UserPrincipal("area-owner")
	it, err := hub.Raise(ctx, domain.ApprovalRequest{Kind: domain.ApprovalKindKnowledgeCommit, ActionClass: pluginReviewClass,
		Beneficiary: owner, AgentID: "drafter", Object: "set-1"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, why := hub.Answerable(ctx, it, domain.Approver{Principal: owner}); !ok {
		t.Fatalf("the area owner cannot answer the review: %s (rules %v)", why, it)
	}
	if ok, _ := hub.Answerable(ctx, it, domain.Approver{Principal: domain.UserPrincipal("someone-else")}); ok {
		t.Fatal("a person who is neither the beneficiary nor an operator may answer")
	}
	if got, err := hub.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: owner}}); err != nil || got.State != domain.ApprovalApproved {
		t.Fatalf("the area owner approves: %+v %v", got, err)
	}

	// Without the declaration the same class falls to "*": operators only.
	bare, err := buildApprovalHub(ctx, memoryApprovalsConfig(), nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	it2, err := bare.Raise(ctx, domain.ApprovalRequest{Kind: domain.ApprovalKindKnowledgeCommit, ActionClass: pluginReviewClass,
		Beneficiary: owner, AgentID: "drafter", Object: "set-2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bare.Answer(ctx, it2.ID, domain.ApprovalAnswer{Approved: true, By: domain.Approver{Principal: owner}}); !errors.Is(err, domain.ErrApprovalNotAddressee) {
		t.Fatalf("undeclared class answered by the beneficiary: %v", err)
	}
}

func TestDeclareApprovalClass_OperatorConfigReplacesTheDeclaredRow(t *testing.T) {
	cfg := memoryApprovalsConfig()
	cfg.Approvals.Rules = []config.ApprovalRuleConfig{{Class: pluginReviewClass, Approvers: []string{"role:quality"}}}
	hub, err := buildApprovalHub(context.Background(), cfg, nil, []domain.ApprovalClassRule{reviewRow()}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	it, err := hub.Raise(context.Background(), domain.ApprovalRequest{Kind: domain.ApprovalKindKnowledgeCommit, ActionClass: pluginReviewClass,
		Beneficiary: domain.UserPrincipal("area-owner"), AgentID: "drafter", Object: "set-3"})
	if err != nil {
		t.Fatal(err)
	}
	if got := domain.RulesString(it.Rules); got != "role:quality" {
		t.Fatalf("rules = %q; the operator's row must win", got)
	}
}

func TestDeclareApprovalClass_RefusesMalformedConflictingAndShipped(t *testing.T) {
	for name, rows := range map[string][]domain.ApprovalClassRule{
		"empty class":  {{Class: " ", Approvers: []string{"self"}}},
		"fallback":     {{Class: "*", Approvers: []string{"self"}}},
		"no approvers": {{Class: pluginReviewClass}},
		"bad approver": {{Class: pluginReviewClass, Approvers: []string{"boss"}}},
		"two answers":  {reviewRow(), {Class: pluginReviewClass, Approvers: []string{"operator"}}},
	} {
		if _, err := applyPlugins(Options{Plugins: []Plugin{&approvalClassPlugin{name: "acme", rows: rows}}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// An identical repeat (two plugins of one product) is a no-op.
	composed, err := applyPlugins(Options{Plugins: []Plugin{
		&approvalClassPlugin{name: "a", rows: []domain.ApprovalClassRule{reviewRow()}},
		&approvalClassPlugin{name: "b", rows: []domain.ApprovalClassRule{reviewRow()}},
	}})
	if err != nil || len(composed.opts.ApprovalClasses) != 1 {
		t.Fatalf("identical repeat: %+v %v", composed.opts.ApprovalClasses, err)
	}
	// A plugin must not reroute a class core ships.
	_, err = buildApprovalHub(context.Background(), memoryApprovalsConfig(), nil,
		[]domain.ApprovalClassRule{{Class: domain.ApprovalClassTool, Approvers: []string{"self"}}}, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "already routed") {
		t.Fatalf("redeclaring a shipped class: %v", err)
	}
}

// memoryApprovalsConfig is the default config with the development override
// that lets the approval hub run without a database (CAMBR-DF93).
func memoryApprovalsConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Approvals.AllowInMemoryStore = true
	return cfg
}
