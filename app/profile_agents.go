package app

import (
	"context"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/cambrian-sh/core/domain"
	skilldiscovery "github.com/cambrian-sh/core/internal/skill/discovery"
	"github.com/cambrian-sh/core/internal/storage"
)

// Agent stack v2, part B (T-20261105-agent-stack-v2-worker-agent-runtime-plus;
// owner directive decisions/agent-stack-v2-mcp-tools-and-profiles.md D3; the
// contract is agents/profiles/README.md "Part B").
//
// Discovery registers one agent per declarative profile (storage/
// profile_discovery.go). This file binds what a profile declares to the kernel:
//
//   - tools: the allowlist is EXPANDED against the tool registry into the agent's
//     ToolGrants, and re-expanded whenever an MCP server's tools change (the MCP
//     tool sink calls profileGrantSync.Sync), because MCP tools register after
//     boot. The same globs are the agent's hard tool CEILING
//     (domain.ProfileToolCeiling), which holds under tools_unrestricted too;
//   - model: the LLM gateway puts the preferred generator first on the agent's
//     lease chain (profileModelPreference);
//   - trust_tier: stored on the definition and read at launch (ADR-0139 D8,
//     execution.agents.sandbox; agentmgr containment.go).

// profileAgent is one registered profile agent, as the composition root binds it.
type profileAgent struct {
	ID        string
	Allow     domain.ToolAllowlist
	Model     string
	TrustTier string
	// Skills is the profile's `skills` list: with the agent's grants, its
	// effective skill set (decisions/skill-access-grants.md, app/skill_access_wiring.go).
	Skills []string
}

// profileSkillIndex is the skill index profiles are validated against: the
// skills this kernel serves (name → the tools each grants), read from its skill
// folders in order — its own skills/ first, then the plugins' (ADR-0075 A3). A
// missing or unreadable folder leaves its skills out, which makes every profile
// that lists one invalid — loudly, at boot — rather than registering agents
// whose skills the kernel cannot serve.
func profileSkillIndex(dirs ...string) map[string][]string {
	skills, err := skilldiscovery.DiscoverDirs(dirs)
	if err != nil {
		slog.Error("agent profiles: a skills directory is unreadable; profiles that list its skills will be refused",
			"dirs", dirs, "err", err)
	}
	out := make(map[string][]string, len(skills))
	for _, s := range skills {
		out[s.Name] = append([]string{}, s.ToolGrants...)
	}
	return out
}

// kernelSkillDirs is the kernel's whole skill set as folders: its own "skills"
// (relative to the working directory, as the skill registry always read it)
// and then each plugin's (Registry.AddSkillDir), in registration order
// (ADR-0075 A3). The skill registry, the ADR-0046 index and the profile skill
// check read this one list; every profile agent is told it as absolute
// `--skills-dir` arguments (absSkillDirs).
func kernelSkillDirs(plugin []string) []string {
	return append([]string{"skills"}, plugin...)
}

// absSkillDirs resolves the skill folders for an agent process, whose working
// directory is not the kernel's.
func absSkillDirs(dirs []string) []string {
	out := make([]string, len(dirs))
	for i, d := range dirs {
		out[i] = absOr(d)
	}
	return out
}

// collectProfileAgents picks the profile agents out of what registration
// registered, sorted by id.
func collectProfileAgents(registered []DiscoveredAgent) []profileAgent {
	var out []profileAgent
	for _, da := range registered {
		def := da.Definition
		if def.Profile == "" {
			continue
		}
		pa := profileAgent{ID: def.ID, Model: def.ModelPreference, TrustTier: def.TrustTier}
		if da.Manifest != nil {
			pa.Allow = append(domain.ToolAllowlist(nil), da.Manifest.ToolAllowlist...)
			pa.Skills = append([]string{}, da.Manifest.Skills...)
		}
		out = append(out, pa)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > 0 {
		tiers := make([]string, 0, len(out))
		for _, p := range out {
			tiers = append(tiers, p.ID+"="+p.TrustTier)
		}
		// Say at boot what each declared tier means at launch. With the agent
		// sandbox on (the default, ADR-0157 S7) a third-party profile runs kernel-only
		// and low-privilege — its steps on the third-party composed runtime
		// (ENG-2083) — where this host can contain it, and is refused where it
		// cannot unless on_unavailable is degrade; with the sandbox off it is
		// refused unless degrade (ADR-0139 D8 stage 1; agentmgr containment.go).
		slog.Info("agent profiles: trust_tier decides launch containment (execution.agents.sandbox on, the default — first-party/system: D1 confinement, normal network; "+
			"third-party: kernel-only network + low privilege + the third-party memory cap, its composed steps on the third-party runtime; "+
			"refused where this host cannot contain it unless execution.agents.sandbox.third_party.on_unavailable=degrade)",
			"profiles", strings.Join(tiers, ","))
	}
	return out
}

// reconcileProfileAgents prunes records that run the profile runtime but were not
// registered this boot: a profile deleted, renamed or now invalid, and the
// pre-part-B registration of worker_agent.py itself. The exec-path reconcile
// cannot catch them — their exec path, the runtime, still exists — so without
// this an invalid profile's last good registration would keep being routed to,
// and a runtime refusing it at boot would never answer.
func reconcileProfileAgents(ctx context.Context, reg registryReconciler, registered []DiscoveredAgent) {
	keep := make(map[string]bool, len(registered))
	for _, da := range registered {
		keep[da.Definition.ID] = true
	}
	agents, err := reg.GetAllAgents(ctx)
	if err != nil {
		slog.Warn("reconcileProfileAgents: list agents failed; skipping prune", "err", err)
		return
	}
	for _, a := range agents {
		if keep[a.ID] || !isProfileRuntime(a) {
			continue
		}
		if err := reg.DeleteAgent(ctx, a.ID); err != nil {
			slog.Warn("reconcileProfileAgents: prune failed", "id", a.ID, "err", err)
			continue
		}
		slog.Info("reconcileProfileAgents: pruned a profile-runtime agent no longer discovered "+
			"(profile removed or invalid, or the bare worker_agent.py registration)", "id", a.ID)
	}
}

func isProfileRuntime(a domain.AgentDefinition) bool {
	return a.Profile != "" || filepath.Base(filepath.FromSlash(a.ExecPath)) == storage.ProfileRuntimeFile
}

// profileGrantSync keeps profile agents' ToolGrants equal to their allowlists'
// expansion over the live tool registry.
//
// It writes the in-memory profile layer of the kernel's domain.LayeredGrantsStore
// (never persisted: re-derived on every boot); an operator's own grant
// (SetToolGrant) lives in the durable operator layer (ENG-1116) and is merged
// over it, so a re-sync never touches it. Entries in this layer that the sync did
// not derive are still preserved. The profile ceiling bounds every grant: a
// profile is widened by editing the profile, not by a grant.
type profileGrantSync struct {
	grants *domain.InMemoryGrantsStore
	tools  func() []domain.SystemTool
	// kernelTools lists the tools the kernel serves in process (run_python,
	// run_subtasks, ...; ToolExecutor.KernelToolSpecs). They are not in the tool
	// registry and are offered by their own path (run_python to an agent whose
	// allowlist names it, ADR-0164 D4), so they grant nothing here; the boot
	// check only counts them as existing, so an allowlist naming one is not
	// reported as matching no tool (ENG-2670). nil = none.
	kernelTools func() []domain.SystemTool
	// freeQueryLiteral is the free-query guard (ENG-2232,
	// execution.tools.free_query.require_explicit_grant): a free-query tool is
	// granted only by an allowlist entry naming it, never by a glob.
	freeQueryLiteral bool

	mu     sync.Mutex
	agents []profileAgent
	// derived is, per agent, the tools the last sync granted from the allowlist —
	// so a re-sync can tell its own grants from an operator's.
	derived map[string]map[string]bool
}

func newProfileGrantSync(grants *domain.InMemoryGrantsStore, tools, kernelTools func() []domain.SystemTool, agents []profileAgent, freeQueryLiteral bool) *profileGrantSync {
	return &profileGrantSync{grants: grants, tools: tools, kernelTools: kernelTools, agents: agents, freeQueryLiteral: freeQueryLiteral, derived: map[string]map[string]bool{}}
}

// Sync re-expands every profile agent's allowlist. boot=true also warns about each
// glob that matches no registered tool and no kernel tool (the profile names a
// tool no connected server lists — a wrong server id, or a server that is down).
func (s *profileGrantSync) Sync(ctx context.Context, boot bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tools := s.tools()
	var known []domain.SystemTool // registry + kernel tools: the boot check's universe
	if boot {
		known = tools
		if s.kernelTools != nil {
			known = append(append([]domain.SystemTool(nil), tools...), s.kernelTools()...)
		}
	}
	for _, pa := range s.agents {
		names := pa.Allow.ExpandGrants(tools, s.freeQueryLiteral)
		want := make(map[string]bool, len(names))
		for _, n := range names {
			want[n] = true
		}
		current, _ := s.grants.GrantsFor(ctx, pa.ID)
		prev := s.derived[pa.ID]
		next := make([]domain.ToolGrant, 0, len(names)+len(current))
		have := map[string]bool{}
		for _, g := range current {
			switch {
			case want[g.Tool]:
				next = append(next, g) // keep its policy
				have[g.Tool] = true
			case prev[g.Tool]:
				// derived last time, no longer matched: drop
			default:
				next = append(next, g) // an operator's grant
			}
		}
		for _, n := range names {
			if !have[n] {
				next = append(next, domain.ToolGrant{Tool: n})
			}
		}
		s.grants.Set(pa.ID, next)
		s.derived[pa.ID] = want
		if boot {
			if unmatched := pa.Allow.Unmatched(known); len(unmatched) > 0 {
				slog.Warn("agent profile: tool allowlist entries match no registered tool "+
					"(wrong server id, or the server is not connected); they grant nothing until a tool matches",
					"profile", pa.ID, "unmatched", unmatched)
			}
		}
		slog.Info("agent profile: tool grants = allowlist expansion", "profile", pa.ID, "granted", len(names), "boot", boot)
	}
}

// profileToolCeiling builds the hard ceiling for every profile agent.
func profileToolCeiling(agents []profileAgent) *domain.ProfileToolCeiling {
	c := domain.NewProfileToolCeiling()
	for _, pa := range agents {
		c.Set(pa.ID, pa.Allow)
	}
	return c
}

// profileModelPreference resolves a profile agent's `model:` per call: a
// generator id as is, `role:<role>` through the live role table. "" means no
// preference (the lease chain is unchanged).
func profileModelPreference(agents []profileAgent, roles func() map[string]string) func(agentID string) string {
	pref := make(map[string]string, len(agents))
	for _, pa := range agents {
		if pa.Model != "" {
			pref[pa.ID] = pa.Model
		}
	}
	if len(pref) == 0 {
		return nil
	}
	return func(agentID string) string {
		m := pref[agentID]
		if role, ok := strings.CutPrefix(m, "role:"); ok {
			if roles == nil {
				return ""
			}
			return roles()[role]
		}
		return m
	}
}

// checkProfileModels warns at boot about a preference that resolves to nothing:
// a generator id that is not configured, or a role with no assignment. The agent
// still runs — on its step allocation and the default — exactly as a dangling
// role assignment falls back; the warning is so the fallback is not silent.
func checkProfileModels(agents []profileAgent, known func(generatorID string) bool, roles map[string]string) {
	for _, pa := range agents {
		if pa.Model == "" {
			continue
		}
		id := pa.Model
		if role, ok := strings.CutPrefix(pa.Model, "role:"); ok {
			id = roles[role]
			if id == "" {
				slog.Warn("agent profile: model preference names a role with no generator assigned; "+
					"the agent uses the default model", "profile", pa.ID, "model", pa.Model, "resolved", false)
				continue
			}
		}
		if known == nil || !known(id) {
			slog.Warn("agent profile: model preference is not a configured generator; "+
				"the agent uses the default model", "profile", pa.ID, "model", pa.Model, "generator", id, "resolved", false)
			continue
		}
		slog.Info("agent profile: model preference bound", "profile", pa.ID, "model", pa.Model, "generator", id, "resolved", true)
	}
}
