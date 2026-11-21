package app

// Acceptance tests of ADR-0164 (operations brain method runtime and library,
// revision 3, accepted rev 2305) that belong to core — written before the feature
// code (M3-T1, ENG-2349; working procedure: tests written and agreed before code).
// ADR-0164 D4/D10 put the one "sandboxed Python run" in core: the
// domain.SandboxedPythonRun port, composed here in app/ from pyenv, the tiered
// sandbox and staged inputs, exposed to premium through KernelServices, with its
// limits in a new `methods` config block. Each test's name carries its
// acceptance-test ID. The premium half is in cambrian-premium
// methods/acceptance_adr0164_test.go; numerics (F1-F3, R3) and the harness
// entries (S1, S2, B1, B2) are in cambrian-benchmarks.
//
// I2, I3 and X1 run (ENG-2358, M3-T2): through the real composition
// (newSandboxedPythonRun) and the real sandbox, with
// internal/pyrun/testdata/fakepython as the interpreter (it follows the run
// protocol; internal/pyrun's TestE2E_RealCPython runs a real CPython). On a
// host whose sandbox cannot enforce the kernel-only tier every run is refused,
// which is the I2 refuse path; the tests then assert that refusal and stop.
//
// A pending test skips naming the M3 ticket that turns it green; with
// CAMBRIAN_ACCEPTANCE_RED=1 it runs on and fails on the missing behaviour, with
// the intended assertions as comments.

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/pyenv"
	"github.com/cambrian-sh/core/internal/pyrun"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

const a4RedEnv = "CAMBRIAN_ACCEPTANCE_RED"

const a4T12 = "ENG-2379 (M3-T12 long-running mode and artifact outputs)"

func a4Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv(a4RedEnv) == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// a4RequireField fails when the struct type of v has no field name.
func a4RequireField(t *testing.T, v any, name string) {
	t.Helper()
	if _, ok := reflect.TypeOf(v).FieldByName(name); !ok {
		t.Fatalf("%T has no field %s", v, name)
	}
}

// --- the host the running tests share -------------------------------------

// a4FakePython builds internal/pyrun/testdata/fakepython into the test's own
// temp directory (removed with it; the build cache makes repeats cheap).
func a4FakePython(t *testing.T) pyenv.Interpreter {
	t.Helper()
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH (needed to build the stand-in interpreter)")
	}
	name := "python"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	cmd := exec.Command(gobin, "build", "-o", path, "../internal/pyrun/testdata/fakepython")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fakepython: %v: %s", err, out)
	}
	return pyenv.Interpreter{Path: path, Home: filepath.Dir(path)}
}

// a4PythonGate is the kernel's Python env gate with a fixed interpreter.
type a4PythonGate struct{ i pyenv.Interpreter }

func (g a4PythonGate) Interpreter() (pyenv.Interpreter, error) { return g.i, nil }
func (a4PythonGate) Builder() *pyenv.Builder                   { return nil }
func (a4PythonGate) ReadyC() <-chan struct{}                   { return nil }
func (a4PythonGate) SettledC() <-chan struct{}                 { return nil }
func (a4PythonGate) SetOnBuilt(func())                         {}
func (a4PythonGate) Stop()                                     {}

type a4Host struct {
	cfg    *config.Config
	python a4PythonGate
	run    *pyrun.Runner
	work   string
}

// newA4Host composes the run exactly as the kernel does (newSandboxedPythonRun)
// over a kernel-shaped temp tree: a hidden kernel directory with a config dir,
// and execution.methods' work root.
func newA4Host(t *testing.T, mut func(*config.MethodsConfig)) a4Host {
	t.Helper()
	root, err := os.MkdirTemp("", "a4host")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	cfg := config.DefaultConfig()
	kernel := filepath.Join(root, "kernel")
	if err := os.MkdirAll(filepath.Join(kernel, "configs"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.Execution.Agents.Sandbox.KernelDir = kernel
	cfg.Execution.Agents.Sandbox.KernelStatePaths = []string{filepath.Join(kernel, "configs")}
	cfg.Execution.Agents.Sandbox.WorkRoot = filepath.Join(root, "agents")
	m := &cfg.Execution.Methods
	m.WorkRoot = filepath.Join(root, "methods")
	m.CPUTimeSec, m.WallClockSec, m.MemoryMB = 60, 120, 512
	if mut != nil {
		mut(m)
	}
	gate := a4PythonGate{a4FakePython(t)}
	run, ok := newSandboxedPythonRun(cfg, gate, nil).(*pyrun.Runner)
	if !ok {
		t.Fatal("newSandboxedPythonRun did not compose a runner")
	}
	return a4Host{cfg: cfg, python: gate, run: run, work: m.WorkRoot}
}

// assertNoRunFolders: no staged folder and no working directory survives.
func (h a4Host) assertNoRunFolders(t *testing.T) {
	t.Helper()
	for _, d := range []string{filepath.Join(h.work, "staged"), filepath.Join(h.work, "runs")} {
		_ = filepath.WalkDir(d, func(p string, de os.DirEntry, err error) error {
			if err == nil && de.IsDir() && (strings.HasPrefix(de.Name(), "run-") || strings.HasPrefix(de.Name(), "pyrun-")) {
				t.Errorf("run folder left behind: %s", p)
			}
			return nil
		})
	}
}

func a4Script(lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString("#fixture: " + l + "\n")
	}
	return b.String()
}

func a4Listen(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

// a4Enforceable: false (and the refusal asserted) when this host's sandbox
// cannot enforce the kernel-only tier.
func a4Enforceable(t *testing.T, res domain.SandboxedRunResult, err error) bool {
	t.Helper()
	if res.Status == domain.SandboxedRunRefused && strings.HasPrefix(res.Cause, domain.SandboxedCauseUnenforced) {
		if !errors.Is(err, domain.ErrSandboxedRunRefused) {
			t.Fatalf("an unenforceable run must be refused: %v", err)
		}
		t.Logf("this host cannot enforce the kernel-only tier; refused as required: %s", res.Containment)
		return false
	}
	return true
}

func a4Succeeded(t *testing.T, res domain.SandboxedRunResult, err error) {
	t.Helper()
	if err != nil || res.Status != domain.SandboxedRunSucceeded {
		t.Fatalf("status=%s cause=%q err=%v\ncontainment: %s\nstderr: %s", res.Status, res.Cause, err, res.Containment, res.Stderr)
	}
}

// I2 The sandboxed Python run is offline (an attempted connection fails and is
// logged), at the kernel-only tier with on_unavailable = refuse (a host that
// cannot enforce the containment refuses to start methods), with CPU-time,
// wall-clock and memory limits from the new config block; exceeding a limit ends
// the run failed naming the limit (D4).
func TestA4_I2_SandboxedRunOfflineLimitedRefusesIfUnenforceable(t *testing.T) {
	a4RequireField(t, KernelServices{}, "SandboxedPythonRun")
	a4RequireField(t, config.ExecutionConfig{}, "Methods")
	h := newA4Host(t, func(m *config.MethodsConfig) { m.MaxConcurrent = 2 })
	ctx := context.Background()

	// Offline: a connection to a listening loopback port fails inside the run
	// and the attempt is logged; the run succeeds because the script handles
	// the error.
	addr, stop := a4Listen(t)
	defer stop()
	res, err := h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Label: "a4:i2-offline",
		Script:  a4Script("connect "+addr, "env OPENBLAS_NUM_THREADS,OMP_NUM_THREADS"),
		Outputs: []domain.SandboxedOutputField{{Name: "connected:" + addr, Type: "boolean"}, {Name: "env", Type: "object"}}})
	if !a4Enforceable(t, res, err) {
		return
	}
	a4Succeeded(t, res, err)
	if string(res.Outputs["connected:"+addr]) != "false" {
		t.Errorf("the run connected to %s: it must be offline", addr)
	}
	if len(res.NetworkAttempts) != 1 || !strings.Contains(res.NetworkAttempts[0], addr) {
		t.Errorf("the attempt was not logged: %v", res.NetworkAttempts)
	}
	if !strings.Contains(res.Containment, "network") || strings.Contains(res.Containment, "degraded") {
		t.Errorf("containment %q must enforce the network control", res.Containment)
	}
	if string(res.Outputs["env"]) != `{"OMP_NUM_THREADS":"1","OPENBLAS_NUM_THREADS":"1"}` {
		t.Errorf("thread variables inside the run: %s", res.Outputs["env"])
	}

	// Limits from the config block: each ends the run failed naming the limit.
	for _, c := range []struct {
		directive, cause string
		limits           domain.SandboxedRunLimits
	}{
		{"spin", domain.SandboxedCauseCPUTime, domain.SandboxedRunLimits{CPUTime: time.Second}},
		{"sleep 10", domain.SandboxedCauseWallClock, domain.SandboxedRunLimits{WallClock: time.Second}},
		{"hog", domain.SandboxedCauseMemory, domain.SandboxedRunLimits{MemoryMB: 128}},
	} {
		res, err := h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Label: "a4:i2-" + c.cause,
			Script: a4Script(c.directive), Limits: c.limits})
		if res.Status != domain.SandboxedRunFailed || !strings.HasPrefix(res.Cause, c.cause) || !errors.Is(err, domain.ErrSandboxedRunFailed) {
			t.Errorf("%s: status=%s cause=%q err=%v, want failed %q", c.directive, res.Status, res.Cause, err, c.cause)
		}
	}

	// Queue: max_concurrent 2, five runs -> never more than 2 at once.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: a4Script("sleep 0.5")})
			if err != nil {
				t.Errorf("queued run: %s %v", res.Cause, err)
			}
		}()
	}
	wg.Wait()
	if p := h.run.Peak(); p < 1 || p > 2 {
		t.Errorf("peak concurrent runs %d, want at most max_concurrent 2", p)
	}

	// Unenforceable host: the same policy with a runner that cannot run here
	// (a capability probe that finds nothing) refuses, and no process starts.
	marker := filepath.Join(t.TempDir(), "started")
	pol := methodsSandboxPolicy(h.cfg, h.cfg.Execution.Methods.WithDefaults())
	for tier, tp := range pol.Tiers {
		tp.Runner = "unavailable-on-this-host"
		pol.Tiers[tier] = tp
	}
	r, err := pyrun.New(pyrun.Options{Policy: pol, Python: h.python,
		Stager:        stagedinputs.New(stagedinputs.Config{Root: t.TempDir()}, nil),
		Limits:        domain.SandboxedRunLimits{CPUTime: time.Minute, WallClock: time.Minute, MemoryMB: 256},
		MaxConcurrent: 1, MaxOutputBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	res, err = r.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: a4Script("write " + marker)})
	if res.Status != domain.SandboxedRunRefused || !strings.HasPrefix(res.Cause, domain.SandboxedCauseUnenforced) ||
		!errors.Is(err, domain.ErrSandboxedRunRefused) {
		t.Fatalf("unenforceable host: status=%s cause=%q err=%v", res.Status, res.Cause, err)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Fatal("a refused run started a process")
	}
	h.assertNoRunFolders(t)
}

// I3 Inputs reach the run only as a staged snapshot written by the kernel after
// the access fence (ADR-0161 series and as-of reads, or an A5 manifest), under
// declared size caps; the run cannot reach the database or the substrate; the
// staged directory is deleted after each run (D4).
//
// Synthetic staged files stand in for the fenced series read (ENG-2328, M1-T9),
// which stages through the same snapshot entry (stagedinputs.StageSnapshot).
func TestA4_I3_InputsOnlyAsStagedFencedSnapshot(t *testing.T) {
	h := newA4Host(t, func(m *config.MethodsConfig) { m.MaxInputBytes = 1 << 20 })
	ctx := context.Background()
	db, stopDB := a4Listen(t)
	defer stopDB()
	kernelSock, stopK := a4Listen(t)
	defer stopK()
	substrate, stopS := a4Listen(t)
	defer stopS()
	series := []byte("t,v\n2026-11-01T00:00:00Z,10.1\n2026-11-01T01:00:00Z,10.3\n")
	decl := []domain.SandboxedOutputField{{Name: "files", Type: "array"}, {Name: "content", Type: "string"},
		{Name: "parameters", Type: "object"}, {Name: "inputs_dir", Type: "string"},
		{Name: "content_error", Type: "string", Optional: true}}
	for _, a := range []string{db, kernelSock, substrate} {
		decl = append(decl, domain.SandboxedOutputField{Name: "connected:" + a, Type: "boolean"})
	}
	res, err := h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Label: "a4:i3",
		Script:     a4Script("inputs series.csv", "connect "+db, "connect "+kernelSock, "connect "+substrate),
		Files:      []domain.SandboxedRunFile{{Name: "series.csv", Data: series}},
		Parameters: json.RawMessage(`{"window":2}`), Outputs: decl})
	if !a4Enforceable(t, res, err) {
		return
	}
	a4Succeeded(t, res, err)
	if string(res.Outputs["files"]) != `["parameters.json","series.csv"]` {
		t.Errorf("the run must see exactly the staged files: %s", res.Outputs["files"])
	}
	var content string
	_ = json.Unmarshal(res.Outputs["content"], &content)
	if content != string(series) {
		t.Errorf("staged content %q", content)
	}
	for _, a := range []string{db, kernelSock, substrate} {
		if string(res.Outputs["connected:"+a]) != "false" {
			t.Errorf("the run reached %s (database / kernel socket / substrate stand-in)", a)
		}
	}
	var inputsDir string
	_ = json.Unmarshal(res.Outputs["inputs_dir"], &inputsDir)
	if _, err := os.Stat(inputsDir); !os.IsNotExist(err) {
		t.Errorf("the staged directory %s survived a successful run", inputsDir)
	}
	// A failed run leaves nothing either.
	if res, _ := h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: a4Script("exit 1"),
		Files: []domain.SandboxedRunFile{{Name: "series.csv", Data: series}}}); res.Status != domain.SandboxedRunFailed {
		t.Errorf("exit 1: %+v", res)
	}
	// Over the declared cap: refused before launch.
	res, err = h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: a4Script("set ok=true"),
		Files: []domain.SandboxedRunFile{{Name: "big.csv", Data: make([]byte, 2<<20)}}})
	if res.Status != domain.SandboxedRunRefused || !strings.HasPrefix(res.Cause, domain.SandboxedCauseInputs) ||
		!errors.Is(err, domain.ErrSandboxedRunRefused) {
		t.Errorf("over the cap: status=%s cause=%q err=%v", res.Status, res.Cause, err)
	}
	h.assertNoRunFolders(t)
}

// X1 A crashed, killed or timed-out run is failed with the cause; a run that
// returns outputs violating the declared schema is failed; failed runs are never
// cached (D5).
//
// The port caches nothing (the computation records of ENG-2364, M3-T8, reuse
// only succeeded and blocked outcomes): every identical failing request runs
// again.
func TestA4_X1_FailedRunsCarryCauseAndAreNeverCached(t *testing.T) {
	h := newA4Host(t, nil)
	for _, c := range []struct {
		name, directive, cause string
		limits                 domain.SandboxedRunLimits
		decl                   []domain.SandboxedOutputField
		cancelAfter            time.Duration
	}{
		{name: "exit", directive: "exit 3", cause: "exit 3"},
		{name: "killed", directive: "sleep 30", cause: domain.SandboxedCauseKilled, cancelAfter: time.Second},
		{name: "timeout", directive: "sleep 30", cause: domain.SandboxedCauseWallClock,
			limits: domain.SandboxedRunLimits{WallClock: time.Second}},
		{name: "schema", directive: `set mean="abc"`, cause: "schema: mean",
			decl: []domain.SandboxedOutputField{{Name: "mean", Type: domain.SandboxedOutputNumber}}},
	} {
		for attempt := 0; attempt < 2; attempt++ {
			ctx, cancel := context.WithCancel(context.Background())
			if c.cancelAfter > 0 {
				time.AfterFunc(c.cancelAfter, cancel)
			}
			res, err := h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Label: "a4:x1-" + c.name,
				Script: a4Script(c.directive), Limits: c.limits, Outputs: c.decl})
			cancel()
			if attempt == 0 && !a4Enforceable(t, res, err) {
				return
			}
			if res.Status != domain.SandboxedRunFailed || !strings.HasPrefix(res.Cause, c.cause) ||
				!errors.Is(err, domain.ErrSandboxedRunFailed) {
				t.Errorf("%s attempt %d: status=%s cause=%q err=%v, want failed %q", c.name, attempt, res.Status, res.Cause, err, c.cause)
			}
			if res.Duration <= 0 {
				t.Errorf("%s attempt %d: the identical request did not run again: %+v", c.name, attempt, res)
			}
		}
	}
	h.assertNoRunFolders(t)
}

// I7 Long-running mode: a worker started for one artifact set stays offline and
// within its limits across batches, returns per-batch typed outputs identical to a
// one-shot run on the same rows, and is restarted on artifact change, crash or
// limit breach (D4).
func TestA4_I7_LongRunningWorker(t *testing.T) {
	a4Pending(t, a4T12, "no long-running mode of the sandboxed run")
	// Intended: start a worker for artifact set A (a pickled scorer); send 10
	// batches -> each batch's outputs == a one-shot run on the same rows; a
	// connection attempt inside fails; per-batch wall and total memory limits
	// enforced; replace artifact set A by B -> worker restarted before the next
	// batch; kill the worker -> restarted; the worker counts against the
	// per-host concurrency limit.
	t.Fatal("ADR-0164 I7: not implemented")
}

// I8 Artifact outputs: declared artifacts become run-ledger entries classified
// from the run's inputs with the computation record as provenance; an undeclared
// or over-100 MiB artifact makes the run failed (D4).
func TestA4_I8_ArtifactOutputsBecomeLedgerEntries(t *testing.T) {
	a4Pending(t, a4T12, "no artifact outputs of the sandboxed run")
	// Intended: a run declaring artifact "model.pkl" writes it -> one run-ledger
	// entry, classification = the inputs' classification, provenance = the
	// computation record, never inlined as JSON; an extra undeclared file ->
	// failed naming it; a declared artifact of 101 MiB -> failed naming the cap.
	t.Fatal("ADR-0164 I8: not implemented")
}

// X3 A long-running worker that crashes or breaches a limit mid-batch returns no
// partial outputs for that batch and is restarted by the kernel; a request
// against a worker whose artifact set changed is refused until it restarts (D4).
func TestA4_X3_WorkerCrashMidBatch(t *testing.T) {
	a4Pending(t, a4T12, "no long-running mode of the sandboxed run")
	// Intended: the worker crashes after scoring half a batch -> the caller
	// receives an error and no rows for that batch; the next batch is served by a
	// restarted worker; artifact set changed while a request is queued -> that
	// request refused ("artifact set changed; restarting") until restart.
	t.Fatal("ADR-0164 X3: not implemented")
}
