package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/metabolism/compose"
	skilldiscovery "github.com/cambrian-sh/core/internal/skill/discovery"
	"github.com/cambrian-sh/core/internal/storage"
)

// ADR-0075 Amendment A with ADR-0126 D14 end to end: a plugin ships a profile
// and its skill as folders and publishes the profile's tools to internal
// agents. On the default single-agent lane the composer puts the profile's
// tools and skill into the request worker's composition, and the composed
// runtime's write call reaches the plugin's handler through the tool
// executor's lease ceiling; a tool the plugin publishes outside the profile is
// not composed. This is how a plugin's specialist (the premium study designer,
// ENG-2834) reaches the default lane. Real: applyPlugins, the composition
// root's agent registration and its registry, the skill registry built from
// the same folders, registerPublishedAgentTools, the composer and the
// executor. Fake: the plugin's handlers.

type composePlugin struct {
	profiles, skills string
	drafts           atomic.Int32
}

func (p *composePlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "compose-test", DisplayName: "compose-test", Version: "test"}
}

func (p *composePlugin) Register(r *Registry) error {
	if err := r.AddAgentProfileDir(p.profiles); err != nil {
		return err
	}
	if err := r.AddSkillDir(p.skills); err != nil {
		return err
	}
	read := publishedFn(func(context.Context, json.RawMessage) (domain.PublishedToolResult, error) {
		return domain.PublishedToolResult{Text: "ok"}, nil
	})
	draft := publishedFn(func(ctx context.Context, _ json.RawMessage) (domain.PublishedToolResult, error) {
		if domain.PrincipalFromContext(ctx).IsZero() {
			return domain.PublishedToolResult{}, errors.New("no principal")
		}
		p.drafts.Add(1)
		return domain.PublishedToolResult{Text: "plan drafted"}, nil
	})
	for _, t := range []struct {
		name string
		eff  domain.ToolEffect
		h    domain.PublishedToolHandler
	}{
		{"read_plan", domain.EffectRead, read},
		{"draft_plan", domain.EffectWrite, draft},
		{"erase_everything", domain.EffectWrite, draft},
	} {
		if err := r.PublishTool("compose-test", domain.PublishedTool{Name: t.name, Description: t.name,
			InputSchema: []byte(`{"type":"object"}`), Effects: []domain.ToolEffect{t.eff}, AgentCallable: true}, t.h); err != nil {
			return err
		}
	}
	return nil
}

const composeProfile = `name: plan-drafter
description: Answers a question by drafting a plan with the planning tools of a plugin.
role: "You draft plans."
capabilities:
  - analysis
skills:
  - plan-drafting
tools:
  - read_plan
  - draft_plan
trust_tier: first-party
`

const composeSkill = `---
name: plan-drafting
description: Draft a plan from a question.
tools:
  - read_plan
  - draft_plan
---

Read the question, then draft the plan with draft_plan.
`

func TestE2E_DefaultLaneComposesAPluginProfile(t *testing.T) {
	ctx := context.Background()
	agentsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentsDir, storage.ProfileRuntimeFile), []byte("# runtime\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	plugin := &composePlugin{profiles: filepath.Join(root, "profiles"), skills: filepath.Join(root, "skills")}
	for _, d := range []string{plugin.profiles, filepath.Join(plugin.skills, "plan-drafting")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(plugin.profiles, "plan-drafter.yaml"), []byte(composeProfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugin.skills, "plan-drafting", "SKILL.md"), []byte(composeSkill), 0o644); err != nil {
		t.Fatal(err)
	}

	b, _ := bootAgentsWith(t, agentsDir, []Plugin{plugin}, func(c *config.Config) { c.Execution.Workers.Composed = true })
	runtimeID := b.cfg.Execution.Workers.RuntimeID()
	skills := domain.NewInMemorySkillRegistry()
	if _, err := skilldiscovery.LoadRegistryDirs(kernelSkillDirs(b.composed.skillDirs), skills); err != nil {
		t.Fatal(err)
	}
	reg := domain.NewInMemoryToolRegistry()
	handler, _, err := registerPublishedAgentTools(reg, domain.AllowAllAuthorizer{}, b.composed.publishedTools)
	if err != nil {
		t.Fatal(err)
	}
	leases := domain.NewComposedLeases()
	overlay := domain.NewRunGrantOverlay()
	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{
		Registry: reg, Grants: domain.NewInMemoryGrantsStore(), Authz: domain.AllowAllAuthorizer{},
		LeaseCeiling: leases,
	}, domain.ToolExecutor{Handler: handler, Overlay: overlay, InlineThreshold: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	c := &compose.Composer{RuntimeID: runtimeID, Agents: b.reg, Manifests: b.reg, Tools: te,
		Scope: te.ScopeAllows, Skills: skills, Leases: leases, Overlay: overlay, Fleet: b.reg}

	runtime, comp, err := c.ComposeRequest(ctx, "lease-plan", "Draft a plan for next week", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"read_plan", "draft_plan"} {
		if !slices.Contains(comp.Tools, want) {
			t.Errorf("the composition lacks the plugin profile's %s: %v", want, comp.Tools)
		}
	}
	if slices.Contains(comp.Tools, "erase_everything") {
		t.Fatalf("a published tool outside every profile was composed: %v", comp.Tools)
	}
	if !slices.Contains(comp.Skills, "plan-drafting") || !slices.Contains(comp.Professions, "plan-drafter") {
		t.Fatalf("composition skills %v professions %v", comp.Skills, comp.Professions)
	}
	resp := te.Execute(ctx, domain.ToolCallRequest{AgentID: runtime, SessionTokenID: "lease-plan",
		ToolName: "draft_plan", ArgsJSON: []byte(`{}`)})
	if resp.Denied || resp.Error != "" || plugin.drafts.Load() != 1 {
		t.Fatalf("draft_plan on the composed lease: %+v drafts=%d", resp, plugin.drafts.Load())
	}
	if resp := te.Execute(ctx, domain.ToolCallRequest{AgentID: runtime, SessionTokenID: "lease-other",
		ToolName: "draft_plan", ArgsJSON: []byte(`{}`)}); !resp.Denied {
		t.Fatalf("an uncomposed lease called draft_plan: %+v", resp)
	}
}
