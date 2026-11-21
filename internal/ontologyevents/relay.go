// Package ontologyevents delivers the ontology change outbox to the signal
// bus (ADR-0168 D1, ENG-2513).
//
// Every evidence-backed write puts its ontology change events into the outbox
// in its own transaction (internal/infrastructure/postgres/ontology_outbox.go).
// The Relay is the one reader: it hands pending events, oldest first, to the
// reactive engine as signals on stream OntologyStreamID(kind, source), and a
// delivered row leaves the outbox in the same transaction.
//
// Delivery prefers the journal-first intake (domain.DurableSignalReceiver):
// an event counts as delivered only once the engine journaled it, so a
// crashed engine replays it from its journal rather than losing it. A
// receiver without a durable intake (the OSS no-op) gets OnSignal.
//
// Order: one relay delivers in outbox id order and stops a batch at the
// first refusal, so a later change of an object never overtakes an earlier
// one (the per-object ordering of ADR-0168 D2 starts here; the engine's
// claims keep it, ENG-2514).
package ontologyevents

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// Relay drains the ontology change outbox into a signal receiver.
type Relay struct {
	outbox   domain.OntologyChangeOutbox
	receiver domain.SignalReceiver
	durable  domain.DurableSignalReceiver
	interval time.Duration
	batch    int
	logger   *slog.Logger

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewRelay builds a relay. Both the outbox and the receiver are required: a
// relay with nowhere to deliver is the unwired trap (AGENTS.md §4.2).
func NewRelay(outbox domain.OntologyChangeOutbox, receiver domain.SignalReceiver, logger *slog.Logger) (*Relay, error) {
	if outbox == nil || receiver == nil {
		return nil, errors.New("ontology events relay: outbox and signal receiver are required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	r := &Relay{outbox: outbox, receiver: receiver, interval: 500 * time.Millisecond, batch: 256, logger: logger}
	if d, ok := receiver.(domain.DurableSignalReceiver); ok {
		r.durable = d
	}
	return r, nil
}

// WithInterval sets the idle poll interval (tests use a short one).
func (r *Relay) WithInterval(d time.Duration) *Relay {
	if d > 0 {
		r.interval = d
	}
	return r
}

// Start runs the relay in the background until Stop or ctx ends. The one
// owner of its goroutine (AGENTS.md §3.3).
func (r *Relay) Start(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	r.cancel, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		r.run(ctx)
	}()
}

// Stop ends the relay and waits for its goroutine.
func (r *Relay) Stop() {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.cancel, r.done = nil, nil
	r.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (r *Relay) run(ctx context.Context) {
	r.logger.Info("ADR-0168 D1: ontology change relay running", "durable_intake", r.durable != nil, "interval", r.interval)
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		r.DrainUntilIdle(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// DrainUntilIdle delivers batches until a pass finds fewer than a batch or
// fails. Returns how many events it delivered.
func (r *Relay) DrainUntilIdle(ctx context.Context) int {
	total := 0
	for ctx.Err() == nil {
		n, err := r.outbox.DeliverPending(ctx, r.batch, func(it domain.OntologyChangeItem) error {
			return r.deliver(ctx, it.Event)
		})
		total += n
		if err != nil {
			if ctx.Err() == nil {
				r.logger.Warn("ontology change relay: delivery paused; the rest stays pending", "delivered", n, "err", err)
			}
			return total
		}
		if n < r.batch {
			return total
		}
	}
	return total
}

func (r *Relay) deliver(ctx context.Context, ev domain.OntologyChangeEvent) error {
	sig := ev.Signal()
	if r.durable != nil {
		_, err := r.durable.OnSignalDurable(ctx, sig)
		return err
	}
	return r.receiver.OnSignal(ctx, sig)
}
