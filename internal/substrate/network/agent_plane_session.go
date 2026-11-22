package network

import (
	"context"
	"strings"

	"google.golang.org/grpc"
)

// UnaryAgentPlaneSessionInterceptor gives every call of a declared agent-plane
// premium service (ADR-0118 D3) the kernel-resolved session and taint scope of
// its caller (ENG-2651): before it, a premium agent-plane handler ran with no
// session on ctx, so what the agent had read looked empty to it. It runs after
// the agent credential interceptor and touches no other service. A nil server
// passes calls through unchanged.
func UnaryAgentPlaneSessionInterceptor(s *Server, agentPlane map[string]bool) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if s != nil && agentPlane[grpcServiceOf(info.FullMethod)] {
			ctx = s.AgentPlaneCallContext(ctx)
		}
		return handler(ctx, req)
	}
}

// StreamAgentPlaneSessionInterceptor is the streaming counterpart.
func StreamAgentPlaneSessionInterceptor(s *Server, agentPlane map[string]bool) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if s != nil && agentPlane[grpcServiceOf(info.FullMethod)] {
			return handler(srv, &sessionStream{ServerStream: ss, ctx: s.AgentPlaneCallContext(ss.Context())})
		}
		return handler(srv, ss)
	}
}

type sessionStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *sessionStream) Context() context.Context { return s.ctx }

// grpcServiceOf is the fully-qualified service of "/pkg.Service/Method".
func grpcServiceOf(fullMethod string) string {
	rest := strings.TrimPrefix(fullMethod, "/")
	if i := strings.Index(rest, "/"); i >= 0 {
		return rest[:i]
	}
	return rest
}
