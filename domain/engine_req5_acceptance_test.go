package domain_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/identifiers"
)

type req5Mail struct{ sent atomic.Int32 }

func (m *req5Mail) Execute(context.Context, domain.ToolCall) ([]byte, error) {
	m.sent.Add(1)
	return []byte(`{"sent":true}`), nil
}

// Scenario: ENGINE-REQ-5 Identifier goes to approval
// Given the outbound identifier guard is on
// When an agent calls send_email with a body containing an IBAN
// Then the call waits for operator approval and nothing is sent
//
// Real path: the default config's guard settings, the one identifier detector
// (internal/identifiers), the real approval hub and the tool executor every
// agent tool call passes; only the mail server is a fake. send_email is
// egress_send and not dangerous, so only the guard can ask for an approval.
func TestAcceptance_EngineReq5_IdentifierGoesToApproval(t *testing.T) {
	gcfg := config.DefaultConfig().Execution.Tools.OutboundIdentifierGuard
	if !gcfg.Enabled {
		t.Fatal("execution.tools.outbound_identifier_guard must default to on")
	}
	guard, err := domain.NewOutboundIdentifierGuard(identifiers.Detector{}, gcfg.IdentifierKinds())
	if err != nil {
		t.Fatal(err)
	}
	const tool = "mcp:mail/send_email"
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: tool, Effects: []domain.ToolEffect{domain.EffectWrite, domain.EffectEgressSend}})
	grants := domain.NewInMemoryGrantsStore()
	grants.Set("agent-a", []domain.ToolGrant{{Tool: tool, Policy: domain.ToolResourcePolicy{AllowAll: true}}})
	hub := domain.NewAddressedHub(domain.AddressedHubConfig{DefaultTimeout: 5 * time.Second})
	evs, stop := hub.Watch(domain.ApprovalWatch{For: domain.OperatorApprover("op"), Resolutions: true})
	defer stop()
	mail := &req5Mail{}
	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{
		Registry: reg, Grants: grants, Authz: domain.AllowAllAuthorizer{}, Approval: hub, OutboundIdentifiers: guard,
	}, domain.ToolExecutor{Handler: mail, MCPHandler: mail, InlineThreshold: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan domain.ToolCallResponse, 1)
	go func() {
		done <- te.Execute(context.Background(), domain.ToolCallRequest{AgentID: "agent-a", ToolName: tool,
			ArgsJSON: []byte(`{"to":"supplier-42","subject":"Invoice 118","body":"Please pay to TR33 0006 1005 1978 6457 8413 26 by Friday."}`)})
	}()

	var it domain.ApprovalItem
	for it.ID == "" {
		select {
		case ev := <-evs:
			if ev.Type == domain.ApprovalEventRaised {
				it = ev.Item
			}
		case resp := <-done:
			t.Fatalf("the call finished without an approval: %+v (sent %d)", resp, mail.sent.Load())
		case <-time.After(5 * time.Second):
			t.Fatal("no approval was raised")
		}
	}
	if !strings.Contains(it.DuplicateNotice, "TR33 0006 1005 1978 6457 8413 26") {
		t.Fatalf("the approval does not name the IBAN:\n%s", it.DuplicateNotice)
	}
	select {
	case resp := <-done:
		t.Fatalf("the call returned before anyone answered: %+v", resp)
	case <-time.After(200 * time.Millisecond):
	}
	if n := mail.sent.Load(); n != 0 {
		t.Fatalf("the mail was sent %d times before approval", n)
	}
	if _, err := hub.Answer(context.Background(), it.ID, domain.ApprovalAnswer{Approved: false, By: domain.OperatorApprover("op")}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-done:
		if !resp.Denied {
			t.Fatalf("a refused approval must stop the call: %+v", resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not finish after the refusal")
	}
	if n := mail.sent.Load(); n != 0 {
		t.Fatalf("the mail was sent %d times after the refusal", n)
	}
}
