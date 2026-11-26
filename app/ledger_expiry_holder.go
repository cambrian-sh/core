package app

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ledgerExpiryHolder is KernelServices.RunLedgerExpiry: the raw ledger
// store's narrow dataset-entry expirer, late-bound like runLedgerHolder (the
// ledger is wired with the tool plane, after plugin Build). Unbound (ledger
// off, or before the tool plane) it refuses with ErrRunLedgerUnavailable.
type ledgerExpiryHolder struct {
	e atomic.Pointer[domain.LedgerDatasetExpirer]
}

func (h *ledgerExpiryHolder) bind(e domain.LedgerDatasetExpirer) {
	if e == nil {
		return
	}
	h.e.Store(&e)
}

func (h *ledgerExpiryHolder) ExpireDatasetEntries(ctx context.Context, ids []string, at time.Time) (int, error) {
	p := h.e.Load()
	if p == nil || *p == nil {
		return 0, domain.ErrRunLedgerUnavailable
	}
	return (*p).ExpireDatasetEntries(ctx, ids, at)
}

var _ domain.LedgerDatasetExpirer = (*ledgerExpiryHolder)(nil)
