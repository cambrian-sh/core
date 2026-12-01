package network

import (
	"context"
	"log/slog"
	"strconv"
	"strings"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/skill/access"
)

// skillQueryFromMetadata reads the ADR-0046 relevance query (x-skill-query).
func skillQueryFromMetadata(ctx context.Context) string { return mdValue(ctx, "x-skill-query") }

// skillKFromMetadata reads the ADR-0046 menu size (x-skill-k); default 3.
func skillKFromMetadata(ctx context.Context) int {
	if v := mdValue(ctx, "x-skill-k"); v != "" {
		if k, err := strconv.Atoi(v); err == nil && k > 0 {
			return k
		}
	}
	return 3
}

// skillFullFromMetadata reads the ADR-0046 Tier-2 flag (x-skill-full). "true" ⇒
// serve full instructions + tool grants (the use_skill path); else Tier-1.
func skillFullFromMetadata(ctx context.Context) bool { return mdValue(ctx, "x-skill-full") == "true" }

// skillNamesFromMetadata reads the ADR-0046 target skill names (x-skill-names,
// comma-separated) — the use_skill Tier-2 fetch.
func skillNamesFromMetadata(ctx context.Context) []string {
	v := mdValue(ctx, "x-skill-names")
	if v == "" {
		return nil
	}
	var names []string
	for _, n := range strings.Split(v, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// SkillAccess is per-agent skill access (decisions/skill-access-grants.md) as the
// agent plane uses it. *access.Service satisfies it. nil = no agent is bounded
// (every agent keeps scope-gated access, the pre-grant behaviour).
type SkillAccess interface {
	Effective(ctx context.Context, agentID string) (set map[string]string, bound bool)
	Request(ctx context.Context, in access.RequestInput) access.Outcome
}

// skillLoadLeaseHeader is where an SDK puts the run's lease on a use_skill load
// (ADR-0046 D6: the run key the conferred grants are activated under). SDKs up to
// 0.1.6 send the lease ONLY there, never as x-lease-id.
const skillLoadLeaseHeader = "x-session-token"

// withSkillLoadLease makes a skill load's x-session-token the presented lease
// when the call carries no x-lease-id, so identity resolution (withCallerSession)
// sees the lease an older SDK sent. It is resolved by the same code and under the
// same ADR-0139 D8 ownership rule as a header lease (withPresentedLease): a value
// that is not a live lease bound to the caller resolves to nothing.
func withSkillLoadLease(ctx context.Context) context.Context {
	if mdValue(ctx, leaseHeader) != "" {
		return ctx
	}
	return withPresentedLease(ctx, domain.LeaseID(mdValue(ctx, skillLoadLeaseHeader)))
}

// skillRationaleFromMetadata reads the optional use_skill request rationale
// (x-skill-rationale), shown to the operator who decides the request.
func skillRationaleFromMetadata(ctx context.Context) string { return mdValue(ctx, "x-skill-rationale") }

// servedSkill is one skill ListSkills answers with: the skill, its access for the
// caller ("" = unbounded agent), and whether its Tier-2 body may be disclosed.
type servedSkill struct {
	sk     domain.Skill
	access string
	detail string
	body   bool
}

// skillInSet reports whether an access value is inside the effective set ("" =
// the agent is unbounded, so everything visible is).
func skillInSet(a string) bool {
	return a == "" || a == domain.SkillAccessProfile || a == domain.SkillAccessGranted
}

// ListSkills returns the system skills the calling agent (x-agent-id) may load
// (ADR-0046 D2/D4). The principal's effective scope gates visibility (D9):
//   - names present  → Tier-2 fetch for those named, scope-gated (use_skill)
//   - query present  → relevance-ranked Tier-1 menu within scope (push / find_skills)
//   - neither        → all scope-permitted skills, Tier-1 (full menu)
//
// Per-agent skill access (decisions/skill-access-grants.md) bounds a PROFILE
// agent further: its effective set is its profile's skills plus its grants, and
// a skill body is never served outside it (fail closed). The full menu lists only
// the set; find_skills may still DISCOVER other visible skills (Tier-1, marked
// "requestable"); a use_skill on one opens a skill_access request on the operator
// approval hub and waits (execution.skills.access_request_timeout_seconds): an
// approval becomes a durable grant and the body is served in this same call; no
// decision answers "pending", a denial "denied" — both without a body.
//
// Fail-closed: a missing registry, or an unknown principal with no resolvable
// scope, yields an empty menu. Agent-local skills are NOT served here.
func (s *Server) ListSkills(ctx context.Context, _ *pb.ListSkillsRequest) (*pb.ListSkillsResponse, error) {
	if s.SkillRegistry == nil {
		return &pb.ListSkillsResponse{}, nil
	}
	agentID := agentIDFromMetadata(ctx)

	// Resolve the agent's read predicate. A nil predicate means the decision point
	// could not resolve the principal → empty menu (fail-closed in the plugin;
	// never reached in OSS, where every principal resolves).
	// The caller's identity, resolved from the lease it presented exactly as on
	// QueryMemory/ExecuteTool (withCallerSession): the task session, the
	// conversation owner, the resolved-lease marker and the turn's surface
	// (ADR-0085 D7, so a skill menu answers to a surface-linked policy as recall
	// and tool calls do). Re-stamping only the surface left a menu call with no
	// session, owner or marker on ctx, so a credential-authenticated agent's menu
	// was refused no_lease (ENG-518) on every turn although it held a live lease
	// (T-20261118-chat-agent-and-composed-worker-memory-reads-are).
	ctx = s.withCallerSession(withSkillLoadLease(ctx))
	eff, _ := s.authorizer().ReadFilter(ctx, domain.AgentPrincipal(agentID),
		domain.SurfaceFromContextOr(ctx, domain.SurfaceRef{Kind: domain.SurfaceAgent}))
	if eff == nil {
		return &pb.ListSkillsResponse{}, nil
	}

	// The caller's effective skill set; bound=false (no profile, or no access
	// service) leaves the agent unbounded.
	var set map[string]string
	bound := false
	if s.SkillAccess != nil {
		set, bound = s.SkillAccess.Effective(ctx, agentID)
	}
	// ADR-0145 D12: a composed worker's skill index is its composition. A skill
	// outside it reads as denied, is never served and never opens an access
	// request: the model may narrow what the kernel composed, never widen it.
	compIn, composedBound := s.composedSkillAccess(ctx, agentID)
	// ENG-3281 (decision: skills offered under a bound must grant something
	// usable there; extends the owner's 22 Nov step-bound decision): a run
	// bound to a tool set (an agent_form step's lease, a subtask's) is offered
	// only the skills that grant at least one tool inside the bound. A skill
	// granting nothing usable there is neither listed nor served, so a form
	// step's agent never spends a round loading it. A composed worker's
	// composition names its skills itself (ADR-0145 D12), so the composition,
	// not this rule, decides there.
	outOfBound := s.skillsOutsideBound(ctx)
	if composedBound {
		outOfBound = func(string) bool { return false }
	}
	accessOf := func(name string) string {
		if outOfBound(name) {
			return SkillAccessOutsideBound
		}
		if composedBound {
			if compIn(name) {
				return domain.SkillAccessProfile
			}
			return SkillAccessComposedOut
		}
		if !bound {
			return ""
		}
		if a, ok := set[name]; ok {
			return a
		}
		return domain.SkillAccessRequestable
	}

	full := skillFullFromMetadata(ctx)
	var skills []servedSkill
	switch {
	case len(skillNamesFromMetadata(ctx)) > 0:
		// use_skill Tier-2 fetch: only the named skills the agent's scope permits.
		// ADR-0046 D6: on the full=true load, a system skill confers its bundled
		// grants run-scoped (keyed by the session token) — the operator-authorized
		// widening. Dangerous tools still require approval at execute time.
		session := mdValue(ctx, "x-session-token")
		for _, n := range skillNamesFromMetadata(ctx) {
			sk, ok := s.SkillRegistry.Get(n)
			if !ok || !domain.SkillVisible(eff, sk) {
				continue
			}
			acc, detail := accessOf(n), ""
			switch {
			case outOfBound(n):
				detail = "grants no tool this run's bound allows"
			case composedBound && !skillInSet(acc):
				detail = "outside the skills the kernel composed for this step"
			}
			if !skillInSet(acc) && full && !composedBound && !outOfBound(n) {
				// Outside the effective set: ask the operator. Only a Tier-2 load
				// asks; a Tier-1 lookup just reports the skill as requestable.
				// The request may block on the operator for its window: admitted
				// like a tool call, so the wait counts as the chat turn waiting on
				// a person and the turn's end withdraws it (admitTurnWork, ENG-2119).
				if actx, release, ok := s.admitTurnWork(ctx, domain.LeaseID(mdValue(ctx, leaseHeader))); !ok {
					acc, detail = domain.SkillAccessDenied, ErrTurnEnded.Error()
				} else {
					out := s.SkillAccess.Request(actx, access.RequestInput{
						AgentID: agentID, Skill: n, RunID: s.skillRunID(ctx), Rationale: skillRationaleFromMetadata(ctx),
					})
					release()
					acc, detail = out.Access, out.Detail
				}
			}
			if !skillInSet(acc) {
				skills = append(skills, servedSkill{sk: sk, access: acc, detail: detail})
				continue
			}
			// ADR-0085 D4: the skill's grants are INTERSECTED with what policy
			// permits this principal, never unioned. The skill still loads; the
			// tools it may not confer are clipped and reported, so the agent is
			// told what it actually has rather than what the skill wished for.
			if full && session != "" && s.ToolExecutor != nil {
				granted, clipped := s.ToolExecutor.ConferSkillGrants(ctx, session, agentID, sk.ToolGrants)
				sk.ToolGrants = granted
				logSkillGrantClips(ctx, sk.Name, agentID, clipped)
			}
			// ADR-0139 D13: a full load IS a use (the curator's input).
			if full {
				s.recordSkillUse(ctx, sk.Name)
			}
			skills = append(skills, servedSkill{sk: sk, access: acc, detail: detail, body: full})
		}
	case skillQueryFromMetadata(ctx) != "" && s.SkillRetriever != nil:
		// push / find_skills: relevance-ranked within scope (store enforces scope).
		// Discovery is Tier-1, so a bounded agent may see requestable skills here.
		ranked, err := s.SkillRetriever.Rank(ctx, skillQueryFromMetadata(ctx), eff, skillKFromMetadata(ctx))
		if err == nil {
			for _, n := range ranked {
				if sk, ok := s.SkillRegistry.Get(n); ok {
					acc := accessOf(n)
					if (composedBound || outOfBound(n)) && !skillInSet(acc) {
						continue // discovery does not reach past a composition or a run's bound
					}
					skills = append(skills, servedSkill{sk: sk, access: acc, body: full && skillInSet(acc)})
				}
			}
		}
	default:
		// full menu: every scope-permitted system skill — for a bounded agent, only
		// its effective set.
		for _, sk := range s.SkillRegistry.All() {
			if !domain.SkillVisible(eff, sk) {
				continue
			}
			acc := accessOf(sk.Name)
			if !skillInSet(acc) {
				continue
			}
			skills = append(skills, servedSkill{sk: sk, access: acc, body: full})
		}
	}

	out := make([]*pb.SkillDescriptor, 0, len(skills))
	for _, sv := range skills {
		desc, instr, grants := domain.SkillDisclosure(sv.sk, sv.body)
		out = append(out, &pb.SkillDescriptor{
			Name:         sv.sk.Name,
			Description:  desc,
			Instructions: instr,
			ToolGrants:   grants,
			Access:       sv.access,
			AccessDetail: sv.detail,
		})
	}
	return &pb.ListSkillsResponse{Skills: out}, nil
}

// logSkillGrantClips reports the tools a skill could not confer (ADR-0085 D4).
// A clip by policy or by the principal's restricted ceiling is a warning, one
// per tool. Tools left out because the run is bound to a step's or subtask's
// tools are expected, not a fault (ENG-3250: an agent_form step's fresh
// instance loads the agent's skill, whose grants lie outside the block's
// tools), so they are one info line naming them all.
func logSkillGrantClips(ctx context.Context, skill, agentID string, clipped []domain.AccessDecision) {
	var bound []string
	for _, c := range clipped {
		if c.Detail == domain.SkillGrantOutsideRunBound {
			bound = append(bound, c.Resource.ID)
			continue
		}
		slog.WarnContext(ctx, "ADR-0085 D4: skill grant clipped",
			slog.String("event", "skill_grant_clipped"),
			slog.String("skill", skill),
			slog.String("agent_id", agentID),
			slog.String("tool", c.Resource.ID),
			slog.String("detail", c.Detail))
	}
	if len(bound) > 0 {
		slog.InfoContext(ctx, "skill grants left out of a run bound to a step's or subtask's tools",
			slog.String("event", "skill_grant_outside_run_bound"),
			slog.String("skill", skill),
			slog.String("agent_id", agentID),
			slog.Any("tools", bound))
	}
}

// SkillAccessOutsideBound is the access value ListSkills reports for a skill
// that grants no tool inside the caller's lease bound (ENG-3281): not served,
// and not requestable.
const SkillAccessOutsideBound = domain.SkillAccessDenied

// skillsOutsideBound returns the test of a skill being outside the caller's
// lease bound: true when the caller presented a lease the executor bounds to a
// tool set and the skill grants no tool inside it. Without a bound lease it is
// never true.
func (s *Server) skillsOutsideBound(ctx context.Context) func(string) bool {
	lease := s.callerLease(ctx)
	if lease == "" || s.ToolExecutor == nil || !s.ToolExecutor.LeaseBound(lease) {
		return func(string) bool { return false }
	}
	return func(name string) bool {
		sk, ok := s.SkillRegistry.Get(name)
		if !ok {
			return true
		}
		for _, t := range sk.ToolGrants {
			if s.ToolExecutor.WithinLeaseCeiling(lease, t) {
				return false
			}
		}
		return true
	}
}
