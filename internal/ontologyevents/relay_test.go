package ontologyevents

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// memOutbox is an in-memory outbox with the Postgres adapter's contract:
// oldest first, a delivered item is removed, the first refusal stops the batch.
type memOutbox struct {
	mu    sync.Mutex
	items []domain.OntologyChangeItem
}

func (o *memOutbox) DeliverPending(_ context.Context, limit int, deliver func(domain.OntologyChangeItem) error) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for len(o.items) > 0 && n < limit {
		if err := deliver(o.items[0]); err != nil {
			return n, err
		}
		o.items = o.items[1:]
		n++
	}
	return n, nil
}

func (o *memOutbox) pending() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.items)
}

type plainReceiver struct {
	mu  sync.Mutex
	got []domain.Signal
}

func (r *plainReceiver) OnSignal(_ context.Context, s domain.Signal) error {
	r.mu.Lock()
	r.got = append(r.got, s)
	r.mu.Unlock()
	return nil
}

func (r *plainReceiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

type durableReceiver struct {
	plainReceiver
	fail    bool
	durable int
}

func (r *durableReceiver) OnSignalDurable(ctx context.Context, s domain.Signal) (uint64, error) {
	if r.fail {
		return 0, errors.New("journal down")
	}
	r.durable++
	return uint64(r.durable), r.OnSignal(ctx, s)
}

func item(id int64, obj string) domain.OntologyChangeItem {
	at := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	return domain.OntologyChangeItem{ID: id, Event: domain.OntologyChangeEvent{
		Key: domain.OntologyEventKey(obj), ObjectID: obj, Kind: "order", LogicalSource: "erp",
		Origin: domain.OntologyOriginLive, EventTime: at, LearnedAt: at,
	}}
}

func TestNewRelayRefusesWithoutOutboxOrReceiver(t *testing.T) {
	if _, err := NewRelay(nil, &plainReceiver{}, nil); err == nil {
		t.Error("a relay without an outbox was built")
	}
	if _, err := NewRelay(&memOutbox{}, nil, nil); err == nil {
		t.Error("a relay without a receiver was built")
	}
}

func TestRelayPrefersTheDurableIntakeAndKeepsOrderOnRefusal(t *testing.T) {
	ob := &memOutbox{items: []domain.OntologyChangeItem{item(1, "order/a"), item(2, "order/b")}}
	rec := &durableReceiver{fail: true}
	r, err := NewRelay(ob, rec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.DrainUntilIdle(context.Background()); n != 0 || ob.pending() != 2 {
		t.Fatalf("a refusing journal: delivered %d, pending %d; want 0 and 2", n, ob.pending())
	}
	rec.fail = false
	if n := r.DrainUntilIdle(context.Background()); n != 2 || rec.durable != 2 {
		t.Fatalf("delivered %d (durable %d), want 2 through the durable intake", n, rec.durable)
	}
	if rec.got[0].Payload[domain.OntologyPayloadObject] != "order/a" || rec.got[1].Payload[domain.OntologyPayloadObject] != "order/b" {
		t.Errorf("order = %v, %v", rec.got[0].Payload, rec.got[1].Payload)
	}
	if rec.got[0].StreamID != "ontology/order/erp" {
		t.Errorf("stream = %q", rec.got[0].StreamID)
	}
}

func TestRelayStartDeliversInTheBackgroundAndStopWaits(t *testing.T) {
	ob := &memOutbox{items: []domain.OntologyChangeItem{item(1, "order/a")}}
	rec := &plainReceiver{}
	r, err := NewRelay(ob, rec, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.WithInterval(5 * time.Millisecond).Start(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for rec.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	ob.mu.Lock()
	ob.items = append(ob.items, item(2, "order/b"))
	ob.mu.Unlock()
	for rec.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	r.Stop()
	r.Stop() // idempotent
	if rec.count() != 2 {
		t.Fatalf("delivered %d in the background, want 2", rec.count())
	}
}
