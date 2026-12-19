package app

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
)

// ADR-0142 D18 (ENG-2914) at the composition root: a plugin declares the role
// source at Register; the root injects it into the hub at construction behind
// a fail-closed indirection (AGENTS.md §2.3); without one the hub gets the
// explicit OSS default and role rules check the stored role set.

type roleSourcePlugin struct{ src ApprovalRoleHoldersSource }

func (p *roleSourcePlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "dir", DisplayName: "dir", Version: "test"}
}

func (p *roleSourcePlugin) Register(r *Registry) error { return r.SetApprovalRoleHolders("dir", p.src) }

type fixedHolders []domain.PrincipalRef

func (f fixedHolders) RoleHolders(context.Context, string) ([]domain.PrincipalRef, error) {
	return f, nil
}

func TestApprovalRoleHolders_InjectedAtHubConstruction(t *testing.T) {
	ctx := context.Background()
	cfg := config.DefaultConfig()
	cfg.Approvals.AllowInMemoryStore = true // no database here (CAMBR-DF93)
	cfg.Approvals.Rules = append(cfg.Approvals.Rules, config.ApprovalRuleConfig{Class: "pay_test", Approvers: []string{"role:finance"}})
	raise := func(h *domain.AddressedHub) domain.ApprovalItem {
		it, err := h.Raise(ctx, domain.ApprovalRequest{Kind: "pay_test", ActionClass: "pay_test", Object: "p/1", Beneficiary: domain.UserPrincipal("asker")})
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	manual := domain.Approver{Principal: domain.UserPrincipal("manual"), Roles: []string{"finance"}}

	// OSS: no plugin, the explicit default: the stored role set answers.
	oss, err := applyPlugins(Options{})
	if err != nil {
		t.Fatal(err)
	}
	h, err := buildApprovalHub(ctx, cfg, nil, nil, nil, oss.opts.ApprovalRoleHolders, nil)
	if err != nil {
		t.Fatal(err)
	}
	it := raise(h)
	if _, err := h.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: manual}); err != nil {
		t.Fatalf("OSS: a stored role answers a role rule: %v", err)
	}

	// A plugin's source: nobody until it is ready, then only its holders.
	var ready domain.ApprovalRoleHolders
	composed, err := applyPlugins(Options{Plugins: []Plugin{&roleSourcePlugin{src: func() domain.ApprovalRoleHolders { return ready }}}})
	if err != nil || composed.opts.ApprovalRoleHolders == nil {
		t.Fatalf("the declared source must reach the options: %v", err)
	}
	h, err = buildApprovalHub(ctx, cfg, nil, nil, nil, composed.opts.ApprovalRoleHolders, nil)
	if err != nil {
		t.Fatal(err)
	}
	it = raise(h)
	holder := domain.Approver{Principal: domain.UserPrincipal("fin")}
	if _, err := h.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: holder}); err == nil {
		t.Fatal("before the plugin's directory is ready, a role rule admits nobody")
	}
	ready = fixedHolders{domain.UserPrincipal("fin")}
	if _, err := h.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: manual}); err == nil {
		t.Fatal("a stored role outside the directory must not answer")
	}
	if _, err := h.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: holder}); err != nil {
		t.Fatalf("the directory's holder: %v", err)
	}
	if err := (&Registry{}).SetApprovalRoleHolders("x", nil); err == nil {
		t.Fatal("a nil source must be refused")
	}
}
