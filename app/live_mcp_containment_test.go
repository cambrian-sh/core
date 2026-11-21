//go:build livemcp

package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/mcp"
	"github.com/cambrian-sh/core/internal/integrations"
	"github.com/cambrian-sh/core/internal/sandbox/egressproxy"
)

// LIVE check (T-20261106-live-verification-catalog-stdio-servers-under, ENG-720):
// installs real catalog stdio servers through the real integration manager —
// the kernel's install path: catalog entry → store entry → Connector.AddServer
// → sandbox.Start under the trust tier the default sandbox policy resolves —
// and reports, per server, whether it connected, how many tools it advertised
// and the effective containment. It downloads packages (npx/uvx) and starts
// processes, so it never runs in CI: build tag `livemcp` AND
// CAMBRIAN_LIVE_MCP=1. No LLM, no database.
//
//	CAMBRIAN_LIVE_MCP=1 go test -tags livemcp -run TestLive_CatalogStdioServersUnderContainment -v ./app/
//
// CAMBRIAN_LIVE_MCP_IDS (comma-separated) overrides the server list.
func TestLive_CatalogStdioServersUnderContainment(t *testing.T) {
	if os.Getenv("CAMBRIAN_LIVE_MCP") != "1" {
		t.Skip("live check: set CAMBRIAN_LIVE_MCP=1")
	}
	// ${CAMBRIAN_KERNEL_DIR} resolves from the kernel bundle root.
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	ids := []string{"sequential-thinking", "calculator", "time", "terminal"}
	if v := os.Getenv("CAMBRIAN_LIVE_MCP_IDS"); v != "" {
		ids = filepath.SplitList(v)
	}

	r := newIntegrationRig(t, newAuthServer(t).url)
	cat, err := integrations.Load("")
	if err != nil {
		t.Fatal(err)
	}
	// The kernel's default sandbox policy over the built-in catalog
	// (mcp.sandbox unset): what a fresh install gets. CAMBRIAN_LIVE_MCP_RUNNER
	// (e.g. docker) runs every tier on that runner instead.
	sb := config.MCPSandboxConfig{}
	if runner := os.Getenv("CAMBRIAN_LIVE_MCP_RUNNER"); runner != "" {
		sb.Tiers = map[string]config.MCPSandboxTierConfig{}
		for _, tier := range []string{"first-party", "vetted", "third-party"} {
			sb.Tiers[tier] = config.MCPSandboxTierConfig{Runner: runner}
		}
	}
	// ENG-688: the kernel's egress proxy, as the composition root builds it,
	// so a community server's declared hosts are enforced where the runner can.
	egress := egressproxy.New(egressproxy.Options{})
	if err := egress.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer egress.Stop()
	r.m.runtime.sandbox = sandboxPolicyFromConfig(sb, cat, egress)

	ctx := context.Background()
	for _, id := range ids {
		start := time.Now()
		out, _, err := r.m.Install(ctx, &pb.InstallIntegrationOpRequest{CatalogId: id, Enabled: true})
		if err != nil || out.Effect == "rejected" {
			t.Logf("LIVE %-20s install refused: %+v %v", id, out, err)
			continue
		}
		var h mcp.ServerHealth
		deadline := time.Now().Add(4 * time.Minute)
		for time.Now().Before(deadline) {
			h, _ = r.m.connector.Health(id)
			if h.State == mcp.HealthReady || h.State == mcp.HealthError {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		op := r.find(id)
		summary := op.GetContainment().GetSummary()
		t.Logf("LIVE %-20s state=%s tools=%d after=%s\n      containment: %s\n      last_error: %s",
			id, h.State, h.ToolCount, time.Since(start).Round(time.Second), summary, h.LastError)
		r.m.connector.StopServer(ctx, id, nil)
	}
}
