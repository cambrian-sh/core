package app

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// ADR-0142 D15 end to end: a really bootstrapped kernel with a plugin that owns
// role mapping refuses to start while identity.oidc.role_map is set, and starts
// once the map is gone.
func TestPg_BootRefusesStaticRoleMapWhenAPluginOwnsRoleMapping(t *testing.T) {
	cfg := retrievalScratchConfig(t)
	cfg.Identity.OIDC.Issuer = "https://idp.example/realms/cambrian"
	cfg.Identity.OIDC.ClientID = "console"
	cfg.Identity.OIDC.RoleMap = map[string][]string{"cambrian-admins": {"operator"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	opts := Options{Plugins: []Plugin{&roleOwnerPlugin{name: "org-directory"}}}
	k, err := bootstrapKernel(ctx, cfg, lis, opts, nil)
	if err == nil {
		shutdownWithin(t, k, 30*time.Second)
		t.Fatal("boot succeeded with identity.oidc.role_map and a role-mapping plugin")
	}
	if !strings.Contains(err.Error(), "identity.oidc.role_map") || !strings.Contains(err.Error(), "org-directory") {
		t.Fatalf("refusal must name the key and the owner: %v", err)
	}

	// The same deployment without the static map boots.
	cfg.Identity.OIDC.RoleMap = nil
	lis2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis2.Close()
	k, err = bootstrapKernel(ctx, cfg, lis2, opts, nil)
	if err != nil {
		t.Fatalf("boot without role_map: %v", err)
	}
	shutdownWithin(t, k, 30*time.Second)
}
