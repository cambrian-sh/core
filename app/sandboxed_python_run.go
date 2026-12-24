package app

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/pyrun"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// sandboxedRun is the sandboxed Python run plus its shutdown.
type sandboxedRun = kernel.SandboxedRun

// newSandboxedPythonRun is the kernel's sandboxed Python run (ADR-0164 D4) over
// the managed env's gate; kernel.NewSandboxedPythonRun composes it.
func newSandboxedPythonRun(cfg *config.Config, env pythonEnvGate, ledger domain.LedgerReader, artifacts domain.LedgerWriter, pluginModules []string) sandboxedRun {
	return kernel.NewSandboxedPythonRun(cfg, env, ledger, artifacts, pluginModules)
}

// newPlatformScoringRun composes the platform scoring run (ADR-0165 D5, I3;
// ADR-0157 D6.3; owner decision 2026-11-24, ENG-2708 option A) —
// KernelServices.PlatformScoringRun — over the sandboxed run's runner, with
// its own stager: the only one that stages platform-only entries, and only
// the held-back ids of a platform request. ledger is the same late-bound
// ENFORCED reader the general stager reads through. Never nil: when the
// sandboxed run could not be composed, every request is refused with the
// reason.
//
// This is the one place the platform stager and the platform runner are
// built; TestPlatformScoringRunCallSites keeps it that way.
func newPlatformScoringRun(cfg *config.Config, run sandboxedRun, ledger domain.LedgerReader) domain.PlatformScoringRun {
	r, ok := run.(*pyrun.Runner)
	if !ok {
		return pyrun.UnavailablePlatform(errors.New("the sandboxed Python run is unavailable on this kernel"))
	}
	m := cfg.Execution.Methods.WithDefaults()
	stager, err := stagedinputs.NewPlatform(kernel.MethodsStagerConfig(cfg, m), ledger)
	if err != nil {
		slog.Error("ADR-0165 D5: platform scoring run unavailable; every score is refused", "err", err)
		return pyrun.UnavailablePlatform(err)
	}
	p, err := pyrun.NewPlatform(r, stager)
	if err != nil {
		slog.Error("ADR-0165 D5: platform scoring run unavailable; every score is refused", "err", err)
		return pyrun.UnavailablePlatform(err)
	}
	slog.Info("ADR-0165 D5: platform scoring run composed (the only run that stages held-back data; first-party tier)")
	return p
}

// ledgerReaderHolder is the methods stager's run-ledger reader, late-bound
// like runLedgerHolder: the ledger is wired with the tool plane, after plugin
// Build. Bound to the ENFORCED reader (authz.EnforcingLedger), never the raw
// store; unbound (ledger off, or before the tool plane), a ledger-id input is
// refused.
type ledgerReaderHolder struct {
	r atomic.Pointer[domain.LedgerReader]
}

func (h *ledgerReaderHolder) bind(r domain.LedgerReader) {
	if r == nil {
		return
	}
	h.r.Store(&r)
}

func (h *ledgerReaderHolder) Get(ctx context.Context, id string) (*domain.LedgerEntry, error) {
	p := h.r.Load()
	if p == nil || *p == nil {
		return nil, domain.ErrRunLedgerUnavailable
	}
	return (*p).Get(ctx, id)
}

func (h *ledgerReaderHolder) Find(ctx context.Context, q domain.LedgerQuery) ([]domain.LedgerEntry, error) {
	p := h.r.Load()
	if p == nil || *p == nil {
		return nil, domain.ErrRunLedgerUnavailable
	}
	return (*p).Find(ctx, q)
}

// GetMeta and LinkBody pass link staging (ADR-0165 D2) through to the bound
// enforced reader; one that cannot link answers ErrLedgerLinkUnsupported and the
// stager falls back to a copy within its byte cap.
func (h *ledgerReaderHolder) GetMeta(ctx context.Context, id string) (*domain.LedgerEntry, error) {
	p := h.r.Load()
	if p == nil || *p == nil {
		return nil, domain.ErrRunLedgerUnavailable
	}
	if lk, ok := (*p).(domain.LedgerBodyLinker); ok {
		return lk.GetMeta(ctx, id)
	}
	e, err := (*p).Get(ctx, id)
	if e != nil {
		e.Body = nil
	}
	return e, err
}

func (h *ledgerReaderHolder) LinkBody(ctx context.Context, id, dst string) (*domain.LedgerEntry, error) {
	p := h.r.Load()
	if p == nil || *p == nil {
		return nil, domain.ErrRunLedgerUnavailable
	}
	if lk, ok := (*p).(domain.LedgerBodyLinker); ok {
		return lk.LinkBody(ctx, id, dst)
	}
	return nil, domain.ErrLedgerLinkUnsupported
}

var (
	_ domain.LedgerReader     = (*ledgerReaderHolder)(nil)
	_ domain.LedgerBodyLinker = (*ledgerReaderHolder)(nil)
)
