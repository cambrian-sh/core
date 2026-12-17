package operator_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cambrian-sh/core/internal/substrate/operator"
)

// accessPolicyWrite is the access-policy plane's write method that Studio's
// policy editor calls (cambrian-premium api/proto/authz/access_policy.proto).
const accessPolicyWrite = "/cambrian.premium.authz.AccessPolicyAdmin/SavePolicy"

// ENGINE-REQ-38: each operator-plane method shall declare the roles that may
// call it, and a call without one of those roles shall be refused.
//
// Given an operator signed in with the viewer role
// When Studio calls an access-policy write method
// Then the kernel answers PermissionDenied
//
// Real path: a gRPC server with the operator-plane auth interceptor the kernel
// mounts (app/start_services.go), over the local-accounts authenticator. The
// call goes over the wire with the viewer's bearer token, as Studio sends it.
// An operator's call with the same method reaches the handler, so the refusal
// comes from the role, not from the method.
//
// Scenario: ENGINE-REQ-38 Viewer cannot change policy
func TestAcceptance_ViewerCannotChangeAccessPolicy(t *testing.T) {
	t.Parallel()
	idp := newIDP()
	var reached atomic.Int32
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.UnaryInterceptor(operator.UnaryAuthInterceptor(idp, nil, nil)))
	// A unary service named as premium's access-policy plane, standing in for
	// its handler: what is checked is whether the call reaches it.
	srv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "cambrian.premium.authz.AccessPolicyAdmin",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "SavePolicy",
			Handler: func(_ any, ctx context.Context, dec func(any) error, ic grpc.UnaryServerInterceptor) (any, error) {
				in := new(emptypb.Empty)
				if err := dec(in); err != nil {
					return nil, err
				}
				h := func(context.Context, any) (any, error) { reached.Add(1); return &emptypb.Empty{}, nil }
				return ic(ctx, in, &grpc.UnaryServerInfo{FullMethod: accessPolicyWrite}, h)
			},
		}},
	}, struct{}{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	call := func(token string) error {
		ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+token)
		return conn.Invoke(ctx, accessPolicyWrite, &emptypb.Empty{}, &emptypb.Empty{})
	}

	viewer := login(t, idp, "viewer", "pw")
	if err := call(viewer); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("viewer calling %s: got %v, want PermissionDenied", accessPolicyWrite, err)
	}
	if reached.Load() != 0 {
		t.Fatalf("the viewer's call reached the policy handler")
	}

	op := login(t, idp, "op", "pw")
	if err := call(op); err != nil {
		t.Fatalf("operator calling %s: %v", accessPolicyWrite, err)
	}
	if reached.Load() != 1 {
		t.Fatalf("the operator's call did not reach the policy handler")
	}
}
