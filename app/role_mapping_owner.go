package app

import (
	"fmt"
	"strings"

	"github.com/cambrian-sh/core/internal/config"
)

// DeclareRoleMappingOwner says that this plugin is the one place identity-provider
// groups and roles map to Cambrian roles (ADR-0142 D15, amendment 2026-11-25).
// The kernel then refuses identity.oidc.role_map at boot: two role sources would
// disagree about who is an operator, and only the plugin's carries the
// privileged-role guard. Plain OSS core declares nothing and keeps the static
// role map. Tier-1 replace-one: two owners would be two role sources again.
func (r *Registry) DeclareRoleMappingOwner(owner string) error {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return fmt.Errorf("role-mapping owner: a plugin must name itself")
	}
	if r.roleMappingOwner != "" && r.roleMappingOwner != owner {
		return fmt.Errorf("role mapping already owned by plugin %q; %q cannot also own it", r.roleMappingOwner, owner)
	}
	r.roleMappingOwner = owner
	return nil
}

// refuseStaticRoleMap fails the boot when a plugin owns role mapping and the
// operator also configured core's static identity.oidc.role_map (ADR-0142 D15).
// bootstrapKernel runs it right after the plugins register, before anything is
// opened, so the static map never grants a role, not even for one request.
func refuseStaticRoleMap(o config.OIDCIdentityConfig, owner string) error {
	if owner == "" || len(o.RoleMap) == 0 {
		return nil
	}
	return fmt.Errorf("ADR-0142 D15: identity.oidc.role_map is refused because plugin %q maps identity-provider "+
		"groups and roles to Cambrian roles; move these %d entries into its mapping rules and remove identity.oidc.role_map",
		owner, len(o.RoleMap))
}
