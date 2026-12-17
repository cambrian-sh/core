// Package pyrun is the kernel's one sandboxed Python run (ADR-0164 D4; the port
// is domain.SandboxedPythonRun). It runs nothing of its own: it composes the
// pieces that already exist —
//
//   - the kernel-managed Python environment (internal/pyenv, ADR-0157 D7): the
//     interpreter of the current base generation, shown read-only to the run;
//   - the tiered sandbox (internal/sandbox, ADR-0139 D8 / ADR-0157 D1-D3): every
//     run is an agent-style launch (sandbox.StartCmd) at a kernel-only tier —
//     network denied, writes confined to the run's own working directory, the
//     kernel's state hidden — whose on_unavailable is refuse, so a host that
//     cannot enforce a wanted control refuses the run and starts nothing;
//   - the staged inputs (internal/stagedinputs): the run sees its inputs only as
//     a snapshot the kernel wrote into a fresh folder, shown read-only.
//
// What it adds is what a one-shot analysis run needs on top: per-run CPU-time,
// wall-clock and memory limits (execution.methods), a bounded per-host queue
// so the memory limits hold, thread counts pinned to 1, the run's folders
// deleted afterwards, and outputs validated against the declared schema.
//
// The run protocol (stable for the methods package and exploratory code): the
// interpreter starts a small bootstrap that installs an audit hook reporting
// every connection attempt on stderr (the attempt itself fails: the run is
// offline) and then runs the entry point. The entry point finds its inputs in
// the folder named by CAMBRIAN_INPUTS (parameters in parameters.json there,
// the requested-input → file map in inputs.json beside the run) and writes its
// typed outputs as one JSON object to $CAMBRIAN_OUTPUTS/outputs.json.
package pyrun

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/procenv"
	"github.com/cambrian-sh/core/internal/pyenv"
	"github.com/cambrian-sh/core/internal/sandbox"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// Environment variables a run sees (the protocol above).
const (
	EnvRunDir  = "CAMBRIAN_RUN_DIR" // the run's own folder: run.json, main.py, inputs.json
	EnvOutputs = "CAMBRIAN_OUTPUTS" // where outputs.json (and later artifacts) go
	EnvInputs  = "CAMBRIAN_INPUTS"  // the staged inputs folder (read-only); set by the bootstrap
	// OutputsFile is the typed outputs' file name in the outputs folder.
	OutputsFile = "outputs.json"
	// ParametersFile is the parameters' file name in the inputs folder.
	ParametersFile = "parameters.json"
	// NetworkAttemptPrefix starts every stderr line the bootstrap's audit hook
	// writes for a connection attempt.
	NetworkAttemptPrefix = "cambrian-sandbox: network attempt: "
)

// runDirName / outDirName are the run's folders inside its working directory.
const (
	runDirName = "run"
	outDirName = "out"
)

// pinnedEnv are set on every run: one thread per numeric library, so a run's
// result does not depend on the host's core count (ADR-0164 D5, R2) and the
// per-run CPU limit is the run's alone; a fixed hash seed; no user site, no
// bytecode written next to the read-only environment.
var pinnedEnv = map[string]string{
	"OPENBLAS_NUM_THREADS":    "1",
	"OMP_NUM_THREADS":         "1",
	"MKL_NUM_THREADS":         "1",
	"NUMEXPR_NUM_THREADS":     "1",
	"VECLIB_MAXIMUM_THREADS":  "1",
	"PYTHONHASHSEED":          "0",
	"PYTHONNOUSERSITE":        "1",
	"PYTHONDONTWRITEBYTECODE": "1",
	"PYTHONIOENCODING":        "utf-8",
	"PYTHONUTF8":              "1",
}

// bootstrap is what the interpreter runs (python -s -P -B -c bootstrap). It
// reports connection attempts through an audit hook (PEP 578) before any user
// code runs, then runs the entry point named in run.json. -I is not used
// because it ignores PYTHONHASHSEED; the environment is the kernel's own
// allowlist, so -E buys nothing, and -s -P keep the user site and the working
// directory off sys.path.
const bootstrap = `import json, os, runpy, sys
def _cambrian_audit(ev, args):
    if ev in ("socket.connect", "socket.sendto", "socket.getaddrinfo"):
        try:
            sys.stderr.write("` + NetworkAttemptPrefix + `%s %r\n" % (ev, args[1:] if ev != "socket.getaddrinfo" else args[:2]))
            sys.stderr.flush()
        except Exception:
            pass
sys.addaudithook(_cambrian_audit)
_d = os.environ["` + EnvRunDir + `"]
with open(os.path.join(_d, "run.json"), encoding="utf-8") as _f:
    _r = json.load(_f)
os.environ["` + EnvInputs + `"] = _r["inputs"]
for _p in _r.get("paths") or []:
    sys.path.append(_p)
if _r.get("mode") == "worker":
    _proto = os.fdopen(os.dup(1), "w", encoding="utf-8")
    os.dup2(2, 1)
    sys.stdout = sys.stderr
    if _r.get("module"):
        _ns = runpy.run_module(_r["module"], run_name="cambrian_worker")
    else:
        _ns = runpy.run_path(os.path.join(_d, "main.py"), run_name="cambrian_worker")
    _score = _ns["score"]
    _proto.write(json.dumps({"ready": True}) + "\n")
    _proto.flush()
    for _line in sys.stdin:
        if not _line.strip():
            continue
        _q = json.loads(_line)
        try:
            _a = {"id": _q["id"], "outputs": _score(_q["rows"])}
        except Exception as _e:
            _a = {"id": _q["id"], "error": "%s: %s" % (type(_e).__name__, _e)}
        _proto.write(json.dumps(_a) + "\n")
        _proto.flush()
elif _r.get("module"):
    sys.argv = [_r["module"]]
    runpy.run_module(_r["module"], run_name="__main__", alter_sys=True)
else:
    _p = os.path.join(_d, "main.py")
    sys.argv = [_p]
    runpy.run_path(_p, run_name="__main__")
`

// InterpreterSource is the managed environment's interpreter (the kernel's
// pyenv gate; refuses while the environment is building or broken).
type InterpreterSource interface {
	Interpreter() (pyenv.Interpreter, error)
}

// Stager writes a run's input snapshot (stagedinputs.Stager.StageSnapshot).
type Stager interface {
	StageSnapshot(ctx context.Context, files []domain.SandboxedRunFile, ledgerIDs []string) (domain.StagedCall, error)
}

// Options is what New needs. Policy, Python and Stager are required.
type Options struct {
	// Policy is the run's sandbox policy: its first-party tier runs methods,
	// its third-party tier exploratory code. Both must deny the network,
	// confine writes and refuse when a wanted control is unavailable — New
	// refuses a policy that does not (the containment is not optional).
	Policy *sandbox.Policy
	Python InterpreterSource
	Stager Stager
	// Limits are the configured per-run limits (all required, > 0).
	Limits domain.SandboxedRunLimits
	// MaxConcurrent runs at once on this host (>= 1); MaxQueued more may wait
	// (>= 0); beyond that a run is refused queue_full.
	MaxConcurrent int
	MaxQueued     int
	// MaxOutputBytes caps outputs.json (> 0).
	MaxOutputBytes int64
	// ExtraReadPaths are shown read-only to every run besides the
	// interpreter's home (a test's stand-in interpreter).
	ExtraReadPaths []string
	// ModulePaths are read-only folders of Python packages (execution.methods.
	// module_paths plus plugin-registered ones, ENG-2586): each is shown
	// read-only to every run and appended to its sys.path after the managed
	// environment's packages. Each must be an existing absolute folder; New
	// refuses one that is not, rather than run without it.
	ModulePaths []string
	// Ledger records declared artifact outputs (the run ledger's classifying
	// writer; a late-bound holder in the kernel). nil ⇒ a run that writes an
	// artifact fails, naming the missing ledger.
	Ledger domain.LedgerWriter
	// MaxArtifactBytes caps one artifact output (> 0).
	MaxArtifactBytes int64
	// WorkerBatchWallClock is a long-running worker's per-batch wall-clock
	// limit and WorkerIdle how long an idle worker keeps its slot (both > 0).
	WorkerBatchWallClock time.Duration
	WorkerIdle           time.Duration
	// ReleaseLockSHA256 is the sha256 of the build's release base lock
	// (ADR-0175 D12): an environment whose installed lock differs is
	// development-only (SandboxedEnvironment.DevelopmentOnly). "" marks no
	// environment development-only.
	ReleaseLockSHA256 string
}

// Runner implements domain.SandboxedPythonRun.
type Runner struct {
	o     Options
	slots chan struct{}
	// waiting counts runs admitted to the queue and not yet holding a slot.
	waiting atomic.Int64
	// running counts runs holding a slot; peak is its high-water mark (status
	// and tests).
	running, peak atomic.Int64

	// workers are the long-running workers by key (worker.go).
	workersMu sync.Mutex
	workers   map[string]*worker
	closed    bool

	// blas caches the BLAS probe per base generation (environment.go).
	envMu sync.Mutex
	blas  map[string]string
}

var _ domain.SandboxedPythonRun = (*Runner)(nil)

// New builds the runner. Every dependency is a required constructor argument
// (AGENTS.md §2.3): no runner exists without its containment.
func New(o Options) (*Runner, error) {
	switch {
	case o.Policy == nil:
		return nil, errors.New("pyrun: no sandbox policy")
	case o.Python == nil:
		return nil, errors.New("pyrun: no Python environment")
	case o.Stager == nil:
		return nil, errors.New("pyrun: no input stager")
	case o.Policy.Disabled:
		return nil, errors.New("pyrun: the sandbox policy is disabled; a sandboxed run is never uncontained")
	case o.Limits.CPUTime <= 0 || o.Limits.WallClock <= 0 || o.Limits.MemoryMB <= 0:
		return nil, fmt.Errorf("pyrun: per-run limits must all be set (cpu %s, wall %s, memory %d MiB)",
			o.Limits.CPUTime, o.Limits.WallClock, o.Limits.MemoryMB)
	case o.MaxConcurrent < 1 || o.MaxQueued < 0:
		return nil, fmt.Errorf("pyrun: max_concurrent must be >= 1 and max_queued >= 0 (got %d, %d)", o.MaxConcurrent, o.MaxQueued)
	case o.MaxOutputBytes <= 0:
		return nil, errors.New("pyrun: max_output_bytes must be > 0")
	case o.MaxArtifactBytes <= 0:
		return nil, errors.New("pyrun: max_artifact_bytes must be > 0")
	case o.WorkerBatchWallClock <= 0 || o.WorkerIdle <= 0:
		return nil, errors.New("pyrun: the worker batch wall-clock and idle limits must be > 0")
	}
	for _, p := range o.ModulePaths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("pyrun: module path %q is not absolute", p)
		}
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("pyrun: module path %q is not an existing folder (%v)", p, err)
		}
	}
	for _, t := range []sandbox.Tier{sandbox.TierFirstParty, sandbox.TierThirdParty} {
		tp, ok := o.Policy.Tiers[t]
		if !ok || !tp.DenyNetwork || !tp.ConfineFS || tp.OnUnavailable != sandbox.OnUnavailableRefuse {
			return nil, fmt.Errorf("pyrun: tier %s must deny the network, confine writes and refuse when a control is unavailable (ADR-0164 D4)", t)
		}
	}
	return &Runner{o: o, slots: make(chan struct{}, o.MaxConcurrent), workers: map[string]*worker{}}, nil
}

// Peak is the largest number of runs that held a slot at once.
func (r *Runner) Peak() int { return int(r.peak.Load()) }

var moduleName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)

// validate refuses a malformed request before anything is queued.
func validate(req domain.SandboxedRunRequest) error {
	if req.Kind == domain.SandboxedRunPlatform {
		// ADR-0165 D5 (ENG-2708): the platform run has its own port; a request
		// through the general run never becomes one.
		return fmt.Errorf("kind %q runs only through the platform scoring run (domain.PlatformScoringRun)", req.Kind)
	}
	if req.Kind != domain.SandboxedRunMethod && req.Kind != domain.SandboxedRunExploratory {
		return fmt.Errorf("kind %q is neither %q nor %q", req.Kind, domain.SandboxedRunMethod, domain.SandboxedRunExploratory)
	}
	return validateBody(req)
}

// validateBody checks everything but the kind (shared with the platform
// scoring run, platform.go).
func validateBody(req domain.SandboxedRunRequest) error {
	if (req.Module == "") == (req.Script == "") {
		return errors.New("exactly one of module and script must be set")
	}
	if req.Module != "" && !moduleName.MatchString(req.Module) {
		return fmt.Errorf("module %q is not a dotted Python module name", req.Module)
	}
	seen := map[string]bool{}
	for _, f := range req.Outputs {
		if f.Name == "" || seen[f.Name] {
			return fmt.Errorf("output %q is empty or declared twice", f.Name)
		}
		seen[f.Name] = true
		switch f.Type {
		case domain.SandboxedOutputNumber, domain.SandboxedOutputInteger, domain.SandboxedOutputString,
			domain.SandboxedOutputBoolean, domain.SandboxedOutputArray, domain.SandboxedOutputObject:
		default:
			return fmt.Errorf("output %q has unknown type %q", f.Name, f.Type)
		}
	}
	for _, f := range req.Files {
		if f.Name == ParametersFile {
			return fmt.Errorf("input file name %q is reserved for the parameters", ParametersFile)
		}
	}
	if len(req.Parameters) > 0 && !json.Valid(req.Parameters) {
		return errors.New("parameters are not valid JSON")
	}
	if err := validateArtifacts(req.Artifacts, req.Provenance); err != nil {
		return err
	}
	if req.CollectOutputs && (req.Kind != domain.SandboxedRunExploratory || len(req.Artifacts) > 0) {
		return errors.New("collect_outputs is only for exploratory code and excludes declared artifacts")
	}
	if req.Limits.CPUTime < 0 || req.Limits.WallClock < 0 || req.Limits.MemoryMB < 0 {
		return errors.New("limits must not be negative")
	}
	return nil
}

// limitsFor lowers the configured limits by the request's (never raises them).
func (r *Runner) limitsFor(req domain.SandboxedRunLimits) domain.SandboxedRunLimits {
	l := r.o.Limits
	if req.CPUTime > 0 && req.CPUTime < l.CPUTime {
		l.CPUTime = req.CPUTime
	}
	if req.WallClock > 0 && req.WallClock < l.WallClock {
		l.WallClock = req.WallClock
	}
	if req.MemoryMB > 0 && req.MemoryMB < l.MemoryMB {
		l.MemoryMB = req.MemoryMB
	}
	return l
}

func refused(res domain.SandboxedRunResult, cause string, err error) (domain.SandboxedRunResult, error) {
	res.Status, res.Cause = domain.SandboxedRunRefused, cause
	return res, fmt.Errorf("%w: %s: %v", domain.ErrSandboxedRunRefused, cause, err)
}

func failed(res domain.SandboxedRunResult, cause string) (domain.SandboxedRunResult, error) {
	res.Status, res.Cause = domain.SandboxedRunFailed, cause
	return res, fmt.Errorf("%w: %s", domain.ErrSandboxedRunFailed, cause)
}

// Run implements domain.SandboxedPythonRun.
func (r *Runner) Run(ctx context.Context, req domain.SandboxedRunRequest) (domain.SandboxedRunResult, error) {
	var res domain.SandboxedRunResult
	if err := validate(req); err != nil {
		return refused(res, domain.SandboxedCauseInvalid, err)
	}
	queued := time.Now()
	if cause, err := r.acquire(ctx); err != nil {
		return refused(res, cause, err)
	}
	res.QueueWait = time.Since(queued)
	defer r.release()
	start := time.Now()
	res, err := r.run(ctx, req, res, r.o.Stager.StageSnapshot)
	res.Duration = time.Since(start)
	if err != nil {
		// ENG-3252: the reason is kept beside the cause — the last lines of
		// the run's standard error (for Python, the exception line), bounded.
		slog.Info("sandboxed Python run did not succeed", "label", req.Label, "kind", req.Kind,
			"status", res.Status, "cause", res.Cause, "duration", res.Duration, "queue_wait", res.QueueWait,
			"error_tail", domain.SandboxedErrorTail(res.Stderr))
	}
	return res, err
}

// acquire takes a concurrency slot: at most MaxConcurrent runs and workers
// hold one, at most MaxQueued wait; beyond that the request is refused
// queue_full, and a waiter whose ctx ends leaves the queue (cancelled).
func (r *Runner) acquire(ctx context.Context) (string, error) {
	select {
	case r.slots <- struct{}{}:
	default:
		if r.waiting.Add(1) > int64(r.o.MaxQueued) {
			r.waiting.Add(-1)
			return domain.SandboxedCauseQueueFull,
				fmt.Errorf("%d runs running and %d waiting on this host", r.o.MaxConcurrent, r.o.MaxQueued)
		}
		select {
		case r.slots <- struct{}{}:
			r.waiting.Add(-1)
		case <-ctx.Done():
			r.waiting.Add(-1)
			return domain.SandboxedCauseCancelled, ctx.Err()
		}
	}
	n := r.running.Add(1)
	for p := r.peak.Load(); n > p && !r.peak.CompareAndSwap(p, n); p = r.peak.Load() {
	}
	return "", nil
}

// release gives a slot back.
func (r *Runner) release() {
	r.running.Add(-1)
	<-r.slots
}

// stageFunc writes a run's input snapshot: the general runner's Stager, or the
// platform scoring run's PlatformStager with its held-back ids bound.
type stageFunc func(ctx context.Context, files []domain.SandboxedRunFile, ledgerIDs []string) (domain.StagedCall, error)

// run is one run holding a slot; stage writes its input snapshot.
func (r *Runner) run(ctx context.Context, req domain.SandboxedRunRequest, res domain.SandboxedRunResult, stage stageFunc) (domain.SandboxedRunResult, error) {
	interp, err := r.o.Python.Interpreter()
	if err != nil {
		return refused(res, domain.SandboxedCauseUnavailable, err)
	}
	params := req.Parameters
	if len(params) == 0 {
		params = json.RawMessage("{}")
	}
	files := append(append([]domain.SandboxedRunFile(nil), req.Files...), domain.SandboxedRunFile{Name: ParametersFile, Data: params})
	staged, err := stage(ctx, files, req.LedgerInputs)
	if err != nil {
		return refused(res, domain.SandboxedCauseInputs, err)
	}
	defer staged.Cleanup() // the snapshot never outlives the run (ADR-0164 D4, D11)
	inputs := stagedinputs.InputsDir(staged)
	if inputs == "" {
		return refused(res, domain.SandboxedCauseInputs, errors.New("the stager returned no inputs folder"))
	}
	// ADR-0175 D13: whatever staged it, an FMU never reaches the run.
	if err := refuseFMUs(inputs); err != nil {
		return refused(res, domain.SandboxedCauseInputs, err)
	}

	limits := r.limitsFor(req.Limits)
	spec, err := r.spec(req.Kind, limits, interp, inputs)
	if err != nil {
		return refused(res, domain.SandboxedCauseInvalid, err)
	}
	// The working directory is laid out before the launch (the sandbox makes
	// it if absent and grants it to the run) and removed after it, whatever
	// happens; Release removes it too (Ephemeral).
	workdir := sandbox.WorkdirFor(spec.Policy, spec)
	defer func() { _ = os.RemoveAll(workdir) }()
	if err := r.layOut(workdir, req, inputs, stagedinputs.Files(staged)); err != nil {
		return refused(res, domain.SandboxedCauseInvalid, err)
	}

	stdout := &tail{max: 16 << 10}
	stderr := &tail{max: 64 << 10}
	cmd := sandbox.Command{Path: interp.Path, Args: []string{"-s", "-P", "-B", "-c", bootstrap}, Env: runEnv()}
	l, rep, err := sandbox.StartCmd(ctx, spec, cmd, func(c *exec.Cmd) error {
		c.Stdout, c.Stderr = stdout, stderr
		return nil
	})
	res.Containment = rep.Summary()
	if err != nil {
		var ref *sandbox.RefusedError
		if errors.As(err, &ref) {
			return refused(res, domain.SandboxedCauseUnenforced, err)
		}
		return refused(res, domain.SandboxedCauseUnavailable, err)
	}
	defer l.Release()

	done := make(chan error, 1)
	go func() { done <- l.Cmd.Wait() }()
	wall := time.NewTimer(limits.WallClock)
	defer wall.Stop()
	var stopped string
	var waitErr error
	select {
	case waitErr = <-done:
	case <-wall.C:
		stopped = fmt.Sprintf("%s: the run exceeded its %s wall-clock limit", domain.SandboxedCauseWallClock, limits.WallClock)
		_ = l.Kill()
		waitErr = <-done
	case <-ctx.Done():
		stopped = fmt.Sprintf("%s: the process tree was killed: the caller cancelled the run (%v)", domain.SandboxedCauseKilled, ctx.Err())
		_ = l.Kill()
		waitErr = <-done
	}
	res.Stderr, res.Stdout = stderr.String(), stdout.String()
	res.NetworkAttempts = networkAttempts(res.Stderr)
	if len(res.NetworkAttempts) > 0 {
		slog.Warn("sandboxed Python run attempted network connections (refused: the run is offline)",
			"label", req.Label, "kind", req.Kind, "attempts", res.NetworkAttempts)
	}
	if err := l.Reclaim(ctx); err != nil {
		return failed(res, domain.SandboxedCauseNoOutputs+": "+err.Error())
	}
	if stopped != "" {
		return failed(res, stopped)
	}
	if cause := exitCause(waitErr, l.KillReason(), res.Stderr, limits.CPUTime > 0); cause != "" {
		return failed(res, cause)
	}
	out, cause := readOutputs(filepath.Join(workdir, outDirName, OutputsFile), r.o.MaxOutputBytes, req.Outputs)
	if cause != "" {
		return failed(res, cause)
	}
	sources := append(append([]string(nil), staged.Sources()...), req.DerivedFrom...)
	arts, cause := r.collectArtifacts(ctx, req, filepath.Join(workdir, outDirName), sources)
	if cause != "" {
		return failed(res, cause)
	}
	res.Status, res.Outputs, res.Artifacts = domain.SandboxedRunSucceeded, out, arts
	return res, nil
}

// spec is one run's sandbox launch: the kind's tier with this run's limits, the
// interpreter's home and the staged inputs read-only, a fresh per-run identity
// (so concurrent runs cannot reach each other's inputs: on Windows each gets its
// own AppContainer capability), the Python runs' own runtime capability — never
// the agents', which every agent read path inside the hidden kernel directory
// is granted to (ENG-3074) — and an ephemeral working directory.
func (r *Runner) spec(kind domain.SandboxedRunKind, l domain.SandboxedRunLimits, interp pyenv.Interpreter, inputs string) (sandbox.Spec, error) {
	tier := sandbox.TierFirstParty
	if kind == domain.SandboxedRunExploratory {
		tier = sandbox.TierThirdParty
	}
	p := *r.o.Policy
	p.Tiers = make(map[sandbox.Tier]sandbox.TierPolicy, len(r.o.Policy.Tiers))
	for t, tp := range r.o.Policy.Tiers {
		p.Tiers[t] = tp
	}
	tp := p.Tiers[tier]
	tp.MemoryMB = l.MemoryMB
	tp.CPUTimeSec = int(math.Ceil(l.CPUTime.Seconds())) // 0 for a worker: no CPU-time control
	p.Tiers[tier] = tp
	id, err := runID()
	if err != nil {
		return sandbox.Spec{}, err
	}
	home := interp.Home
	if home == "" {
		home = filepath.Dir(interp.Path)
	}
	binds := []sandbox.Bind{{Path: home, Granted: interp.PythonRunGranted}}
	for _, x := range r.o.ExtraReadPaths {
		binds = append(binds, sandbox.Bind{Path: x})
	}
	for _, x := range r.o.ModulePaths {
		binds = append(binds, sandbox.Bind{Path: x}) // read-only: no Write
	}
	binds = append(binds, sandbox.Bind{Path: inputs, Private: true})
	serverID := "pyrun-" + string(kind) + "-" + id
	return sandbox.Spec{
		ServerID: serverID, Tier: tier, TierSource: "pyrun:" + string(kind), Policy: &p,
		Agent: &sandbox.AgentSpec{Binds: binds, Ephemeral: true, Identity: serverID,
			RuntimeCapability: sandbox.RuntimePythonRun},
	}, nil
}

// runID is a random per-run id: it names the run's working directory and
// sandbox identity and is never persisted.
func runID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("run id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// layOut writes run.json, inputs.json and main.py into <workdir>/run and makes
// <workdir>/out.
func (r *Runner) layOut(workdir string, req domain.SandboxedRunRequest, inputs string, files map[string]string) error {
	return layOutMode(workdir, req.Module, req.Script, string(req.Kind), req.Label, "", inputs, files, r.o.ModulePaths)
}

// layOutMode is layOut for either mode ("" one-shot, "worker" long-running).
// paths are the module folders the bootstrap appends to sys.path.
func layOutMode(workdir, module, script, kind, label, mode, inputs string, files map[string]string, paths []string) error {
	runDir := filepath.Join(workdir, runDirName)
	for _, d := range []string{runDir, filepath.Join(workdir, outDirName)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("run folder: %w", err)
		}
	}
	meta, err := json.Marshal(map[string]any{"inputs": inputs, "module": module, "kind": kind, "label": label, "mode": mode, "paths": paths})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(runDir, "run.json"), meta, 0o600); err != nil {
		return fmt.Errorf("run.json: %w", err)
	}
	if files == nil {
		files = map[string]string{}
	}
	man, err := json.Marshal(files)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(runDir, "inputs.json"), man, 0o600); err != nil {
		return fmt.Errorf("inputs.json: %w", err)
	}
	if script != "" {
		if err := os.WriteFile(filepath.Join(runDir, "main.py"), []byte(script), 0o600); err != nil {
			return fmt.Errorf("main.py: %w", err)
		}
	}
	return nil
}

// runEnv is the run's environment: the kernel's OS-essentials allowlist with
// no passthrough and no secret (internal/procenv), every PYTHON* variable of
// the host dropped, and the pinned variables set. The sandbox adds the working
// directory variables (Policy.WorkdirEnv: TEMP, HOME, CAMBRIAN_RUN_DIR,
// CAMBRIAN_OUTPUTS …).
func runEnv() []string {
	base := procenv.ServerEnv(nil, nil)
	out := make([]string, 0, len(base)+len(pinnedEnv))
	for _, kv := range base {
		if strings.HasPrefix(strings.ToUpper(kv), "PYTHON") {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range pinnedEnv {
		out = append(out, k+"="+v)
	}
	return out
}

// WorkdirEnv is the per-run variables the sandbox points into the run's
// working directory; the composition root sets it as the policy's WorkdirEnv.
// On Windows the user profile moves into the working directory as HOME does
// elsewhere (the AppContainer cannot read the kernel user's profile; see
// agentmgr.agentWorkdirEnv).
func WorkdirEnv(goos string) map[string]string {
	env := map[string]string{"TEMP": "tmp", "TMP": "tmp", "TMPDIR": "tmp", "HOME": "home",
		EnvRunDir: runDirName, EnvOutputs: outDirName}
	if goos == "windows" {
		env["USERPROFILE"] = "home"
		env["APPDATA"] = "home/AppData/Roaming"
		env["LOCALAPPDATA"] = "home/AppData/Local"
	}
	return env
}

// exitCause names why a finished run failed ("" when it exited 0): the
// sandbox's kill reason (memory, cpu_time, processes, scratch_quota), a CPU
// signal, a MemoryError, a kill, or the exit code. cpuLimited says the run
// had a CPU-time limit.
func exitCause(waitErr error, killReason, stderr string, cpuLimited bool) string {
	if killReason != "" {
		return killReason
	}
	if waitErr == nil {
		return ""
	}
	var ee *exec.ExitError
	if !errors.As(waitErr, &ee) {
		return domain.SandboxedCauseKilled + ": " + waitErr.Error()
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		if isCPUSignal(ws.Signal()) {
			return domain.SandboxedCauseCPUTime + ": the run used its CPU-time limit"
		}
		return domain.SandboxedCauseKilled + ": " + ws.Signal().String()
	}
	// bubblewrap reports a child killed by signal N as exit 128+N, so the
	// signal branch above never sees a run it contains (CAMBR-DF186). The
	// limit script's soft limit sends SIGXCPU (limits_script.go); a run with
	// no CPU-time limit keeps its plain exit code.
	if code := ee.ExitCode(); cpuLimited && code > 128 && isCPUSignal(syscall.Signal(code-128)) {
		return domain.SandboxedCauseCPUTime + ": the run used its CPU-time limit"
	}
	if strings.Contains(stderr, "MemoryError") {
		// A per-process data limit (ulimit -d) refuses the allocation and the
		// interpreter raises MemoryError instead of being killed.
		return domain.SandboxedCauseMemory + ": the run reached its memory limit (MemoryError)"
	}
	return "exit " + strconv.Itoa(ee.ExitCode())
}

// isCPUSignal reports SIGXCPU, the signal RLIMIT_CPU (ulimit -t) sends at the
// soft limit. Signal numbers are platform-specific, so it matches the name.
func isCPUSignal(s syscall.Signal) bool {
	return strings.Contains(strings.ToUpper(s.String()), "CPU TIME")
}

// readOutputs reads and validates outputs.json against the declared fields.
func readOutputs(path string, maxBytes int64, decl []domain.SandboxedOutputField) (map[string]json.RawMessage, string) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		for _, d := range decl {
			if !d.Optional {
				return nil, domain.SandboxedCauseNoOutputs + ": the run wrote no " + OutputsFile
			}
		}
		return map[string]json.RawMessage{}, ""
	}
	if err != nil {
		return nil, domain.SandboxedCauseNoOutputs + ": " + err.Error()
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, domain.SandboxedCauseNoOutputs + ": " + err.Error()
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Sprintf("%s: %s is over the %d-byte cap", domain.SandboxedCauseSchema, OutputsFile, maxBytes)
	}
	out, cause := ValidateOutputs(body, decl)
	return out, cause
}

// ValidateOutputs checks one outputs object against the declared fields: every
// non-optional field present with its type, nothing undeclared. cause is ""
// when valid, else "schema: <field>: <why>".
func ValidateOutputs(body []byte, decl []domain.SandboxedOutputField) (map[string]json.RawMessage, string) {
	var got map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&got); err != nil || got == nil {
		return nil, domain.SandboxedCauseSchema + ": " + OutputsFile + " is not a JSON object"
	}
	want := make(map[string]domain.SandboxedOutputField, len(decl))
	for _, d := range decl {
		want[d.Name] = d
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			return nil, domain.SandboxedCauseSchema + ": " + name + ": not a declared output"
		}
	}
	for _, d := range decl {
		raw, ok := got[d.Name]
		if !ok {
			if d.Optional {
				continue
			}
			return nil, domain.SandboxedCauseSchema + ": " + d.Name + ": missing"
		}
		if why := typeMismatch(raw, d.Type); why != "" {
			return nil, domain.SandboxedCauseSchema + ": " + d.Name + ": " + why
		}
	}
	return got, ""
}

func typeMismatch(raw json.RawMessage, t domain.SandboxedOutputType) string {
	s := bytes.TrimSpace(raw)
	if len(s) == 0 {
		return "empty"
	}
	ok := false
	switch t {
	case domain.SandboxedOutputString:
		ok = s[0] == '"'
	case domain.SandboxedOutputBoolean:
		ok = string(s) == "true" || string(s) == "false"
	case domain.SandboxedOutputArray:
		ok = s[0] == '['
	case domain.SandboxedOutputObject:
		ok = s[0] == '{'
	case domain.SandboxedOutputNumber, domain.SandboxedOutputInteger:
		var n json.Number
		if json.Unmarshal(s, &n) == nil {
			if t == domain.SandboxedOutputNumber {
				ok = true
			} else if _, err := n.Int64(); err == nil {
				ok = true
			}
		}
	}
	if ok {
		return ""
	}
	return fmt.Sprintf("want %s, got %s", t, abbrev(string(s)))
}

func abbrev(s string) string {
	if len(s) > 40 {
		return s[:40] + "…"
	}
	return s
}

// networkAttempts are the audit hook's lines in stderr.
func networkAttempts(stderr string) []string {
	var out []string
	for _, line := range strings.Split(stderr, "\n") {
		if i := strings.Index(line, NetworkAttemptPrefix); i >= 0 {
			out = append(out, strings.TrimSpace(line[i+len(NetworkAttemptPrefix):]))
		}
	}
	return out
}

// tail keeps the last max bytes written.
type tail struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// Unavailable is the run of a kernel that could not compose one (no managed
// Python environment on this host, a policy New refused): every request is
// refused with the reason, never run some other way.
func Unavailable(reason error) domain.SandboxedPythonRun { return unavailable{reason} }

type unavailable struct{ err error }

func (u unavailable) Run(context.Context, domain.SandboxedRunRequest) (domain.SandboxedRunResult, error) {
	return refused(domain.SandboxedRunResult{}, domain.SandboxedCauseUnavailable, u.err)
}

func (u unavailable) RunBatch(context.Context, domain.SandboxedBatchRequest) (domain.SandboxedBatchResult, error) {
	return domain.SandboxedBatchResult{Status: domain.SandboxedRunRefused, Cause: domain.SandboxedCauseUnavailable},
		fmt.Errorf("%w: %s: %v", domain.ErrSandboxedRunRefused, domain.SandboxedCauseUnavailable, u.err)
}

func (u unavailable) Environment(context.Context) (domain.SandboxedEnvironment, error) {
	return domain.SandboxedEnvironment{}, fmt.Errorf("%w: %s: %v", domain.ErrSandboxedRunRefused, domain.SandboxedCauseUnavailable, u.err)
}

func (unavailable) Close() error { return nil }
