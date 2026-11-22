package app

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/metabolism/compose"
	skilldiscovery "github.com/cambrian-sh/core/internal/skill/discovery"
)

// ENG-2673 end to end: on the default single-agent lane (no pinned agent) the
// request worker is composed from the shipped profession profiles. The shipped
// operations profile puts the operations-brain tools a plugin offers to internal
// agents (ADR-0126 D14) and the operations-proposals skill into that
// composition, and the composed runtime's propose_rule call reaches the
// plugin's handler through the tool executor's lease ceiling and run grants.
// Real: the shipped agents/ and skills/ directories, applyPlugins,
// registerPublishedAgentTools, the composer and the executor. Fake: the
// plugin's handlers and the agent registry's storage.

type opsPlugin struct{ proposals atomic.Int32 }

func (p *opsPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "ops-test", DisplayName: "ops-test", Version: "test"}
}

func (p *opsPlugin) Register(r *Registry) error {
	obj := []byte(`{"type":"object"}`)
	read := publishedFn(func(context.Context, json.RawMessage) (domain.PublishedToolResult, error) {
		return domain.PublishedToolResult{Text: "ok"}, nil
	})
	propose := publishedFn(func(ctx context.Context, _ json.RawMessage) (domain.PublishedToolResult, error) {
		if domain.PrincipalFromContext(ctx).IsZero() {
			return domain.PublishedToolResult{}, errors.New("no principal")
		}
		p.proposals.Add(1)
		return domain.PublishedToolResult{Text: "rule late-promise v1 proposed; waiting for the owner"}, nil
	})
	for _, t := range []struct {
		name string
		eff  domain.ToolEffect
		h    domain.PublishedToolHandler
	}{
		{"list_objects", domain.EffectRead, read}, {"get_object", domain.EffectRead, read},
		{"evaluate_rule", domain.EffectRead, read}, {"propose_rule", domain.EffectWrite, propose},
		{"propose_monitor", domain.EffectWrite, propose},
		// ENG-2692: the premium models plugin publishes declare_model_use as a
		// write tool (ADR-0165 D9, D13).
		{"declare_model_use", domain.EffectWrite, propose},
	} {
		if err := r.PublishTool("ops-test", domain.PublishedTool{Name: t.name, Description: t.name, InputSchema: obj,
			Effects: []domain.ToolEffect{t.eff}, AgentCallable: true}, t.h); err != nil {
			return err
		}
	}
	return nil
}

// shippedFleet serves the discovered agents as the composer's registry.
type shippedFleet struct {
	defs      map[string]domain.AgentDefinition
	manifests map[string]*domain.AgentManifest
}

func (f shippedFleet) GetAgentByName(_ context.Context, name string) (*domain.AgentDefinition, error) {
	d, ok := f.defs[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return &d, nil
}

func (f shippedFleet) GetManifest(_ context.Context, id string) (*domain.AgentManifest, error) {
	return f.manifests[id], nil
}

func (f shippedFleet) GetAllAgents(context.Context) ([]domain.AgentDefinition, error) {
	out := make([]domain.AgentDefinition, 0, len(f.defs))
	for _, d := range f.defs {
		out = append(out, d)
	}
	return out, nil
}

func TestE2E_DefaultLaneComposesAndCallsProposeRule(t *testing.T) {
	ctx := context.Background()
	agentsDir, _ := filepath.Abs(filepath.Join("..", "agents"))
	skillsDir := filepath.Join("..", "skills")
	got, err := newBuiltinFilesystemAgentSource(agentsDir).withSkillTools(profileSkillIndex(skillsDir)).DiscoverAgents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fleet := shippedFleet{defs: map[string]domain.AgentDefinition{
		"composed_worker": {ID: "composed_worker", System: true},
	}, manifests: map[string]*domain.AgentManifest{}}
	for _, da := range got {
		if da.Definition.Profile != "" {
			fleet.defs[da.Definition.ID] = da.Definition
			fleet.manifests[da.Definition.ID] = da.Manifest
		}
	}
	if _, ok := fleet.defs["operations"]; !ok {
		t.Fatal("the shipped operations profile was not discovered")
	}
	skills := domain.NewInMemorySkillRegistry()
	if _, err := skilldiscovery.LoadRegistry(skillsDir, skills); err != nil {
		t.Fatal(err)
	}

	plugin := &opsPlugin{}
	composed, err := applyPlugins(Options{Plugins: []Plugin{plugin}})
	if err != nil {
		t.Fatal(err)
	}
	reg := domain.NewInMemoryToolRegistry()
	handler, _, err := registerPublishedAgentTools(reg, domain.AllowAllAuthorizer{}, composed.publishedTools)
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
	c := &compose.Composer{RuntimeID: "composed_worker", Agents: fleet, Manifests: fleet, Tools: te,
		Scope: te.ScopeAllows, Skills: skills, Leases: leases, Overlay: overlay, Fleet: fleet}

	runtime, comp, err := c.ComposeRequest(ctx, "lease-ops",
		"Propose a rule that flags any sale order whose promised date moved more than 7 days, with a backtest", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"list_objects", "get_object", "propose_rule", "propose_monitor", "declare_model_use"} {
		if !slices.Contains(comp.Tools, want) {
			t.Errorf("the default-lane composition lacks %s: %v", want, comp.Tools)
		}
	}
	if !slices.Contains(comp.Skills, "operations-proposals") || !slices.Contains(comp.Professions, "operations") {
		t.Fatalf("composition skills %v professions %v", comp.Skills, comp.Professions)
	}

	resp := te.Execute(ctx, domain.ToolCallRequest{AgentID: runtime, SessionTokenID: "lease-ops",
		ToolName: "propose_rule", ArgsJSON: []byte(`{}`)})
	if resp.Denied || resp.Error != "" || plugin.proposals.Load() != 1 {
		t.Fatalf("propose_rule on the composed lease: %+v proposals=%d", resp, plugin.proposals.Load())
	}
	// Another lease holds no composition and no grant: the same call is refused.
	if resp := te.Execute(ctx, domain.ToolCallRequest{AgentID: runtime, SessionTokenID: "lease-other",
		ToolName: "propose_rule", ArgsJSON: []byte(`{}`)}); !resp.Denied {
		t.Fatalf("an uncomposed lease called propose_rule: %+v", resp)
	}
}
