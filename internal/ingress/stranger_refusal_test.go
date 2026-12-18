package ingress

import (
	"context"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// refusalLog records every refusal answer the inbound path asks for.
type refusalLog struct {
	sent []domain.DeliveryAddress
	text []string
	err  error
}

func (r *refusalLog) NotifyRefused(_ context.Context, addr domain.DeliveryAddress, text string) error {
	r.sent = append(r.sent, addr)
	r.text = append(r.text, text)
	return r.err
}

func sendHello(s *InboundService) error {
	return s.Accept(context.Background(), InboundMessage{Sender: domain.AgentPrincipal(tgAgent), ExternalID: "tg:12345", Text: "hello"})
}

// CAMBR-DF88 (ADR-0410): a sender refused until bound gets one answer at its own
// address, and still no conversation or turn.
func TestAccept_RefusedStrangerIsAnsweredOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		ids  domain.IdentityResolver
	}{
		{"refuse_until_bound", boundIdentities{bound: false, mode: domain.StrangerRefuseUntilBound}},
		{"guest mode with no guest", guestIdentities{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b, turns := inboundFixture(t)
			s.SetIdentityResolver(tc.ids)
			log := &refusalLog{}
			s.SetRefusalNotifier(log)
			if err := sendHello(s); !errors.Is(err, ErrSenderNotBound) {
				t.Fatalf("expected ErrSenderNotBound, got %v", err)
			}
			if len(log.sent) != 1 || log.sent[0].IngressAgentID != tgAgent || log.sent[0].ExternalID != "tg:12345" {
				t.Fatalf("refusal answers = %+v, want one to %s / tg:12345", log.sent, tgAgent)
			}
			if log.text[0] != StrangerRefusalText {
				t.Errorf("answer text = %q", log.text[0])
			}
			if b.createN != 0 || len(turns.ran) != 0 {
				t.Errorf("a refused sender must leave no trace: %d convs, %d turns", b.createN, len(turns.ran))
			}
		})
	}
}

// A failed answer does not turn the refusal into an admission.
func TestAccept_FailedRefusalAnswerStillRefuses(t *testing.T) {
	s, b, turns := inboundFixture(t)
	s.SetIdentityResolver(boundIdentities{bound: false, mode: domain.StrangerRefuseUntilBound})
	s.SetRefusalNotifier(&refusalLog{err: errors.New("transport down")})
	if err := sendHello(s); !errors.Is(err, ErrSenderNotBound) {
		t.Fatalf("expected ErrSenderNotBound, got %v", err)
	}
	if b.createN != 0 || len(turns.ran) != 0 {
		t.Errorf("a refused sender must leave no trace: %d convs, %d turns", b.createN, len(turns.ran))
	}
}

// Only a refusal is answered: an admitted stranger under surface_default gets
// its turn and no refusal answer.
func TestAccept_AdmittedSenderGetsNoRefusalAnswer(t *testing.T) {
	s, _, turns := inboundFixture(t)
	s.SetIdentityResolver(boundIdentities{bound: false, mode: domain.StrangerSurfaceDefault})
	log := &refusalLog{}
	s.SetRefusalNotifier(log)
	if err := sendHello(s); err != nil {
		t.Fatalf("Accept: %v", err)
	}
	if len(log.sent) != 0 || len(turns.ran) != 1 {
		t.Fatalf("answers %d, turns %d; want 0 and 1", len(log.sent), len(turns.ran))
	}
}

// NotifyRefused sends one plain message, and re-checks the registration first.
func TestDeliveryService_NotifyRefused(t *testing.T) {
	addr := domain.DeliveryAddress{IngressAgentID: tgAgent, ExternalID: "tg:12345"}
	wire := &fakeTransport{}
	d := NewDeliveryService(nil, registered(), wire)
	if err := d.NotifyRefused(context.Background(), addr, StrangerRefusalText); err != nil {
		t.Fatalf("NotifyRefused: %v", err)
	}
	if wire.count() != 1 || wire.sent[0].Address != addr || wire.sent[0].Text != StrangerRefusalText || wire.sent[0].Kind == domain.DeliveryKindProgress {
		t.Fatalf("sent %+v", wire.sent)
	}

	revoked := &fakeTransport{}
	gone := NewDeliveryService(nil, fakeIngresses{}, revoked)
	if err := gone.NotifyRefused(context.Background(), addr, StrangerRefusalText); !errors.Is(err, domain.ErrIngressRevoked) {
		t.Fatalf("revoked ingress: got %v, want ErrIngressRevoked", err)
	}
	if revoked.count() != 0 {
		t.Error("a revoked ingress still sent the answer")
	}
}
