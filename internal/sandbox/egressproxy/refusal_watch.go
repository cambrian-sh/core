package egressproxy

import (
	"sync"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// refusalWatch collects the refusals of one server's sessions while it is open.
type refusalWatch struct {
	mu   sync.Mutex
	refs []domain.LedgerEgressRefusal
}

// watches is the broker's open refusal watches by server id. Its own mutex,
// apart from the broker's, because a refusal is noted on a serving goroutine.
type watches struct {
	mu sync.Mutex
	by map[string]map[*refusalWatch]struct{}
}

// WatchRefusals starts collecting the connections refused for serverID, by any
// of its sessions, until the returned stop is called; stop returns them
// (CAMBR-DF94). A tool call opens one watch for its own duration, so every
// call open on the server when a connection is refused gets the refusal:
// calls that overlap on one server cannot be told apart by the proxy, and an
// over-reported refusal is better than a lost one (owner decision, question
// CAMBR-QN21). A nil broker watches nothing.
func (b *Broker) WatchRefusals(serverID string) (stop func() []domain.LedgerEgressRefusal) {
	if b == nil || serverID == "" {
		return func() []domain.LedgerEgressRefusal { return nil }
	}
	w := &refusalWatch{}
	b.watches.mu.Lock()
	if b.watches.by == nil {
		b.watches.by = map[string]map[*refusalWatch]struct{}{}
	}
	set := b.watches.by[serverID]
	if set == nil {
		set = map[*refusalWatch]struct{}{}
		b.watches.by[serverID] = set
	}
	set[w] = struct{}{}
	b.watches.mu.Unlock()
	var once sync.Once
	return func() []domain.LedgerEgressRefusal {
		once.Do(func() {
			b.watches.mu.Lock()
			delete(b.watches.by[serverID], w)
			if len(b.watches.by[serverID]) == 0 {
				delete(b.watches.by, serverID)
			}
			b.watches.mu.Unlock()
		})
		w.mu.Lock()
		defer w.mu.Unlock()
		if len(w.refs) == 0 {
			return nil
		}
		return append([]domain.LedgerEgressRefusal(nil), w.refs...)
	}
}

// noteRefusal hands one refusal to every watch open on its server.
func (b *Broker) noteRefusal(serverID, target, why string) {
	r := domain.LedgerEgressRefusal{Server: serverID, Target: target, Reason: why, At: time.Now().UTC()}
	b.watches.mu.Lock()
	defer b.watches.mu.Unlock()
	for w := range b.watches.by[serverID] {
		w.mu.Lock()
		w.refs = append(w.refs, r)
		w.mu.Unlock()
	}
}
