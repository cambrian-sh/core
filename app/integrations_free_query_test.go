package app

import (
	"context"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/internal/infrastructure/mcp"
	"github.com/cambrian-sh/core/internal/substrate/operator"
)

// ENG-2237: the operator wire carries each tool's free_query flag — on the
// catalog, on an installed server's policies and in a tool's policy report —
// and a console-created server can declare a free-query tool, which must be
// dangerous.
func TestIntegrations_FreeQueryFlagOnTheOperatorWire(t *testing.T) {
	r := newIntegrationRig(t, "http://127.0.0.1:1/unused")
	ctx := context.Background()

	// The catalog shows which tools are free-query.
	var pg *pb.IntegrationCatalogEntryOp
	for _, e := range r.m.Catalog() {
		if e.GetId() == "postgres" {
			pg = e
		}
	}
	if pg == nil {
		t.Fatal("no postgres catalog entry")
	}
	free := map[string]bool{}
	for _, p := range pg.GetToolPolicies() {
		if p.GetFreeQuery() {
			free[p.GetName()] = true
		}
	}
	if !free["execute_sql"] || !free["get_query_plan"] || len(free) != 2 {
		t.Fatalf("catalog free-query tools: %v", free)
	}

	// A console-created server declares one; a non-dangerous one is refused.
	bad := &pb.InstallIntegrationOpRequest{Id: "sqlbad", Custom: &pb.IntegrationCustomSpecOp{Transport: "stdio", Endpoint: "x",
		ToolPolicies: []*pb.IntegrationToolPolicyOp{{Name: "run_sql", Effects: []string{"read"}, FreeQuery: true}}}}
	if out, _, _ := r.m.Install(ctx, bad); out.Effect != operator.EffectRejected {
		t.Fatalf("a non-dangerous free-query tool was accepted: %+v", out)
	}
	ok := &pb.InstallIntegrationOpRequest{Id: "sqlok", Custom: &pb.IntegrationCustomSpecOp{Transport: "stdio", Endpoint: "x",
		ToolPolicies: []*pb.IntegrationToolPolicyOp{
			{Name: "run_sql", Dangerous: true, Effects: []string{"read", "write"}, FreeQuery: true},
			{Name: "list_tables", Effects: []string{"read"}},
		}}}
	out, op, err := r.m.Install(ctx, ok)
	if err != nil || out.Effect == operator.EffectRejected {
		t.Fatalf("install: %+v %v", out, err)
	}
	got := map[string]bool{}
	for _, p := range op.GetToolPolicies() {
		got[p.GetName()] = p.GetFreeQuery()
	}
	if !got["run_sql"] || got["list_tables"] {
		t.Fatalf("installed policies: %v", got)
	}
	if listed := r.find("sqlok"); listed == nil {
		t.Fatal("not listed")
	} else {
		for _, p := range listed.GetToolPolicies() {
			if p.GetName() == "run_sql" && !p.GetFreeQuery() {
				t.Fatal("the list read lost the flag")
			}
		}
	}

	// The policy report a connection test lists per tool.
	rep := mcp.DescribeToolPolicy(mcp.ServerConfig{ID: "s", Tools: map[string]mcp.ToolPolicy{
		"run_sql": {Dangerous: true, FreeQuery: true}, "list_tables": {}}}, "run_sql")
	if !rep.FreeQuery || rep.PolicySource != "tool" {
		t.Fatalf("report: %+v", rep)
	}
	if rep := mcp.DescribeToolPolicy(mcp.ServerConfig{ID: "s", Tools: map[string]mcp.ToolPolicy{"list_tables": {}}}, "list_tables"); rep.FreeQuery {
		t.Fatalf("a plain tool reported free_query: %+v", rep)
	}
}
