package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/ingress"
)

// downtimeJournal is the real journal seen a minute later: the kernel was down
// for a minute, so each intent was last touched a minute ago. It moves no
// state; it only stands in for the clock moving past the redrive backoff.
type downtimeJournal struct{ domain.DeliveryJournal }

func (j downtimeJournal) ListDeliveries(ctx context.Context, states []domain.DeliveryIntentState, limit int) ([]domain.DeliveryIntent, error) {
	out, err := j.DeliveryJournal.ListDeliveries(ctx, states, limit)
	for i := range out {
		out[i].UpdatedAt = out[i].UpdatedAt.Add(-time.Minute)
	}
	return out, err
}

// Scenario: ENGINE-REQ-23 Delivery survives a restart
// Given a reply whose delivery failed because the channel was down
// When the kernel restarts and the channel is back
// Then the reply is delivered once
//
// Real path: the production ingress.DeliveryService over the bbolt delivery
// journal the composition root wires (AgentRepoDecorator). The "restart" closes
// and reopens the journal file; the restarted service's redriver sends the reply.
func TestAcceptance_EngineReq23_DeliverySurvivesARestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agents.db")
	convs := e2eConvs{"c1": {ID: "c1", Delivery: domain.DeliveryAddress{IngressAgentID: "tg", ExternalID: "tg:42"}}}

	// The channel is down: the bridge answers with a transient failure.
	j, closeStore := openDeliveryJournal(t, path)
	down := &e2eTransport{errs: []error{domain.TransientDelivery(errors.New("telegram bridge unreachable"))}}
	svc := ingress.NewDeliveryService(convs, nil, down)
	svc.SetJournal(j)
	if err := svc.Deliver(ctx, "c1", "Your order ships on Monday.", "msg-1"); !errors.Is(err, domain.ErrDeliveryTransient) {
		t.Fatalf("delivery while the channel is down: err = %v, want a transient failure", err)
	}
	if down.count() != 0 {
		t.Fatalf("nothing may arrive while the channel is down, got %d", down.count())
	}
	closeStore() // the kernel stops

	// The kernel restarts and the channel is back.
	j, closeStore = openDeliveryJournal(t, path)
	defer closeStore()
	up := &e2eTransport{}
	svc2 := ingress.NewDeliveryService(convs, nil, up)
	svc2.SetJournal(downtimeJournal{j})
	svc2.Redrive(ctx)
	svc2.Redrive(ctx) // a second pass must not send it again

	if up.count() != 1 {
		t.Fatalf("after the restart the reply was delivered %d times, want once", up.count())
	}
	if got := up.sent[0]; got.Text != "Your order ships on Monday." || got.Address.ExternalID != "tg:42" {
		t.Fatalf("delivered %+v, want the failed reply to tg:42", got)
	}
	confirmed, err := j.ListDeliveries(ctx, []domain.DeliveryIntentState{domain.DeliveryConfirmed}, 0)
	if err != nil || len(confirmed) != 1 {
		t.Fatalf("confirmed intents = %+v, %v; want the one reply", confirmed, err)
	}
}
