package network

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/grpc/metadata"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

// ENG-3250: tools a skill cannot confer because the run is bound to a step's
// tools are one info line naming them; a clip by policy or the principal's
// ceiling stays a warning per tool.
func TestLogSkillGrantClips_StepBoundIsInfoAndCeilingIsWarn(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	clip := func(tool, detail string) domain.AccessDecision {
		return domain.AccessDecision{Resource: domain.ResourceRef{Kind: domain.KindTool, ID: tool},
			Reason: domain.ReasonSkillGrantClipped, Detail: detail}
	}
	logSkillGrantClips(context.Background(), "study-design", "study-designer", []domain.AccessDecision{
		clip("design_study", domain.SkillGrantOutsideRunBound),
		clip("write_formulation", domain.SkillGrantOutsideRunBound),
		clip("rotate_keys", domain.SkillGrantOutsidePrincipalCeiling),
	})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want one warning and one info line, got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], `"level":"WARN"`) || !strings.Contains(lines[0], `"tool":"rotate_keys"`) ||
		!strings.Contains(lines[0], domain.SkillGrantOutsidePrincipalCeiling) {
		t.Errorf("warning line: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"level":"INFO"`) || !strings.Contains(lines[1], `"event":"skill_grant_outside_run_bound"`) ||
		!strings.Contains(lines[1], `"tools":["design_study","write_formulation"]`) {
		t.Errorf("info line: %s", lines[1])
	}
}

// ENG-3250 end to end on the agent plane: the REAL ListSkills skill load and
// ToolExecutor with the kernel's step tool scope in its lease ceiling. An
// agent_form step's run is bound to the block's tools (the bound is the
// kernel's, ADR-0167 I1); since ENG-3281 a skill granting no tool inside that
// bound is neither listed nor served there (outside the bound, no body, no
// grants), so the step run never spends a round loading it. The same agent's
// design session, which no step bounds, gets every tool the skill grants and
// can call them.
func TestSkillLoad_E2E_StepRunGetsOnlyItsBoundAndTheDesignSessionGetsTheSkill(t *testing.T) {
	s := lifecycleServer(&fakeSkillLifecycle{})
	reg := domain.NewInMemoryToolRegistry()
	for _, n := range []string{"design_study", "write_formulation", "fill_contract"} {
		reg.Register(domain.SystemTool{Name: n})
	}
	steps := domain.NewStepToolLeases()
	s.ToolExecutor = newTestToolExecutor(t, domain.ToolExecutorControls{
		Registry: reg, Unrestricted: true,
		LeaseCeiling: domain.ChainLeaseCeilings(domain.NewComposedLeases(), steps),
	}, domain.ToolExecutor{Handler: okTool{}, Overlay: domain.NewRunGrantOverlay()})
	skills := domain.NewInMemorySkillRegistry()
	skills.Register(domain.Skill{Name: "study-design", Description: "Designs studies.", Instructions: "BODY",
		ToolGrants: []string{"design_study", "write_formulation"}})
	s.SkillRegistry = skills
	steps.BindStepTools("step-lease", []string{"fill_contract"})

	load := func(session string) *pb.SkillDescriptor {
		t.Helper()
		md := metadata.Pairs("x-agent-id", "study-designer", "x-session-token", session,
			"x-skill-names", "study-design", "x-skill-full", "true")
		resp, err := s.ListSkills(skillAgentCtx("study-designer", md), &pb.ListSkillsRequest{})
		if err != nil || len(resp.GetSkills()) != 1 {
			t.Fatalf("load in %s: %v %v", session, resp.GetSkills(), err)
		}
		return resp.GetSkills()[0]
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	if d := load("step-lease"); d.GetAccess() != SkillAccessOutsideBound || d.GetInstructions() != "" || len(d.GetToolGrants()) != 0 {
		t.Fatalf("the step run's load: access %q body %q grants %v, want outside the bound with no body and no grants",
			d.GetAccess(), d.GetInstructions(), d.GetToolGrants())
	}
	if strings.Contains(buf.String(), `"level":"WARN"`) {
		t.Fatalf("a skill outside the step's bound is not a fault, so no warning:\n%s", buf.String())
	}
	if d := load("design-session"); len(d.GetToolGrants()) != 2 {
		t.Fatalf("the design session's load: grants %v, want design_study and write_formulation", d.GetToolGrants())
	}
	out := s.ToolExecutor.Execute(context.Background(), domain.ToolCallRequest{AgentID: "study-designer",
		ToolName: "write_formulation", SessionTokenID: "design-session", ArgsJSON: []byte(`{}`)})
	if out.Denied || out.Error != "" {
		t.Fatalf("the design session's write_formulation: %+v", out)
	}
	out = s.ToolExecutor.Execute(context.Background(), domain.ToolCallRequest{AgentID: "study-designer",
		ToolName: "write_formulation", SessionTokenID: "step-lease", ArgsJSON: []byte(`{}`)})
	if !out.Denied {
		t.Fatal("the step run called a tool outside its block's tools")
	}
}
