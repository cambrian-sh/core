package network

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

// ENG-3281 (decision: skills offered under a bound must grant something usable
// there; extends the owner's 22 Nov step-bound decision). Through the REAL
// ListSkills, gateway lease and ToolExecutor with the kernel's step tool scope:
// an agent_form step's lease is bound to its block's tools, so a skill that
// grants none of them (study-design) is neither on its menu nor served, while
// the same agent's unbound design session still gets it, and a skill granting
// one of the step's tools stays offered under the bound.

type boundFixture struct {
	s     *Server
	lease domain.LeaseID
}

func newBoundFixture(t *testing.T) *boundFixture {
	t.Helper()
	s, gw := newLeaseServer(t)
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
	skills.Register(domain.Skill{Name: "study-design", Description: "Designs studies.", Instructions: "BODY-design",
		ToolGrants: []string{"design_study", "write_formulation"}})
	skills.Register(domain.Skill{Name: "contract-writing", Description: "Writes contracts.", Instructions: "BODY-contract",
		ToolGrants: []string{"fill_contract"}})
	s.SkillRegistry = skills

	lease, err := gw.Acquire(context.Background(), domain.StepAllocation{}, 4096, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	gw.BindLease(lease, domain.LeaseBinding{SessionID: "sess-1", RunID: "run-1", StepIndex: 0, AgentID: "study-designer"})
	steps.BindStepTools(lease, []string{"fill_contract"})
	return &boundFixture{s: s, lease: lease}
}

func (f *boundFixture) list(t *testing.T, kv ...string) map[string]*pb.SkillDescriptor {
	t.Helper()
	md := metadata.Pairs(append([]string{"x-agent-id", "study-designer"}, kv...)...)
	resp, err := f.s.ListSkills(skillAgentCtx("study-designer", md), &pb.ListSkillsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return names(resp.GetSkills())
}

func TestListSkills_ABoundLeaseIsOfferedOnlySkillsUsableInsideIt(t *testing.T) {
	f := newBoundFixture(t)

	// The form step's menu, as the SDK asks for it (the task's lease as x-lease-id).
	menu := f.list(t, leaseHeader, string(f.lease))
	if _, ok := menu["study-design"]; ok {
		t.Fatalf("the form step's menu offers study-design, which grants nothing inside its bound: %v", menu)
	}
	if _, ok := menu["contract-writing"]; !ok {
		t.Fatalf("a skill granting one of the step's tools must stay offered: %v", menu)
	}

	// A use_skill load of it under the bound: denied, no body, no grant.
	load := f.list(t, leaseHeader, string(f.lease), "x-session-token", string(f.lease),
		"x-skill-names", "study-design", "x-skill-full", "true")
	d := load["study-design"]
	if d == nil || d.GetAccess() != SkillAccessOutsideBound || d.GetInstructions() != "" || len(d.GetToolGrants()) != 0 {
		t.Fatalf("a load under the bound: %+v", d)
	}
	if d.GetAccessDetail() != "grants no tool this run's bound allows" {
		t.Errorf("detail %q", d.GetAccessDetail())
	}
	ok := f.list(t, leaseHeader, string(f.lease), "x-session-token", string(f.lease),
		"x-skill-names", "contract-writing", "x-skill-full", "true")
	if c := ok["contract-writing"]; c == nil || c.GetInstructions() != "BODY-contract" {
		t.Fatalf("the usable skill's load: %+v", c)
	}

	// The design session presents no bound lease: every skill, as before.
	all := f.list(t)
	if all["study-design"] == nil || all["contract-writing"] == nil {
		t.Fatalf("the unbound session's menu: %v", all)
	}
}

// LeaseBound is true only for a lease a ceiling bounds.
func TestToolExecutor_LeaseBound(t *testing.T) {
	f := newBoundFixture(t)
	if !f.s.ToolExecutor.LeaseBound(string(f.lease)) {
		t.Fatal("the step lease is bound")
	}
	if f.s.ToolExecutor.LeaseBound("design-session") || f.s.ToolExecutor.LeaseBound("") {
		t.Fatal("an unbound session is not")
	}
}
