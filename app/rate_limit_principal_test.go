package app

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/ratelimit"
)

// Acceptance: "Given a rate of 200 requests/s per principal, When principal A
// sends 1,000 requests in one second and principal B sends 10, Then A gets
// limit errors and all of B's requests succeed."
//
// Real path: the operator's server.rate_limit configuration, mapped by
// rateLimitConfig, builds the limiter that start_services puts on the gRPC
// planes as ratelimit.UnaryInterceptor. The requests carry the principal the
// auth interceptor sets before the limiter runs.
// Scenario: ENGINE-REQ-19 One principal is limited
func TestRateLimit_OnePrincipalIsLimitedAndAnotherIsNot(t *testing.T) {
	rl := config.DefaultConfig().Server.RateLimit
	rl.Agent = config.RateLimitClass{RequestsPerSecond: 200, Burst: 200}
	ic := ratelimit.UnaryInterceptor(ratelimit.New(rateLimitConfig(rl), nil))

	info := &grpc.UnaryServerInfo{FullMethod: "/cambrian.Orchestrator/QueryMemory"}
	served := map[string]int{}
	handler := func(ctx context.Context, _ any) (any, error) {
		served[domain.PrincipalFromContext(ctx).ID]++
		return "ok", nil
	}
	a := domain.WithPrincipal(context.Background(), domain.AgentPrincipal("a"))
	b := domain.WithPrincipal(context.Background(), domain.AgentPrincipal("b"))

	limitedA, failedB := 0, 0
	start := time.Now()
	for i := 0; i < 1000; i++ {
		if _, err := ic(a, nil, info, handler); err != nil {
			if status.Code(err) != codes.ResourceExhausted {
				t.Fatalf("A request %d: want ResourceExhausted, got %v", i, err)
			}
			limitedA++
		}
		if i%100 == 0 { // B's 10 requests, spread over A's burst
			if _, err := ic(b, nil, info, handler); err != nil {
				failedB++
			}
		}
	}
	if el := time.Since(start); el > time.Second {
		t.Skipf("the 1,010 requests took %v, more than the one second the scenario needs", el)
	}
	if limitedA == 0 {
		t.Fatal("principal A sent 1,000 requests in one second at 200/s and got no limit error")
	}
	if failedB != 0 {
		t.Fatalf("%d of principal B's 10 requests failed; B must not be limited by A", failedB)
	}
	if served["b"] != 10 {
		t.Fatalf("principal B was served %d times, want 10", served["b"])
	}
	if served["a"]+limitedA != 1000 {
		t.Fatalf("A served %d + limited %d != 1000", served["a"], limitedA)
	}
}
