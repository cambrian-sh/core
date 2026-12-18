package app

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/ingress"
)

type refusalWireRecorder struct{ sent []domain.IngressDelivery }

func (r *refusalWireRecorder) Deliver(_ context.Context, d domain.IngressDelivery) error {
	r.sent = append(r.sent, d)
	return nil
}

// CAMBR-DF88: the chat lane's delivery service answers a refused stranger; with
// the chat lane off there is no notifier at all, not a typed nil.
func TestStrangerRefusalNotifier(t *testing.T) {
	if n := strangerRefusalNotifier(nil); n != nil {
		t.Fatalf("chat lane off: notifier = %#v, want nil", n)
	}
	wire := &refusalWireRecorder{}
	n := strangerRefusalNotifier(ingress.NewDeliveryService(nil, nil, wire))
	if n == nil {
		t.Fatal("chat lane on: no notifier")
	}
	addr := domain.DeliveryAddress{IngressAgentID: "telegram-bot", ExternalID: "tg:42"}
	if err := n.NotifyRefused(context.Background(), addr, ingress.StrangerRefusalText); err != nil {
		t.Fatalf("NotifyRefused: %v", err)
	}
	if len(wire.sent) != 1 || wire.sent[0].Address != addr {
		t.Fatalf("sent %+v, want one answer to %s", wire.sent, addr.String())
	}
}
