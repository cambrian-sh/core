package app

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/internal/sandbox/egressproxy"
)

// CAMBR-DF94: the MCP handler the kernel builds watches the kernel's egress
// proxy, so a refused connection reaches the call's run-ledger entry; without
// a proxy it watches nothing (and holds no typed-nil watcher).
func TestNewMCPHandler_WatchesTheKernelsEgressProxy(t *testing.T) {
	broker := egressproxy.New(egressproxy.Options{})
	if err := broker.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(broker.Stop)
	h := newMCPHandler(nil, 0, broker)
	if got, ok := h.Egress.(*egressproxy.Broker); !ok || got != broker {
		t.Fatalf("the handler watches %#v, want the kernel's egress proxy", h.Egress)
	}
	if h := newMCPHandler(nil, 0, nil); h.Egress != nil {
		t.Fatalf("without a proxy the handler watches %#v", h.Egress)
	}
}
