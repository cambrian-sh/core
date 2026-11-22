package domain

import (
	"sort"
	"sync"
)

// StepToolScope holds one agent step to its own tools (ADR-0167 D2 agent_form,
// test I1; owner decision 2026-11-22, ENG-2498, option a). A plugin that runs
// an agent for one step mints the step's lease (KernelServices.
// AcquireAgentLLMToken), binds the step's tools to it here, hands the lease to
// the agent on a fresh instance (WithDedicatedInstance) and forgets it when
// the step ends. The kernel's tool executor then refuses, and logs, every call
// on that lease to a tool outside the list: the bound is the kernel's, not the
// prompt's.
//
// It is one more source of the per-lease tool ceiling (LeaseToolCeiling),
// beside the composed leases and the subtask registry, so the enforcement
// point is the one those use: grantFor, ConferSkillGrants,
// AvailableToolsNamedFor and the ListTools menu. The ADR-0157 instance token
// stays identity-only; rejected: a tool list on that token (a larger change on
// the agent auth path) and a menu-only bound in the plugin (not enforced).
type StepToolScope interface {
	// BindStepTools bounds lease to tools, replacing an earlier binding. An
	// empty lease is ignored; an empty tool list binds the lease to no tool.
	BindStepTools(lease LeaseID, tools []string)
	// ForgetStepTools drops the lease's binding.
	ForgetStepTools(lease LeaseID)
}

// StepToolLeases is the kernel's StepToolScope: a LeaseToolCeiling keyed by
// step lease. Safe for concurrent use; a nil *StepToolLeases binds nothing.
type StepToolLeases struct {
	mu      sync.RWMutex
	byLease map[LeaseID]map[string]bool
}

// NewStepToolLeases builds an empty registry.
func NewStepToolLeases() *StepToolLeases {
	return &StepToolLeases{byLease: map[LeaseID]map[string]bool{}}
}

var (
	_ LeaseToolCeiling = (*StepToolLeases)(nil)
	_ StepToolScope    = (*StepToolLeases)(nil)
)

// BindStepTools implements StepToolScope.
func (s *StepToolLeases) BindStepTools(lease LeaseID, tools []string) {
	if s == nil || lease == "" {
		return
	}
	set := make(map[string]bool, len(tools))
	for _, t := range tools {
		if t != "" {
			set[t] = true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byLease[lease] = set
}

// ForgetStepTools implements StepToolScope.
func (s *StepToolLeases) ForgetStepTools(lease LeaseID) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byLease, lease)
}

// StepTools returns the tools bound to lease, sorted, and whether it is bound.
func (s *StepToolLeases) StepTools(lease LeaseID) ([]string, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	set, ok := s.byLease[lease]
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out, true
}

// AllowsLease implements LeaseToolCeiling: a bound step lease may use only its
// tools; any other lease is not bound here.
func (s *StepToolLeases) AllowsLease(lease, tool string) (inside, bound bool) {
	if s == nil || lease == "" {
		return false, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	set, ok := s.byLease[LeaseID(lease)]
	if !ok {
		return false, false
	}
	return set[tool], true
}
