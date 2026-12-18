package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/internal/substrate/operator"
)

// ENGINE-REQ-56: The engine shall never return a stored credential to an
// agent or to Studio.
//
// Given a stored API key for an integration
// When Studio reads the integration
// Then the response shows that a key exists but not the key
//
// Real path: the kernel's integration manager, which the operator plane's
// ListIntegrations RPC answers from, over the secret store and a live HTTP
// MCP server that requires the key.
//
// Scenario: ENGINE-REQ-56 Secret is write-only
func TestAcceptance_StoredIntegrationKeyIsNeverReadBack(t *testing.T) {
	srv := newAuthServer(t)
	r := newIntegrationRig(t, srv.url)
	ctx := context.Background()
	// A test value built at run time, so no literal looks like a real key.
	key := strings.Join([]string{"fixture", "req56", "value"}, "-")
	out, _, err := r.m.Install(ctx, &pb.InstallIntegrationOpRequest{
		CatalogId: "acme", Enabled: true, Secrets: map[string]string{"ACME_TOKEN": key},
	})
	if err != nil || out.Effect != operator.EffectLive {
		t.Fatalf("install: %+v %v", out, err)
	}
	waitUntil(t, "acme uses the key", func() bool { return srv.lastAuth() == "Bearer "+key })

	acme := r.find("acme")
	if acme == nil || len(acme.GetSecrets()) != 1 {
		t.Fatalf("Studio's read does not list the key's slot: %+v", acme)
	}
	if s := acme.GetSecrets()[0]; s.GetName() != "ACME_TOKEN" || !s.GetSet() {
		t.Fatalf("Studio's read does not show that the key exists: %+v", s)
	}
	all, err := json.Marshal(r.m.Integrations(ctx))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(all), key) {
		t.Fatal("Studio's read returned the key itself")
	}
}
