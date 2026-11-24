package domain

import (
	"context"
	"encoding/json"
)

// PlatformScoringRun is the platform scoring run (ADR-0165 D5, I3, X2;
// ADR-0157 D6.3 as amended by A3). It is the only run that may stage
// held-back evaluation data: ledger entries carrying the platform-only mark
// (LedgerTagPlatformOnly). Every other sandboxed run refuses those entries,
// because an agent can parameterise it.
//
// It is a separate port, not a kind value on SandboxedRunRequest (owner
// decision 2026-11-24, ENG-2708 option A). The kernel tells the platform run
// apart by which port is called, never by a value a caller sets. Rejected:
// a platform kind authorised by the principal on ctx (B: a ctx value any
// plugin path can set) and a kind plus an injected capability token (C: a
// token mechanism the ADRs never named, on the shared port).
//
// The run is the same contained run as SandboxedPythonRun.Run: offline, at
// the first-party kernel-only tier, refuse if the host cannot enforce it,
// under execution.methods' limits and queue, inputs only as a staged
// snapshot that is deleted after the run. It writes no artifacts and
// collects no outputs besides the declared ones: a score leaves, never
// rows.
//
// Composed by app/ over internal/pyrun with its own stager
// (stagedinputs.NewPlatform) and handed to plugins as
// app.KernelServices.PlatformScoringRun. Only premium's platform scoring
// run holds it; a call-site test in each repo enforces that. No agent tool
// reaches this port: an agent asks for a score through the platform scoring
// run, which picks the held-back parts and the scoring definition itself
// (the agent chooses only the model artifact).
type PlatformScoringRun interface {
	// Score runs one platform scoring request to completion. The result and
	// error follow SandboxedPythonRun.Run: err is non-nil exactly when the
	// status is not succeeded and wraps ErrSandboxedRunRefused or
	// ErrSandboxedRunFailed.
	Score(ctx context.Context, req PlatformScoringRequest) (SandboxedRunResult, error)
}

// PlatformScoringRequest is one platform scoring run.
type PlatformScoringRequest struct {
	// Label names the run in logs and results.
	Label string
	// Module is the scoring entry point, a module of the managed environment
	// or a plugin's module folder, run as `python -m Module`. The caller is
	// trusted platform code; there is no script form.
	Module string
	// ModelArtifacts are the run-ledger entries of the model being scored.
	// They are staged under ctx's read predicate like any ledger input, and
	// a platform-only entry among them is refused: the model is what the
	// agent names, and held-back data never passes as a model (X2).
	ModelArtifacts []string
	// HeldBack are the run-ledger entries of the held-back evaluation parts.
	// They are staged under ctx's read predicate, and they are the only
	// inputs anywhere in the kernel that may carry the platform-only mark.
	HeldBack []string
	// TrainingParts (optional) are the run-ledger entries of the snapshot's
	// open parts: the rows the platform fits the task's baselines on before
	// scoring them beside the model on the held-back rows (ADR-0165 U8, D6
	// revision 7; ENG-2859). They are ordinary ledger inputs, staged under
	// ctx's read predicate, and a platform-only entry among them is refused
	// like a model artifact. Each input is staged as <ledger id>.<ext>, so
	// the run tells them from the held-back parts by id.
	TrainingParts []string
	// Parameters are written as parameters.json beside the inputs: the
	// scoring definition the platform took from the study, never from the
	// agent.
	Parameters json.RawMessage
	// Outputs is the declared output schema, validated as for Run.
	Outputs []SandboxedOutputField
	// Limits lower the configured per-run limits, as for Run.
	Limits SandboxedRunLimits
}
