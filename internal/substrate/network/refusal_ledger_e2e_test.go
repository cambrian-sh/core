package network

import (
	"context"
	"strings"
	"sync"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

type refusalLedger struct {
	mu   sync.Mutex
	recs []domain.LedgerRecord
}

func (l *refusalLedger) Record(_ context.Context, rec domain.LedgerRecord) (domain.LedgerEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, rec)
	return domain.LedgerEntry{ID: "led_refusal", Kind: rec.Kind}, nil
}

// CAMBR-DF76, end to end: an agent's ExecuteTool call for a tool it holds no
// grant for is refused on the agent plane, the tool never runs, and the run
// ledger the server writes holds the refusal with its reason and the caller.
func TestE2E_RefusedToolCallIsInTheRunLedger(t *testing.T) {
	t.Parallel()
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "send_email", Effects: []domain.ToolEffect{domain.EffectWrite, domain.EffectEgressSend}})
	ran := false
	handler := toolHandlerFunc(func(context.Context, domain.ToolCall) ([]byte, error) {
		ran = true
		return []byte(`{"sent":true}`), nil
	})
	led := &refusalLedger{}
	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{
		Registry: reg, Grants: domain.NewInMemoryGrantsStore(), Authz: domain.AllowAllAuthorizer{},
	}, domain.ToolExecutor{Handler: handler, Ledger: led, InlineThreshold: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{ToolExecutor: te, Ledger: &LedgerAccess{Writer: led, Reader: memLedgerReader{}}}

	resp, err := srv.ExecuteTool(ctxWithAgentID("agent-a"), &pb.ExecuteToolRequest{
		ToolName: "send_email", ArgsJson: `{"to":"x@example.test"}`,
	})
	if err != nil {
		t.Fatalf("ExecuteTool: %v", err)
	}
	if !resp.Denied || ran {
		t.Fatalf("send_email without a grant must be refused and not run: %+v (ran %v)", resp, ran)
	}
	led.mu.Lock()
	defer led.mu.Unlock()
	for _, r := range led.recs {
		if r.ToolName == "send_email" && r.Kind == domain.LedgerToolResult && r.Writer == domain.AgentPrincipal("agent-a") &&
			strings.Contains(string(r.Body), resp.DenyReason) {
			return
		}
	}
	t.Fatalf("the refusal is not in the run ledger: %+v", led.recs)
}

type toolHandlerFunc func(context.Context, domain.ToolCall) ([]byte, error)

func (f toolHandlerFunc) Execute(ctx context.Context, c domain.ToolCall) ([]byte, error) {
	return f(ctx, c)
}
