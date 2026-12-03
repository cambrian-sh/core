package network

import (
	"context"
	"testing"

	"google.golang.org/grpc"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

// The ListTools RPC surfaces an agent's granted system tools (its prompt menu)
// using the non-forgeable x-agent-id principal, and degrades to an empty menu —
// never an error — when no tool registry is configured.
func TestListTools_GrantedAgentSeesItsTools(t *testing.T) {
	t.Parallel()
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{
		Name:        "execute_command",
		Description: "Run a shell command",
		Schema:      []byte(`{"properties":{"command":{"type":"string"}}}`),
		Dangerous:   true,
	})
	reg.Register(domain.SystemTool{Name: "read_file"})
	grants := domain.NewInMemoryGrantsStore()
	grants.Set("agent-a", []domain.ToolGrant{{Tool: "execute_command"}})

	srv := &Server{ToolExecutor: &domain.ToolExecutor{Registry: reg, Grants: grants}}

	resp, err := srv.ListTools(ctxWithAgentID("agent-a"), &pb.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(resp.Tools) != 1 {
		t.Fatalf("agent-a granted 1 tool, menu has %d", len(resp.Tools))
	}
	got := resp.Tools[0]
	if got.Name != "execute_command" || !got.Dangerous || got.SchemaJson == "" {
		t.Errorf("descriptor not faithfully mapped: %+v", got)
	}
}

func TestListTools_AnonymousSeesNothing(t *testing.T) {
	t.Parallel()
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "read_file"})
	grants := domain.NewInMemoryGrantsStore()
	grants.Set("agent-a", []domain.ToolGrant{{Tool: "read_file"}})
	srv := &Server{ToolExecutor: &domain.ToolExecutor{Registry: reg, Grants: grants}}

	// No x-agent-id metadata ⇒ anonymous ⇒ empty menu (fail-closed).
	resp, err := srv.ListTools(context.Background(), &pb.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(resp.Tools) != 0 {
		t.Errorf("anonymous principal must see no tools, got %d", len(resp.Tools))
	}
}

func TestListTools_NoExecutorReturnsEmptyNotError(t *testing.T) {
	t.Parallel()
	srv := &Server{}
	resp, err := srv.ListTools(ctxWithAgentID("agent-a"), &pb.ListToolsRequest{})
	if err != nil {
		t.Fatalf("a kernel without a tool registry must yield an empty menu, not an error: %v", err)
	}
	if len(resp.Tools) != 0 {
		t.Errorf("expected empty menu, got %d", len(resp.Tools))
	}
}

// ENG-3548/ENG-3549: the menu names, in the x-tool-read-only header, the tools whose
// owner declared them read-only. A tool whose read effect was only inferred, a
// tool that also writes, and a dangerous tool are not named.
func TestListTools_NamesDeclaredReadOnlyToolsInAHeader(t *testing.T) {
	t.Parallel()
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "get_status", Effects: []domain.ToolEffect{domain.EffectRead}})
	reg.Register(domain.SystemTool{Name: "inferred_read"})
	reg.Register(domain.SystemTool{Name: "save_note",
		Effects: []domain.ToolEffect{domain.EffectRead, domain.EffectWrite}})
	reg.Register(domain.SystemTool{Name: "danger_read", Dangerous: true,
		Effects: []domain.ToolEffect{domain.EffectRead}})
	grants := domain.NewInMemoryGrantsStore()
	grants.Set("agent-a", []domain.ToolGrant{{Tool: "get_status"}, {Tool: "inferred_read"},
		{Tool: "save_note"}, {Tool: "danger_read"}})
	srv := &Server{ToolExecutor: &domain.ToolExecutor{Registry: reg, Grants: grants}}

	hs := &headerStream{}
	ctx := grpc.NewContextWithServerTransportStream(ctxWithAgentID("agent-a"), hs)
	resp, err := srv.ListTools(ctx, &pb.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(resp.Tools) != 4 {
		t.Fatalf("menu has %d tools, want 4", len(resp.Tools))
	}
	if got := hs.md.Get(ToolReadOnlyHeader); len(got) != 1 || got[0] != "get_status" {
		t.Fatalf("%s = %v, want [get_status]", ToolReadOnlyHeader, got)
	}
}

func TestListTools_NoReadOnlyToolSetsNoHeader(t *testing.T) {
	t.Parallel()
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "inferred_read"})
	grants := domain.NewInMemoryGrantsStore()
	grants.Set("agent-a", []domain.ToolGrant{{Tool: "inferred_read"}})
	srv := &Server{ToolExecutor: &domain.ToolExecutor{Registry: reg, Grants: grants}}
	hs := &headerStream{}
	ctx := grpc.NewContextWithServerTransportStream(ctxWithAgentID("agent-a"), hs)
	if _, err := srv.ListTools(ctx, &pb.ListToolsRequest{}); err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if got := hs.md.Get(ToolReadOnlyHeader); len(got) != 0 {
		t.Fatalf("%s = %v, want none", ToolReadOnlyHeader, got)
	}
}
