package stagedinputs

import (
	"context"
	"errors"

	"github.com/cambrian-sh/core/domain"
)

// PlatformStager is the platform scoring run's stager (ADR-0165 D5, I3;
// ADR-0157 D6.3; owner decision 2026-11-24, ENG-2708 option A). It is the
// only stager that stages entries carrying the platform-only mark, and only
// the ids it is handed as held-back data. Ordinary ledger inputs (the model
// artifacts) keep the Stager's refusal of a platform-only entry.
//
// It is its own type with its own method, not a mode of Stager, so that it
// cannot stand where a Stager is expected: pyrun's general runner takes a
// StageSnapshot stager, and this type has no StageSnapshot. Built only by
// the composition root for the platform scoring run (a call-site test in
// app/ enforces that).
type PlatformStager struct {
	s *Stager
}

// NewPlatform builds the platform scoring run's stager. ledger must be the
// enforced reader (never the raw store): held-back parts are still read
// under the caller's predicate. A nil ledger refuses construction, since
// the platform run stages nothing but ledger entries.
func NewPlatform(cfg Config, ledger domain.LedgerReader) (*PlatformStager, error) {
	if ledger == nil {
		return nil, errors.New("stagedinputs: the platform scoring run's stager needs the enforced ledger reader")
	}
	return &PlatformStager{s: New(cfg, ledger)}, nil
}

// Root is the directory per-run folders are created in.
func (p *PlatformStager) Root() string { return p.s.Root() }

// StagePlatformSnapshot stages a platform scoring run's inputs: kernel-written
// files, ordinary ledger ids (a platform-only one is refused, as everywhere)
// and the held-back ids, admitted although they carry the platform-only mark.
// Caps, links, folder layout and cleanup are StageSnapshot's.
func (p *PlatformStager) StagePlatformSnapshot(ctx context.Context, files []domain.SandboxedRunFile, ledgerIDs, heldBack []string) (domain.StagedCall, error) {
	return p.s.snapshot(ctx, files, ledgerIDs, heldBack)
}
