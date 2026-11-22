package network

import (
	"context"
	"slices"
	"testing"

	"google.golang.org/grpc"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2651 through the real transport path: a recall names each record's
// connected source, a tool result its tool, and an agent-plane premium call
// carries the caller's session, so SessionContentReader reads what the session
// was handed.

func TestSessionSourcesE2E_RecallAndToolResultAreNamed(t *testing.T) {
	t.Parallel()
	f := newRotFixture(t, nil, false)
	lease := f.lease(t, "ses-sources")
	f.recall(t, lease)
	f.call(t, lease, "mcp:files/read")

	ctx := f.srv.AgentPlaneCallContext(agentPlaneCtx("assistant", "x-agent-id", "assistant", leaseHeader, string(lease)))
	got := f.srv.ToolExecutor.SessionContent().SessionContent(ctx)
	if !got.Tracked {
		t.Fatalf("agent-plane call carries no session: %+v", got)
	}
	if names, unnamed := got.SourcesOf(domain.SourceIngested); unnamed || !slices.Equal(names, []string{"drive:acme"}) {
		t.Fatalf("recalled chunk: names=%v unnamed=%v", names, unnamed)
	}
	if names, _ := got.SourcesOf(domain.SourceTool); !slices.Equal(names, []string{"mcp:files/read"}) {
		t.Fatalf("tool result: %+v", got)
	}
	// Another session sees none of it; a call with no lease is untracked.
	other := f.lease(t, "ses-other")
	if c := f.srv.ToolExecutor.SessionContent().SessionContent(f.srv.AgentPlaneCallContext(
		agentPlaneCtx("assistant", "x-agent-id", "assistant", leaseHeader, string(other)))); len(c.Sources) != 0 {
		t.Fatalf("sources leaked into another session: %+v", c)
	}
	if c := f.srv.ToolExecutor.SessionContent().SessionContent(f.srv.AgentPlaneCallContext(agentPlaneCtx("assistant"))); c.Tracked {
		t.Fatalf("a call with no lease must be untracked: %+v", c)
	}
}

func TestAgentPlaneSessionInterceptor_OnlyDeclaredAgentPlaneServices(t *testing.T) {
	t.Parallel()
	f := newRotFixture(t, nil, false)
	lease := f.lease(t, "ses-intercept")
	icpt := UnaryAgentPlaneSessionInterceptor(f.srv, map[string]bool{"cambrian.premium.actions.AgentActions": true})
	var seen domain.TaintScope
	h := func(ctx context.Context, _ any) (any, error) {
		seen = domain.TaintScopeFromContext(ctx)
		return nil, nil
	}
	ctx := agentPlaneCtx("assistant", "x-agent-id", "assistant", leaseHeader, string(lease))

	if _, err := icpt(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/cambrian.premium.actions.AgentActions/ProposeAction"}, h); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(seen.Keys(), "session:ses-intercept") {
		t.Fatalf("agent-plane call scope = %v", seen.Keys())
	}
	seen = domain.TaintScope{}
	if _, err := icpt(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/cambrian.premium.actions.ActionsPlane/Approve"}, h); err != nil {
		t.Fatal(err)
	}
	if !seen.IsZero() {
		t.Fatalf("a service not declared agent plane got a scope: %v", seen.Keys())
	}
	// Streams too.
	sicpt := StreamAgentPlaneSessionInterceptor(f.srv, map[string]bool{"cambrian.premium.actions.AgentActions": true})
	var streamScope domain.TaintScope
	err := sicpt(nil, fakeServerStream{ctx: ctx}, &grpc.StreamServerInfo{FullMethod: "/cambrian.premium.actions.AgentActions/Watch"},
		func(_ any, ss grpc.ServerStream) error {
			streamScope = domain.TaintScopeFromContext(ss.Context())
			return nil
		})
	if err != nil || !slices.Contains(streamScope.Keys(), "session:ses-intercept") {
		t.Fatalf("stream scope = %v err=%v", streamScope.Keys(), err)
	}
}

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s fakeServerStream) Context() context.Context { return s.ctx }
