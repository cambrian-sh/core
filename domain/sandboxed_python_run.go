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
	// RunBatch is the long-running mode (ADR-0164 D4 revision 3, for ADR-0165
	// D7 scoring workers): one contained process per worker key and declared
	// artifact set, kept up across batches. The batch is scored by the entry
	// point's score(rows) and its outputs validated like a one-shot run's. A
	// crash, a limit breach or an error in the batch returns no outputs for
	// it and the next batch is served by a restarted process; a request whose
	// artifact set is not the worker's current one restarts the worker, and
	// requests still queued for the replaced set are refused. Batches are not
	// computation records: the caller records what it scores.
	RunBatch(ctx context.Context, req SandboxedBatchRequest) (SandboxedBatchResult, error)
	// Environment names the environment runs execute in now: what a
	// computation stamp is keyed by (ADR-0164 D5). It changes exactly when a
	// result could change without the method, inputs or parameters changing:
	// a new base generation (interpreter or release lock), another platform,
	// another BLAS. err wraps ErrSandboxedRunRefused when no environment is
	// usable (building, broken, unavailable on this host).
	Environment(ctx context.Context) (SandboxedEnvironment, error)
}

// SandboxedEnvironment is the identity of the environment a run executes in
// (ADR-0164 D5: base environment generation + release-lock hash,
// platform/architecture + BLAS info).
type SandboxedEnvironment struct {
	// Generation is the base generation's full digest (pyenv: the digest of
	// everything it is built from).
	Generation string `json:"generation"`
	// ReleaseLock is the sha256 of the base release lock it installed.
	ReleaseLock string `json:"release_lock"`
	// Platform is the generation's platform and architecture
	// (e.g. "windows-x86_64").
	Platform string `json:"platform"`
	// BLAS is the BLAS the numeric libraries load at run time: library,
	// version and the CPU kernel it selected (e.g. "openblas 0.3.29 Haswell").
	BLAS string `json:"blas"`
	// DevelopmentOnly marks an environment built from a lock other than the
	// build's release lock: a development-only environment, where libraries
	// that never ship (AGPL, e.g. PM4Py, OpenModelica) may run (ADR-0175
	// D12). A computation stamped with it never reaches validated_for_purpose
	// and is never decision-grade.
	DevelopmentOnly bool `json:"development_only,omitempty"`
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
	// SandboxedRunPlatform is the platform scoring run (ADR-0165 D5): the
	// first-party tier, the only run that stages platform-only entries. It
	// runs only through PlatformScoringRun; Run and RunBatch refuse a
	// request that names it (ENG-2708).
	SandboxedRunPlatform SandboxedRunKind = "platform"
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
	// Artifacts are the run's declared artifact outputs (fitted pipelines,
	// model files, Parquet dataset parts): files the run writes into its
	// outputs folder beside outputs.json. Each becomes a run-ledger entry,
	// never JSON; an undeclared file, a declared one over the size cap or a
	// missing required one makes the run failed.
	Artifacts []SandboxedArtifactDecl
	// Provenance is the computation record the artifacts come from (ADR-0164
	// D5): carried on every artifact's ledger entry. Required when Artifacts
	// are declared.
	Provenance string
	// InputClassifications are the classifications of the kernel-written
	// Files (the fenced reads they came from); artifacts carry them forward
	// with those of the LedgerInputs, so an artifact is never easier to read
	// than what it was built from.
	InputClassifications [][]string
	// DerivedFrom are run-ledger entries the kernel-written Files were read
	// from (an exploratory run's staged inputs: the ledger records of the
	// caller's file reads). Artifacts carry them as derivation beside the
	// staged LedgerInputs, so they inherit those entries' classifications.
	DerivedFrom []string
	// CollectOutputs makes every file the run writes into its outputs folder
	// (besides outputs.json) an artifact without declaring it: exploratory
	// code cannot name its charts and tables ahead (ADR-0164 D6). Only for
	// SandboxedRunExploratory; Artifacts must then be empty. The per-artifact
	// size cap holds, and at most MaxCollectedOutputs files are kept.
	CollectOutputs bool
}

// MaxCollectedOutputs bounds the files a CollectOutputs run may leave; more is
// a failed run (artifacts).
const MaxCollectedOutputs = 20

// SandboxedArtifactDecl is one declared artifact output.
type SandboxedArtifactDecl struct {
	// Name is the file's path relative to the outputs folder (forward slashes).
	Name        string
	ContentType string
	Optional    bool
}

// SandboxedArtifact is one recorded artifact output.
type SandboxedArtifact struct {
	Name      string
	LedgerID  string
	SizeBytes int64
}

// SandboxedBatchRequest is one batch for a long-running worker.
type SandboxedBatchRequest struct {
	Kind  SandboxedRunKind
	Label string
	// Worker names the worker (e.g. "model:<id>"); ArtifactSet is the
	// version of what it serves. One process per worker key.
	Worker      string
	ArtifactSet SandboxedArtifactSet
	// Module / Script is the entry point; it must define score(rows) and
	// return a JSON object for the batch.
	Module string
	Script string
	// Rows is the batch: a JSON array.
	Rows json.RawMessage
	// Outputs is the declared schema of each batch's outputs.
	Outputs []SandboxedOutputField
	// Limits: WallClock is the per-batch limit, MemoryMB the worker's total;
	// both only lower the configured ones. CPUTime is not used (a worker's
	// CPU time accumulates over its life).
	Limits SandboxedRunLimits
}

// SandboxedArtifactSet is what a worker serves: staged once per process.
type SandboxedArtifactSet struct {
	// Version identifies the set (a model version); a different version is
	// a different worker process.
	Version      string
	Files        []SandboxedRunFile
	LedgerInputs []string
}

// SandboxedBatchResult is one batch's outcome.
type SandboxedBatchResult struct {
	Status      SandboxedRunStatus
	Cause       string
	Outputs     map[string]json.RawMessage
	Containment string
	// Restarted is true when this batch started a fresh worker process.
	Restarted bool
	Stderr    string
	QueueWait time.Duration
	Duration  time.Duration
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
	SandboxedCauseArtifacts   = "artifacts"
	// SandboxedCauseArtifactSetChanged: the request's worker now serves
	// another artifact set; it is restarting for that one.
	SandboxedCauseArtifactSetChanged = "artifact_set_changed"
	SandboxedCauseBatchError         = "batch_error"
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
	Stderr string
	// Stdout is the tail of the run's standard output (what exploratory code
	// prints is its answer).
	Stdout string
	// Artifacts are the recorded artifact outputs.
	Artifacts []SandboxedArtifact
	QueueWait time.Duration
	Duration  time.Duration
}

var (
	// ErrSandboxedRunRefused wraps the error of a run that never started.
	ErrSandboxedRunRefused = errors.New("sandboxed Python run refused")
	// ErrSandboxedRunFailed wraps the error of a run that started and failed.
	ErrSandboxedRunFailed = errors.New("sandboxed Python run failed")
)
