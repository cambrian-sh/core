package app

import (
	"fmt"
	"strings"

	"github.com/cambrian-sh/core/domain"
)

// ApprovalRoleHoldersSource returns the organisation's role holders, or nil
// while they are not ready (the plugin's directory is built after the hub).
type ApprovalRoleHoldersSource func() domain.ApprovalRoleHolders

// SetApprovalRoleHolders declares that a plugin is the source of role:<name>
// approval rules (ADR-0142 D18, ENG-2914). The composition root injects it into
// the hub at construction (AGENTS.md §2.3), read at call time: until src
// returns a value, a role rule admits nobody (fail closed). Without a plugin
// the hub gets domain.StoredApprovalRoles, the explicit OSS default. Tier-1
// replace-one: two role sources would disagree about who holds a role.
func (r *Registry) SetApprovalRoleHolders(owner string, src ApprovalRoleHoldersSource) error {
	if src == nil || strings.TrimSpace(owner) == "" {
		return fmt.Errorf("approval role holders: a plugin name and a source are required")
	}
	if r.roleHolders != nil {
		return fmt.Errorf("approval role holders already provided by plugin %q; %q cannot also provide them", r.roleHoldersOwner, owner)
	}
	r.roleHolders, r.roleHoldersOwner = src, owner
	return nil
}

// approvalRoleSource is the hub's role source for the composed options: the
// plugin's source behind a fail-closed indirection, else the OSS default.
func approvalRoleSource(src ApprovalRoleHoldersSource) domain.ApprovalRoleHolders {
	if src == nil {
		return domain.StoredApprovalRoles{}
	}
	return domain.ApprovalRoleHoldersFunc(src)
}
