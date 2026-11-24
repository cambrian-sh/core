package app

import (
	"context"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
)

// ADR-0139 D8 / T-20261104-leases-minted-with-no-agentid-are-usable-by-any: the plugin
// lane's agent-bound acquirer binds the lease to the agent at mint, so the agent the
// plugin dispatches can spend under it and nobody else can. The unbound acquirer still
// returns an agent-unbound lease (in-process / non-agent use).
func TestAcquireKernelLLMToken_BindsTheAgent(t *testing.T) {
	gw := subnetwork.NewLLMGateway(config.DefaultConfig().Execution, llm.NewSpendMeter(0, nil, nil))

	tok, release, err := acquireKernelLLMToken(context.Background(), gw, "chat_session_agent", 1024, time.Minute)
	if err != nil || tok == "" {
		t.Fatalf("acquire: tok=%q err=%v", tok, err)
	}
	b, ok := gw.ResolveLease(domain.LeaseID(tok))
	if !ok || b.AgentID != "chat_session_agent" {
		t.Fatalf("lease must be bound to the agent at mint, got known=%v binding=%+v", ok, b)
	}
	release()
	if _, ok := gw.ResolveLease(domain.LeaseID(tok)); ok {
		t.Fatal("release must complete the lease")
	}

	tok, release, err = acquireKernelLLMToken(context.Background(), gw, "", 1024, time.Minute)
	if err != nil || tok == "" {
		t.Fatalf("unbound acquire: tok=%q err=%v", tok, err)
	}
	if b, _ := gw.ResolveLease(domain.LeaseID(tok)); b.AgentID != "" {
		t.Fatalf("the unbound acquirer must not name an agent, got %q", b.AgentID)
	}
	release()

	// No gateway: no token, no error, as before.
	if tok, _, err := acquireKernelLLMToken(context.Background(), nil, "a", 1, time.Second); tok != "" || err != nil {
		t.Fatalf("nil gateway: tok=%q err=%v", tok, err)
	}
}

// AGENTS.md §2.7 (follow-up of T-20261113-chat-turn-silently-runs-with-no-llm-lease-when):
// the release closure runs after the turn, when the caller's ctx is usually already
// cancelled; it must still complete the lease.
func TestAcquireKernelLLMToken_ReleaseOutlivesTheCallerContext(t *testing.T) {
	gw := subnetwork.NewLLMGateway(config.DefaultConfig().Execution, llm.NewSpendMeter(0, nil, nil))
	ctx, cancel := context.WithCancel(context.Background())
	tok, release, err := acquireKernelLLMToken(ctx, gw, "chat_session_agent", 1024, time.Minute)
	if err != nil || tok == "" {
		t.Fatalf("acquire: tok=%q err=%v", tok, err)
	}
	cancel()
	release()
	if _, ok := gw.ResolveLease(domain.LeaseID(tok)); ok {
		t.Fatal("release after the caller's ctx is cancelled must still complete the lease")
	}
}

// ENG-2760: a plugin reads a lease's token usage before releasing it; a
// released or unknown lease, or no gateway, reports ok=false.
func TestKernelLeaseUsage_ReadsTheLiveLease(t *testing.T) {
	gw := subnetwork.NewLLMGateway(config.DefaultConfig().Execution, llm.NewSpendMeter(0, nil, nil))
	tok, release, err := acquireKernelLLMToken(context.Background(), gw, "study-designer", 1024, time.Minute)
	if err != nil || tok == "" {
		t.Fatalf("acquire: tok=%q err=%v", tok, err)
	}
	ss := gw.GetBudgetLeaseState(domain.LeaseID(tok))
	ss.ActualTokensUsed, ss.PromptTokensUsed, ss.CacheReadTokensUsed, ss.UsageEstimated = 900, 600, 100, true
	gw.AddSession(domain.LeaseID(tok), ss)
	u, ok := kernelLeaseUsage(gw, tok)
	if !ok || u.TotalTokens != 900 || u.InputTokens != 600 || u.OutputTokens != 300 || u.CacheReadTokens != 100 || !u.Estimated {
		t.Fatalf("usage = %+v ok=%v", u, ok)
	}
	release()
	if _, ok := kernelLeaseUsage(gw, tok); ok {
		t.Fatal("a released lease must report ok=false")
	}
	if _, ok := kernelLeaseUsage(nil, tok); ok {
		t.Fatal("no gateway must report ok=false")
	}
	if _, ok := kernelLeaseUsage(gw, ""); ok {
		t.Fatal("an empty id must report ok=false")
	}
}
