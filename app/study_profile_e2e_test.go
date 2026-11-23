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

// ENG-2508 end to end: on the default single-agent lane the shipped
// study-designer profile puts the study tools a premium plugin offers to
// internal agents (ADR-0126 D14) and the study-design skill into the request
// worker's composition, and the composed runtime's design_study call reaches
// the plugin's handler through the tool executor's lease ceiling. The shipped
// study-reviewer profile is another agent (ADR-0167 D10) whose allowlist is
// the two read-only study tools. Real: the shipped agents/ and skills/
// directories, applyPlugins, registerPublishedAgentTools, the composer and
// the executor. Fake: the plugin's handlers and the agent registry's storage.

type studyPlugin struct{ designs atomic.Int32 }

func (p *studyPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "study-test", DisplayName: "study-test", Version: "test"}
}

func (p *studyPlugin) Register(r *Registry) error {
	obj := []byte(`{"type":"object"}`)
	read := publishedFn(func(context.Context, json.RawMessage) (domain.PublishedToolResult, error) {
		return domain.PublishedToolResult{Text: "ok"}, nil
	})
	design := publishedFn(func(ctx context.Context, _ json.RawMessage) (domain.PublishedToolResult, error) {
		if domain.PrincipalFromContext(ctx).IsZero() {
			return domain.PublishedToolResult{}, errors.New("no principal")
		}
		p.designs.Add(1)
		return domain.PublishedToolResult{Text: "study forklifts is armed and running"}, nil
	})
	for _, t := range []struct {
		name string
		eff  domain.ToolEffect
		h    domain.PublishedToolHandler
	}{
		{"study_blocks", domain.EffectRead, read}, {"check_study_design", domain.EffectRead, read},
		{"design_study", domain.EffectWrite, design}, {"get_study_record", domain.EffectRead, read},
		{"get_study_run", domain.EffectRead, read}, {"get_proposals", domain.EffectRead, read},
		{"list_objects", domain.EffectRead, read}, {"get_object", domain.EffectRead, read},
	} {
		if err := r.PublishTool("study-test", domain.PublishedTool{Name: t.name, Description: t.name, InputSchema: obj,
			Effects: []domain.ToolEffect{t.eff}, AgentCallable: true}, t.h); err != nil {
			return err
		}
	}
	return nil
}

func TestE2E_DefaultLaneComposesAndCallsDesignStudy(t *testing.T) {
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
	for _, id := range []string{"study-designer", "study-reviewer"} {
		if _, ok := fleet.defs[id]; !ok {
			t.Fatalf("the shipped %s profile was not discovered", id)
		}
	}
	if allow := fleet.manifests["study-reviewer"].ToolAllowlist; !slices.Equal(allow, []string{"get_study_record", "get_study_run"}) {
		t.Fatalf("the reviewer's allowlist is %v, want the two read-only study tools", allow)
	}
	skills := domain.NewInMemorySkillRegistry()
	if _, err := skilldiscovery.LoadRegistry(skillsDir, skills); err != nil {
		t.Fatal(err)
	}

	plugin := &studyPlugin{}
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

	runtime, comp, err := c.ComposeRequest(ctx, "lease-study", "How many forklifts do we need?", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"study_blocks", "check_study_design", "design_study", "get_study_record"} {
		if !slices.Contains(comp.Tools, want) {
			t.Errorf("the default-lane composition lacks %s: %v", want, comp.Tools)
		}
	}
	if !slices.Contains(comp.Skills, "study-design") || !slices.Contains(comp.Professions, "study-designer") {
		t.Fatalf("composition skills %v professions %v", comp.Skills, comp.Professions)
	}
	resp := te.Execute(ctx, domain.ToolCallRequest{AgentID: runtime, SessionTokenID: "lease-study",
		ToolName: "design_study", ArgsJSON: []byte(`{}`)})
	if resp.Denied || resp.Error != "" || plugin.designs.Load() != 1 {
		t.Fatalf("design_study on the composed lease: %+v designs=%d", resp, plugin.designs.Load())
	}
	if resp := te.Execute(ctx, domain.ToolCallRequest{AgentID: runtime, SessionTokenID: "lease-other",
		ToolName: "design_study", ArgsJSON: []byte(`{}`)}); !resp.Denied {
		t.Fatalf("an uncomposed lease called design_study: %+v", resp)
	}
}
