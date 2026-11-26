package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

type expirerFake struct{ ids []string }

func (f *expirerFake) ExpireDatasetEntries(_ context.Context, ids []string, _ time.Time) (int, error) {
	f.ids = append(f.ids, ids...)
	return len(ids), nil
}

// ADR-0180 D6: KernelServices.RunLedgerExpiry refuses until the ledger is
// bound, then expires through the store's expirer.
func TestLedgerExpiryHolder_RefusesUnboundThenExpires(t *testing.T) {
	var h ledgerExpiryHolder
	if _, err := h.ExpireDatasetEntries(context.Background(), []string{"led_a"}, time.Now()); !errors.Is(err, domain.ErrRunLedgerUnavailable) {
		t.Fatalf("unbound: %v", err)
	}
	f := &expirerFake{}
	h.bind(f)
	if n, err := h.ExpireDatasetEntries(context.Background(), []string{"led_a"}, time.Now()); err != nil || n != 1 || f.ids[0] != "led_a" {
		t.Fatalf("bound: %d %v %v", n, err, f.ids)
	}
}
