package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

type grantedOK struct{}

func (grantedOK) Execute(context.Context, domain.ToolCall) ([]byte, error) { return []byte(`{}`), nil }

// ENGINE-REQ-52: The engine shall refuse a tool call that has no grant, and
// a grant-store error shall deny the call.
//
// Given the grant store is unreachable
// When any agent calls a granted tool
// Then the call is denied
//
// Real path: the kernel's grants view as boot builds it (buildToolGrants over
// the durable tool_grants table on a migrated Postgres) behind the kernel's
// tool executor. Two agents hold a grant; the store becomes unreachable when
// its pool closes.
//
// Scenario: ENGINE-REQ-52 Store error denies
func TestPg_GrantStoreUnreachableDeniesEveryGrantedCall(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	grants, err := buildToolGrants(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	stamp := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	agents := []string{"req52-a-" + stamp, "req52-b-" + stamp}
	t.Cleanup(func() {
		c := context.Background()
		p, err := pgxpool.New(c, dsn)
		if err != nil {
			return
		}
		defer p.Close()
		_, _ = p.Exec(c, `DELETE FROM tool_grants WHERE agent_id = ANY($1)`, agents) // best-effort cleanup of this test's rows
	})
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "lookup_order"})
	for _, a := range agents {
		if err := grants.ReplaceGrants(ctx, a, []domain.ToolGrant{{Tool: "lookup_order"}}); err != nil {
			t.Fatalf("grant %s: %v", a, err)
		}
	}
	ex, err := domain.NewToolExecutor(domain.ToolExecutorControls{Registry: reg, Grants: grants, Authz: domain.AllowAllAuthorizer{}},
		domain.ToolExecutor{MCPHandler: grantedOK{}, InlineThreshold: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	call := func(agent string) domain.ToolCallResponse {
		return ex.Execute(ctx, domain.ToolCallRequest{AgentID: agent, ToolName: "lookup_order", ArgsJSON: []byte(`{}`)})
	}
	for _, a := range agents {
		if r := call(a); r.Denied {
			t.Fatalf("%s: a granted call was denied while the store answers: %s", a, r.DenyReason)
		}
	}

	pool.Close() // the grant store is unreachable from here on

	for _, a := range agents {
		if r := call(a); !r.Denied {
			t.Fatalf("%s: a granted call ran while the grant store is unreachable", a)
		}
	}
}
