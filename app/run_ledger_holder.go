package app

import (
	"context"
	"sync/atomic"

	"github.com/cambrian-sh/core/domain"
)

// runLedgerHolder is KernelServices.RunLedger (ADR-0163 D8, M2-T8): the run
// ledger's classifying writer, late-bound because the ledger is wired with the
// tool plane, after plugin Build. A plugin holds the holder from Build and
// records at run time, by when it is bound — or, with the ledger off, refused
// with domain.ErrRunLedgerUnavailable rather than dropped.
type runLedgerHolder struct {
	w atomic.Pointer[domain.LedgerWriter]
}

// bind installs the kernel's ledger writer; nil leaves the holder refusing.
func (h *runLedgerHolder) bind(w domain.LedgerWriter) {
	if w == nil {
		return
	}
	h.w.Store(&w)
}

// Record implements domain.LedgerWriter.
func (h *runLedgerHolder) Record(ctx context.Context, rec domain.LedgerRecord) (domain.LedgerEntry, error) {
	p := h.w.Load()
	if p == nil || *p == nil {
		return domain.LedgerEntry{}, domain.ErrRunLedgerUnavailable
	}
	return (*p).Record(ctx, rec)
}

var _ domain.LedgerWriter = (*runLedgerHolder)(nil)

// objectModelValuesOrDefault is the registered model-value source, else the
// OSS default that answers none (ADR-0165 D13).
func objectModelValuesOrDefault(v domain.ObjectModelValueSource) domain.ObjectModelValueSource {
	if v == nil {
		return domain.NoObjectModelValues{}
	}
	return v
}

// ruleEvaluatorOrDefault is KernelServices.RuleEvaluator: the registered
// evaluator, else the OSS default that fails closed (ADR-0163 D10).
func ruleEvaluatorOrDefault(ev domain.RuleEvaluator) domain.RuleEvaluator {
	if ev == nil {
		return domain.FailClosedRuleEvaluator{}
	}
	return ev
}
