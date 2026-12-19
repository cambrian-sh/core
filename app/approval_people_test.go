package app

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
)

// ADR-0142 D18 (ENG-2916) at the composition root: a plugin declares the
// people source at Register; the root injects it at hub construction behind a
// fail-closed indirection (AGENTS.md §2.3); without one the hub gets the
// explicit OSS default, every person active.

type peopleSourcePlugin struct{ src ApprovalPeopleSource }

func (p *peopleSourcePlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "people", DisplayName: "people", Version: "test"}
}

func (p *peopleSourcePlugin) Register(r *Registry) error { return r.SetApprovalPeople("people", p.src) }

type activeSet map[string]bool

func (a activeSet) PersonActive(_ context.Context, id string) (bool, error) { return a[id], nil }

func TestApprovalPeople_InjectedAtHubConstruction(t *testing.T) {
	ctx := context.Background()
	cfg := config.DefaultConfig()
	cfg.Approvals.AllowInMemoryStore = true // no database here (CAMBR-DF93)
	cfg.Approvals.Rules = append(cfg.Approvals.Rules, config.ApprovalRuleConfig{Class: "person_test", Approvers: []string{"person:ana"}})
	ana := domain.Approver{Principal: domain.UserPrincipal("ana")}
	raise := func(h *domain.AddressedHub, obj string) domain.ApprovalItem {
		it, err := h.Raise(ctx, domain.ApprovalRequest{Kind: "person_test", ActionClass: "person_test", Object: obj, Beneficiary: domain.UserPrincipal("asker")})
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	oss, err := applyPlugins(Options{})
	if err != nil {
		t.Fatal(err)
	}
	h, err := buildApprovalHub(ctx, cfg, nil, nil, nil, oss.opts.ApprovalRoleHolders, oss.opts.ApprovalPeople)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Answer(ctx, raise(h, "a").ID, domain.ApprovalAnswer{Approved: true, By: ana}); err != nil {
		t.Fatalf("OSS: the named person answers: %v", err)
	}
	var dir domain.ApprovalPeople
	composed, err := applyPlugins(Options{Plugins: []Plugin{&peopleSourcePlugin{src: func() domain.ApprovalPeople { return dir }}}})
	if err != nil || composed.opts.ApprovalPeople == nil {
		t.Fatalf("the declared source must reach the options: %v", err)
	}
	h, err = buildApprovalHub(ctx, cfg, nil, nil, nil, composed.opts.ApprovalRoleHolders, composed.opts.ApprovalPeople)
	if err != nil {
		t.Fatal(err)
	}
	it := raise(h, "b")
	if _, err := h.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: ana}); err == nil {
		t.Fatal("before the plugin's directory is ready, a person rule addresses nobody")
	}
	dir = activeSet{}
	if _, err := h.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: ana}); err == nil {
		t.Fatal("a person not active in the directory must not answer")
	}
	dir = activeSet{"ana": true}
	if _, err := h.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: ana}); err != nil {
		t.Fatalf("an active person answers: %v", err)
	}
	if err := (&Registry{}).SetApprovalPeople("x", nil); err == nil {
		t.Fatal("a nil source must be refused")
	}
}
