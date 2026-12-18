package network

import (
	"context"
	"sync"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/ingress"
)

// refusalWire is the ingress wire: it keeps every delivery.
type refusalWire struct {
	mu   sync.Mutex
	sent []domain.IngressDelivery
}

func (r *refusalWire) Deliver(_ context.Context, d domain.IngressDelivery) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, d)
	return nil
}

// ENGINE-REQ-24: the engine shall run no agent turn for a chat sender who is
// not bound to a principal on a surface set to refuse_until_bound, and shall
// answer that sender once with the stranger-policy answer.
//
// Given a Telegram surface set to refuse_until_bound
// When a sender nobody has bound sends a message
// Then no agent turn runs, and the sender gets one answer in the same chat
//
// Scenario: ENGINE-REQ-24 Refused stranger gets one answer
func TestE2E_RefusedStrangerGetsOneAnswer(t *testing.T) {
	t.Parallel()
	s, convs, turns, seam := ingressE2EServer(domain.StrangerRefuseUntilBound)
	wire := &refusalWire{}
	s.IngressInbound.(*ingress.InboundService).SetRefusalNotifier(ingress.NewDeliveryService(nil, e2eIngresses{"telegram-bot": {
		AgentID:   "telegram-bot",
		Surface:   domain.SurfaceRef{Kind: domain.SurfaceChat, ID: "telegram"},
		Namespace: []string{"tg:"},
	}}, wire))
	ctx := domain.WithPrincipal(t.Context(), domain.AgentPrincipal("telegram-bot"))

	_ = s.SignalStream(telegramSignal(ctx, "m1", `{"external_id":"tg:42","text":"hi"}`))

	if seam.calls != 0 || len(turns.ran) != 0 || len(convs.convs) != 0 {
		t.Fatalf("refused message reached the pipeline: seam %d, turns %d, conversations %d",
			seam.calls, len(turns.ran), len(convs.convs))
	}
	if len(wire.sent) != 1 {
		t.Fatalf("the refused sender got %d answers, want 1", len(wire.sent))
	}
	got := wire.sent[0]
	if got.Address.IngressAgentID != "telegram-bot" || got.Address.ExternalID != "tg:42" {
		t.Errorf("answer went to %s, want telegram-bot / tg:42", got.Address.String())
	}
	if got.Text == "" || got.Kind == domain.DeliveryKindProgress {
		t.Errorf("answer %+v is not a message the sender can read", got)
	}
}
