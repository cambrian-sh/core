package app

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

type recordingRefusalObs struct {
	mu   sync.Mutex
	seen []domain.OperatorRefusal
}

func (r *recordingRefusalObs) ObserveOperatorRefusal(_ context.Context, x domain.OperatorRefusal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, x)
}

func (r *recordingRefusalObs) all() []domain.OperatorRefusal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.OperatorRefusal(nil), r.seen...)
}

type refusalObsPlugin struct {
	name string
	obs  domain.OperatorRefusalObserver
}

func (p *refusalObsPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: p.name, DisplayName: p.name, Version: "test"}
}

func (p *refusalObsPlugin) Register(r *Registry) error {
	r.AddOperatorRefusalObserver(p.obs)
	return nil
}

// ADR-2108: a plugin-registered refusal observer reaches Options, fanned out
// with a directly-set one; with none registered the field stays nil.
func TestOperatorRefusalObserver_ReachesOptionsAndFansOut(t *testing.T) {
	direct, a := &recordingRefusalObs{}, &recordingRefusalObs{}
	composed, err := applyPlugins(Options{OperatorRefusalObserver: direct,
		Plugins: []Plugin{&refusalObsPlugin{name: "receipts", obs: a}}})
	if err != nil {
		t.Fatalf("applyPlugins: %v", err)
	}
	if composed.opts.OperatorRefusalObserver == nil {
		t.Fatal("a registered refusal observer never reached Options")
	}
	composed.opts.OperatorRefusalObserver.ObserveOperatorRefusal(context.Background(), domain.OperatorRefusal{Method: "/m"})
	for name, r := range map[string]*recordingRefusalObs{"direct": direct, "plugin": a} {
		if got := r.all(); len(got) != 1 || got[0].Method != "/m" {
			t.Errorf("observer %s heard %+v, want one refusal", name, got)
		}
	}
	none, err := applyPlugins(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if none.opts.OperatorRefusalObserver != nil {
		t.Fatal("OSS default must be nil so the role gate stays one nil check")
	}
}

// ADR-2108 end to end through the real boot: a plugin registers a refusal
// observer; bootstrapKernel and serveGRPC mount the operator plane with it; a
// viewer signs in over gRPC and calls a command (SetToolGrant). The kernel
// answers PermissionDenied and the plugin's observer hears that one refusal,
// naming the method and the viewer. The viewer's own read (WhoAmI) offers
// nothing. Postgres via PG_TEST_DSN (a scratch database, dropped).
func TestPg_E2E_ViewerRefusalReachesThePluginObserver(t *testing.T) {
	t.Setenv("CAMBRIAN_OPERATOR_USER", "auditee")
	t.Setenv("CAMBRIAN_OPERATOR_PASSWORD", "pw-viewer-e2e")
	t.Setenv("CAMBRIAN_OPERATOR_ROLE", "viewer")
	cfg := retrievalScratchConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	obs := &recordingRefusalObs{}
	k, err := bootstrapKernel(ctx, cfg, lis, Options{Plugins: []Plugin{&refusalObsPlugin{name: "receipts", obs: obs}}}, nil)
	if err != nil {
		_ = lis.Close()
		t.Fatalf("bootstrapKernel: %v", err)
	}
	g, gCtx := errgroup.WithContext(ctx)
	operatorIDP, agentAuth, planeLimiter, ok := buildPlaneAuth(g, gCtx, k)
	if !ok {
		t.Fatalf("buildPlaneAuth failed: %v", g.Wait())
	}
	serveGRPC(g, gCtx, k, operatorIDP, agentAuth, planeLimiter)
	defer func() {
		cancel()
		_ = lis.Close()
		_ = g.Wait()
		shutdownWithin(t, k, 30*time.Second)
	}()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewOperatorConsoleClient(conn)
	cctx, ccancel := context.WithTimeout(ctx, 30*time.Second)
	defer ccancel()
	login, err := client.Login(cctx, &pb.LoginRequest{Username: "auditee", Password: "pw-viewer-e2e"})
	if err != nil {
		t.Fatalf("viewer login: %v", err)
	}
	if login.Role != "viewer" {
		t.Fatalf("signed in as %q, want viewer", login.Role)
	}
	authed := metadata.AppendToOutgoingContext(cctx, "authorization", "Bearer "+login.Token)

	if _, err := client.WhoAmI(authed, &pb.WhoAmIRequest{}); err != nil {
		t.Fatalf("viewer WhoAmI: %v", err)
	}
	if got := obs.all(); len(got) != 0 {
		t.Fatalf("an allowed read was offered as a refusal: %+v", got)
	}

	_, err = client.SetToolGrant(authed, &pb.SetToolGrantRequest{CommandId: "c1", Reason: "e2e", AgentId: "a", ToolName: "t", Granted: true})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("viewer SetToolGrant: %v, want PermissionDenied", err)
	}
	got := obs.all()
	if len(got) != 1 {
		t.Fatalf("the plugin observer heard %d refusals, want 1: %+v", len(got), got)
	}
	r := got[0]
	if r.Method != pb.OperatorConsole_SetToolGrant_FullMethodName || r.PlaneRole != "viewer" ||
		r.Principal.String() != login.Principal || r.Reason == "" {
		t.Fatalf("the plugin observer heard %+v (principal %q)", r, login.Principal)
	}
}
