package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/storage"
)

// ENGINE-REQ-25: an agent whose manifest the kernel cannot read shall not be
// registered, and the reason shall be reported.
//
// Given a Python agent whose AGENT_MANIFEST is computed at run time
// When the kernel discovers its agents
// Then the agent is not registered and is reported as refused
//
// Scenario: ENGINE-REQ-25 Unreadable manifest is reported
func TestAcceptance_EngineReq25_ComputedManifestIsNotRegistered(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := storage.NewBBoltAdapterNoScan(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	reg := kernel.NewAgentRepoDecorator(store)
	const id = "computed_agent"
	src := "import json\n\nAGENT_DESCRIPTION = \"probe\"\n\nAGENT_MANIFEST = json.dumps({\"version\": \"1.0.0\", \"trust_tier\": \"third-party\"})\n"
	if err := os.WriteFile(filepath.Join(dir, id+".py"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	fs := newBuiltinFilesystemAgentSource(dir)
	for _, da := range registerAgentSources(ctx, reg, []AgentSource{fs}) {
		if da.Definition.ID == id {
			t.Fatalf("an agent whose manifest is computed at run time was registered: trust tier %q", da.Definition.TrustTier)
		}
	}
	if ids := fs.RefusedAgentIDs(); len(ids) != 1 || ids[0] != id {
		t.Fatalf("RefusedAgentIDs = %v, want [%s]", ids, id)
	}
}
