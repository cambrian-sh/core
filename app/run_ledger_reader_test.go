package app

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0180 D4: KernelServices.RunLedgerReader is the methods stager's
// late-bound enforced reader: it refuses until the ledger is bound, then
// reads through the bound reader.
func TestRunLedgerReader_RefusesUnboundThenReadsThroughTheBoundReader(t *testing.T) {
	var h ledgerReaderHolder
	var r domain.LedgerReader = &h
	if _, err := r.Get(context.Background(), "led_p"); !errors.Is(err, domain.ErrRunLedgerUnavailable) {
		t.Fatalf("unbound: %v", err)
	}
	h.bind(linkFake{body: []byte("PAR1")})
	e, err := r.Get(context.Background(), "led_p")
	if err != nil || e == nil || string(e.Body) != "PAR1" {
		t.Fatalf("bound: %+v %v", e, err)
	}
}

// The plugin services hand plugins that same holder, never the raw store.
func TestRunLedgerReader_IsTheEnforcedHolderInPluginServices(t *testing.T) {
	src, err := os.ReadFile("boot_plugins.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "RunLedgerReader: b.methodsLedger,") {
		t.Fatal("KernelServices.RunLedgerReader is not bound to the enforced methods-ledger holder")
	}
}
