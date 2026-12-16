package chat

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/ingress"
)

// req23Ingresses is the ingress registry: one Telegram bridge.
type req23Ingresses map[string]domain.IngressRegistration

func (r req23Ingresses) ResolveIngress(_ context.Context, p domain.PrincipalRef) (domain.IngressRegistration, bool) {
	reg, ok := r[p.ID]
	return reg, ok
}

// req23Transport is the wire to the Telegram bridge: it records what was sent.
type req23Transport struct {
	mu   sync.Mutex
	sent []domain.IngressDelivery
}

func (t *req23Transport) Deliver(_ context.Context, d domain.IngressDelivery) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sent = append(t.sent, d)
	return nil
}

// answeringAgent is the chat worker: it answers every turn with one reply.
type answeringAgent struct{}

func (answeringAgent) Dispatch(context.Context, *domain.Handoff) (*domain.Handoff, error) {
	return &domain.Handoff{Payload: &domain.Payload{Data: []byte("Your order ships on Monday.")}}, nil
}

// Scenario: ENGINE-REQ-23 Reply goes back on the same channel
// Given an end user who wrote to the agent on Telegram
// When the turn finishes
// Then the reply arrives in the same Telegram chat
//
// Real path: ingress.InboundService admits the Telegram message and opens the
// conversation, chat.TurnService runs the turn on a lease from the real LLM
// gateway, and ingress.DeliveryService sends the reply. Two Telegram chats
// write, so a reply that went to the wrong chat fails the test.
func TestAcceptance_EngineReq23_ReplyGoesBackOnTheSameChannel(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	gw := newGateway()
	acquire := func(ctx context.Context, limit int, ttl time.Duration) (string, func(), error) {
		id, err := gw.Acquire(ctx, domain.StepAllocation{Winner: domain.AgentDefinition{ID: "llm:m1"}}, limit, ttl)
		return string(id), func() { _, _ = gw.Complete(context.Background(), id) }, err
	}
	svc := NewTurnService(store, answeringAgent{}, acquire, domain.FinalAnswerChecks{})
	svc.SetLeaseBinder(gw, "chat_agent")

	ingresses := req23Ingresses{"telegram-bot": {
		AgentID:   "telegram-bot",
		Surface:   domain.SurfaceRef{Kind: domain.SurfaceChat, ID: "telegram"},
		Namespace: []string{"tg:"},
	}}
	wire := &req23Transport{}
	svc.SetDeliverer(ingress.NewDeliveryService(store, ingresses, wire))
	inbound := ingress.NewInboundService(store, ingresses, svc)

	for _, chat := range []string{"tg:42", "tg:77"} {
		if err := inbound.Accept(ctx, ingress.InboundMessage{
			Sender: domain.AgentPrincipal("telegram-bot"), ExternalID: chat, Text: "When does my order ship?",
		}); err != nil {
			t.Fatalf("Accept from %s: %v", chat, err)
		}
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()
	if len(wire.sent) != 2 {
		t.Fatalf("deliveries = %d, want one reply per Telegram chat: %+v", len(wire.sent), wire.sent)
	}
	for i, chat := range []string{"tg:42", "tg:77"} {
		d := wire.sent[i]
		if d.Address.IngressAgentID != "telegram-bot" || d.Address.ExternalID != chat {
			t.Errorf("reply %d went to %s/%s, want telegram-bot/%s", i, d.Address.IngressAgentID, d.Address.ExternalID, chat)
		}
		if d.Text != "Your order ships on Monday." {
			t.Errorf("reply %d text = %q", i, d.Text)
		}
	}
}
