package domain

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// SandboxedPythonRun is the ONE way the kernel runs Python analysis code
// (ADR-0164 D4, owner decision 2026-11-20; amends ADR-0157 D5.4/D6.1): an entry
// point, a staged input folder and limits in, typed outputs back. Decision-grade
// methods (premium, labelled with their method and validation status) and the
// agents' exploratory code (labelled exploratory) both run through it.
//
// Every run is offline, at a kernel-only tier whose on_unavailable is refuse
// (a host that cannot enforce the containment refuses the run and starts
// nothing), under per-run CPU-time, wall-clock and memory limits from the
// kernel's execution.methods block, behind a bounded per-host queue. Inputs
// reach the run only as a snapshot the kernel writes into a fresh folder; the
// folder and the run's working directory are deleted after every run. The run
// never reaches the database, the substrate or the network.
//
// Implemented by internal/pyrun, composed in app/ and handed to plugins as
// app.KernelServices.SandboxedPythonRun.
type SandboxedPythonRun interface {
	// Run runs one request to completion. The result always carries a status;
	// err is non-nil exactly when the status is not succeeded, and wraps
	// ErrSandboxedRunRefused (nothing was started) or ErrSandboxedRunFailed (the
	// run started and did not succeed). ctx bounds the queue wait and the run:
	// a cancelled ctx kills the run's process tree.
	Run(ctx context.Context, req SandboxedRunRequest) (SandboxedRunResult, error)
}

// SandboxedRunKind says what is running, and so at which tier (ADR-0164 D6).
type SandboxedRunKind string

const (
	// SandboxedRunMethod is a declared library method (decision-grade once
	// validated): the first-party kernel-only tier.
	SandboxedRunMethod SandboxedRunKind = "method"
	// SandboxedRunExploratory is agent-written analysis code: the third-party
	// tier, in its own launch; its outputs are never decision-grade.
	SandboxedRunExploratory SandboxedRunKind = "exploratory"
)

// SandboxedRunRequest is one run.
type SandboxedRunRequest struct {
	Kind SandboxedRunKind
	// Label names the run in logs and results: "method:<id>@<version>" for a
	// method, a short description for exploratory code.
	Label string
	// Module is a module of the managed environment run as `python -m Module`
	// (a method's entry point). Exactly one of Module and Script is set.
	Module string
	// Script is Python source the kernel writes into the run's working
	// directory and runs (exploratory code).
	Script string
	// Files are kernel-written snapshot files: data the caller already read
	// through an access fence (ADR-0161 series and as-of reads, an A5 dataset
	// manifest). Names are single path segments.
	Files []SandboxedRunFile
	// LedgerInputs are run-ledger ids staged under ctx's read predicate
	// through the enforced ledger reader (forbidden = absent: the whole run is
	// refused).
	LedgerInputs []string
	// Parameters are written as parameters.json beside the inputs ("{}" when
	// empty).
	Parameters json.RawMessage
	// Outputs is the declared output schema: the run's outputs.json must be a
	// JSON object carrying every non-optional field with its declared type,
	// and nothing undeclared. A violation is a failed run.
	Outputs []SandboxedOutputField
	// Limits lower the configured per-run limits for this run; a zero field
	// keeps the configured value, and a larger one is clamped to it.
	Limits SandboxedRunLimits
}

// SandboxedRunFile is one staged input file.
type SandboxedRunFile struct {
	Name string
	Data []byte
}

// SandboxedOutputType is a declared output field's JSON type.
type SandboxedOutputType string

const (
	SandboxedOutputNumber  SandboxedOutputType = "number"
	SandboxedOutputInteger SandboxedOutputType = "integer"
	SandboxedOutputString  SandboxedOutputType = "string"
	SandboxedOutputBoolean SandboxedOutputType = "boolean"
	SandboxedOutputArray   SandboxedOutputType = "array"
	SandboxedOutputObject  SandboxedOutputType = "object"
)

// SandboxedOutputField is one declared output.
type SandboxedOutputField struct {
	Name     string
	Type     SandboxedOutputType
	Optional bool
}

// SandboxedRunLimits are a run's resource limits.
type SandboxedRunLimits struct {
	CPUTime   time.Duration
	WallClock time.Duration
	MemoryMB  int
}

// SandboxedRunStatus is a run's outcome.
type SandboxedRunStatus string

const (
	SandboxedRunSucceeded SandboxedRunStatus = "succeeded"
	// SandboxedRunFailed: the run started and did not produce valid outputs
	// (crash, non-zero exit, a limit, a schema violation). Never cached
	// (ADR-0164 D5).
	SandboxedRunFailed SandboxedRunStatus = "failed"
	// SandboxedRunRefused: nothing was started (the host cannot enforce the
	// containment, the environment is not ready, the queue is full, an input
	// is over its cap or not readable by the caller, the request is invalid).
	SandboxedRunRefused SandboxedRunStatus = "refused"
)

// Causes a failed or refused run names (SandboxedRunResult.Cause starts with
// one of them; a non-zero exit is "exit <code>", a schema violation
// "schema: <field>: <why>").
const (
	SandboxedCauseCPUTime     = "cpu_time"
	SandboxedCauseWallClock   = "wall_clock"
	SandboxedCauseMemory      = "memory"
	SandboxedCauseProcesses   = "processes"
	SandboxedCauseScratch     = "scratch_quota"
	SandboxedCauseKilled      = "killed"
	SandboxedCauseCancelled   = "cancelled" // the caller gave up while the run was queued
	SandboxedCauseSchema      = "schema"
	SandboxedCauseNoOutputs   = "no_outputs"
	SandboxedCauseUnavailable = "unavailable"
	SandboxedCauseUnenforced  = "unenforceable"
	SandboxedCauseQueueFull   = "queue_full"
	SandboxedCauseInputs      = "inputs"
	SandboxedCauseInvalid     = "invalid_request"
)

// SandboxedRunResult is a run's outcome.
type SandboxedRunResult struct {
	Status SandboxedRunStatus
	// Cause says why a run failed or was refused ("" when it succeeded).
	Cause string
	// Outputs are the validated typed outputs, by declared name.
	Outputs map[string]json.RawMessage
	// Containment is the sandbox's one-line report of what enforced the run.
	Containment string
	// NetworkAttempts are the connection attempts the run made (each failed:
	// the run is offline), as the interpreter's audit hook reported them.
	NetworkAttempts []string
	// Stderr is the tail of the run's standard error.
	Stderr    string
	QueueWait time.Duration
	Duration  time.Duration
}

var (
	// ErrSandboxedRunRefused wraps the error of a run that never started.
	ErrSandboxedRunRefused = errors.New("sandboxed Python run refused")
	// ErrSandboxedRunFailed wraps the error of a run that started and failed.
	ErrSandboxedRunFailed = errors.New("sandboxed Python run failed")
)
