package pyrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// PlatformStager writes the platform scoring run's input snapshot
// (stagedinputs.PlatformStager). It is a different method from Stager's
// StageSnapshot on purpose: a platform stager cannot be passed as the general
// runner's Stager, so the general run can never stage platform-only entries.
type PlatformStager interface {
	StagePlatformSnapshot(ctx context.Context, files []domain.SandboxedRunFile, ledgerIDs, heldBack []string) (domain.StagedCall, error)
}

// PlatformRunner implements domain.PlatformScoringRun (ADR-0165 D5, I3;
// ADR-0157 D6.3; owner decision 2026-11-24, ENG-2708 option A) over a
// Runner: the same containment, limits, queue and output checks as a method
// run, at the first-party tier, with the platform stager instead of the
// general one. It declares no artifacts and collects no files: only the
// declared outputs (a score) leave the run.
type PlatformRunner struct {
	r      *Runner
	stager PlatformStager
}

var _ domain.PlatformScoringRun = (*PlatformRunner)(nil)

// NewPlatform builds the platform scoring run over r. Both are required
// constructor arguments (AGENTS.md §2.3).
func NewPlatform(r *Runner, stager PlatformStager) (*PlatformRunner, error) {
	switch {
	case r == nil:
		return nil, errors.New("pyrun: the platform scoring run needs the sandboxed runner")
	case stager == nil:
		return nil, errors.New("pyrun: the platform scoring run needs the platform stager")
	}
	return &PlatformRunner{r: r, stager: stager}, nil
}

// validatePlatform refuses a malformed platform request before anything is
// queued, and maps it to the run request the runner executes.
func validatePlatform(req domain.PlatformScoringRequest) (domain.SandboxedRunRequest, error) {
	switch {
	case req.Module == "":
		return domain.SandboxedRunRequest{}, errors.New("a platform scoring run names its entry point module")
	case len(req.ModelArtifacts) == 0:
		return domain.SandboxedRunRequest{}, errors.New("a platform scoring run names the model's artifacts")
	case len(req.HeldBack) == 0:
		return domain.SandboxedRunRequest{}, errors.New("a platform scoring run names the held-back parts it scores on")
	}
	held := map[string]bool{}
	for _, id := range req.HeldBack {
		if !domain.IsLedgerID(id) {
			return domain.SandboxedRunRequest{}, fmt.Errorf("held-back input %q is not a run-ledger id", id)
		}
		held[id] = true
	}
	named := map[string]bool{}
	for _, id := range req.ModelArtifacts {
		if !domain.IsLedgerID(id) {
			return domain.SandboxedRunRequest{}, fmt.Errorf("model artifact %q is not a run-ledger id", id)
		}
		if held[id] {
			return domain.SandboxedRunRequest{}, fmt.Errorf("%s is named both as a model artifact and as held-back data", id)
		}
		named[id] = true
	}
	// Training parts are ordinary ledger inputs: the stager refuses a
	// platform-only one, so held-back data never passes as training rows.
	for _, id := range req.TrainingParts {
		if !domain.IsLedgerID(id) {
			return domain.SandboxedRunRequest{}, fmt.Errorf("training part %q is not a run-ledger id", id)
		}
		if held[id] || named[id] {
			return domain.SandboxedRunRequest{}, fmt.Errorf("%s is named as a training part and as a model artifact or held-back data", id)
		}
		named[id] = true
	}
	run := domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunPlatform, Label: req.Label, Module: req.Module,
		LedgerInputs: append(append([]string(nil), req.ModelArtifacts...), req.TrainingParts...), Parameters: req.Parameters,
		Outputs: req.Outputs, Limits: req.Limits,
	}
	if err := validateBody(run); err != nil {
		return domain.SandboxedRunRequest{}, err
	}
	return run, nil
}

// Score implements domain.PlatformScoringRun.
func (p *PlatformRunner) Score(ctx context.Context, req domain.PlatformScoringRequest) (domain.SandboxedRunResult, error) {
	var res domain.SandboxedRunResult
	run, err := validatePlatform(req)
	if err != nil {
		return refused(res, domain.SandboxedCauseInvalid, err)
	}
	heldBack := append([]string(nil), req.HeldBack...)
	stage := func(ctx context.Context, files []domain.SandboxedRunFile, ledgerIDs []string) (domain.StagedCall, error) {
		return p.stager.StagePlatformSnapshot(ctx, files, ledgerIDs, heldBack)
	}
	queued := time.Now()
	if cause, err := p.r.acquire(ctx); err != nil {
		return refused(res, cause, err)
	}
	res.QueueWait = time.Since(queued)
	defer p.r.release()
	start := time.Now()
	res, err = p.r.run(ctx, run, res, stage)
	res.Duration = time.Since(start)
	slog.Info("platform scoring run", "event", "platform_scoring_run", "label", req.Label, "module", req.Module,
		"held_back", len(heldBack), "status", res.Status, "cause", res.Cause, "duration", res.Duration,
		"error_tail", domain.SandboxedErrorTail(res.Stderr)) // ENG-3252
	return res, err
}

// UnavailablePlatform is the platform scoring run of a kernel that could not
// compose one: every request is refused with the reason.
func UnavailablePlatform(reason error) domain.PlatformScoringRun { return unavailablePlatform{reason} }

type unavailablePlatform struct{ err error }

func (u unavailablePlatform) Score(context.Context, domain.PlatformScoringRequest) (domain.SandboxedRunResult, error) {
	return refused(domain.SandboxedRunResult{}, domain.SandboxedCauseUnavailable, u.err)
}
