package domain

import (
	"context"
	"sync"
	"time"
)

// LedgerEgressRefusal is one outbound connection the kernel's egress proxy
// refused while a tool call ran: a connection to a host the tool's server did
// not declare (ENGINE-REQ-32, CAMBR-DF94). It is recorded with the call's
// run-ledger entry, so the refusal is in the run's audit record and not only
// in the kernel log (owner decision on question CAMBR-QN21).
type LedgerEgressRefusal struct {
	// Server is the sandboxed server (or agent launch) whose proxy session
	// refused the connection.
	Server string `json:"server"`
	// Target is the host:port the code asked for.
	Target string `json:"target"`
	// Reason is the proxy's refusal text ("not in the declared allowlist").
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// EgressRefusals collects the egress refusals noted under one context: the
// tool executor opens one around each handler call, and the handler notes the
// refusals its server's proxy session made while the call was open. Safe for
// concurrent use.
type EgressRefusals struct {
	mu   sync.Mutex
	refs []LedgerEgressRefusal
}

type egressRefusalsKey struct{}

// WithEgressRefusals opens a collector on ctx for the call below it.
func WithEgressRefusals(ctx context.Context) (context.Context, *EgressRefusals) {
	c := &EgressRefusals{}
	return context.WithValue(ctx, egressRefusalsKey{}, c), c
}

// NoteEgressRefusals adds rs to the collector ctx carries; a no-op without one.
func NoteEgressRefusals(ctx context.Context, rs ...LedgerEgressRefusal) {
	if len(rs) == 0 {
		return
	}
	c, ok := ctx.Value(egressRefusalsKey{}).(*EgressRefusals)
	if !ok || c == nil {
		return
	}
	c.mu.Lock()
	c.refs = append(c.refs, rs...)
	c.mu.Unlock()
}

// Refusals returns what was noted, in order; nil when nothing was (or c is nil).
func (c *EgressRefusals) Refusals() []LedgerEgressRefusal {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.refs) == 0 {
		return nil
	}
	return append([]LedgerEgressRefusal(nil), c.refs...)
}
