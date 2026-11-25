package app

import (
	"strings"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

// ADR-0142 D15 (amendment 2026-11-25): a plugin that owns role mapping makes
// the kernel refuse core's static identity.oidc.role_map; plain OSS keeps it.

type roleOwnerPlugin struct{ name string }

func (p *roleOwnerPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: p.name, DisplayName: p.name, Version: "test"}
}

func (p *roleOwnerPlugin) Register(r *Registry) error { return r.DeclareRoleMappingOwner(p.name) }

func TestRoleMappingOwner_RefusesStaticRoleMap(t *testing.T) {
	withMap := config.OIDCIdentityConfig{Issuer: "https://idp.example/realms/c", ClientID: "console",
		RoleMap: map[string][]string{"cambrian-admins": {"operator"}}}

	// Plain OSS: no plugin owns role mapping, the static map stays allowed.
	oss, err := applyPlugins(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if oss.opts.RoleMappingOwner != "" {
		t.Fatalf("OSS owner = %q, want none", oss.opts.RoleMappingOwner)
	}
	if err := refuseStaticRoleMap(withMap, oss.opts.RoleMappingOwner); err != nil {
		t.Fatalf("OSS must keep identity.oidc.role_map: %v", err)
	}

	// A plugin declares itself the owner through the registry: the boot check refuses the map.
	composed, err := applyPlugins(Options{Plugins: []Plugin{&roleOwnerPlugin{name: "org-directory"}}})
	if err != nil {
		t.Fatal(err)
	}
	if composed.opts.RoleMappingOwner != "org-directory" {
		t.Fatalf("owner = %q, want org-directory", composed.opts.RoleMappingOwner)
	}
	err = refuseStaticRoleMap(withMap, composed.opts.RoleMappingOwner)
	if err == nil || !strings.Contains(err.Error(), "identity.oidc.role_map") || !strings.Contains(err.Error(), "org-directory") {
		t.Fatalf("want a refusal naming the key and the owner, got %v", err)
	}
	// An empty map is fine with an owner.
	if err := refuseStaticRoleMap(config.OIDCIdentityConfig{Issuer: "https://idp.example/realms/c"}, "org-directory"); err != nil {
		t.Fatalf("no role_map must boot: %v", err)
	}

	// Two different owners would be two role sources.
	if _, err := applyPlugins(Options{Plugins: []Plugin{&roleOwnerPlugin{name: "a"}, &roleOwnerPlugin{name: "b"}}}); err == nil {
		t.Fatal("two role-mapping owners must be refused")
	}
	if err := (&Registry{}).DeclareRoleMappingOwner(" "); err == nil {
		t.Fatal("an unnamed owner must be refused")
	}
}
