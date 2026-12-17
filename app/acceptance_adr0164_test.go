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
// I2, I3 and X1 (ENG-2358, M3-T2) and I7, I8 and X3 (ENG-2379, M3-T12) run:
// through the real composition
// (newSandboxedPythonRun) and the real sandbox, with
// internal/pyrun/testdata/fakepython as the interpreter (it follows the run
// protocol; internal/pyrun's TestE2E_RealCPython runs a real CPython). On a
// host whose sandbox cannot enforce the kernel-only tier every run is refused,
// which is the I2 refuse path; the tests then assert that refusal and stop.
//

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
	ledger *a4Ledger
}

// a4Ledger is the run ledger's classifying writer, recording what it is asked.
type a4Ledger struct {
	mu   sync.Mutex
	recs []domain.LedgerRecord
}

func (l *a4Ledger) Record(_ context.Context, rec domain.LedgerRecord) (domain.LedgerEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, rec)
	return domain.LedgerEntry{ID: "led_a4art" + strings.Repeat("x", len(l.recs)), Kind: rec.Kind}, nil
}

func (l *a4Ledger) records() []domain.LedgerRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]domain.LedgerRecord(nil), l.recs...)
}

// newA4Host composes the run exactly as the kernel does (newSandboxedPythonRun)
// over a kernel-shaped temp tree: a hidden kernel directory with a config dir,
// and execution.methods' work root.
func newA4Host(t *testing.T, mut func(*config.MethodsConfig)) a4Host {
	t.Helper()
	return newA4HostWith(t, mut, nil)
}

// newA4HostWith is newA4Host with plugin-registered module folders (ENG-2586).
func newA4HostWith(t *testing.T, mut func(*config.MethodsConfig), pluginModules []string) a4Host {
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
	led := &a4Ledger{}
	run, ok := newSandboxedPythonRun(cfg, gate, nil, led, pluginModules).(*pyrun.Runner)
	if !ok {
		t.Fatal("newSandboxedPythonRun did not compose a runner")
	}
	t.Cleanup(func() { _ = run.Close() })
	return a4Host{cfg: cfg, python: gate, run: run, work: m.WorkRoot, ledger: led}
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
		MaxConcurrent: 1, MaxOutputBytes: 1 << 20, MaxArtifactBytes: 1 << 20,
		WorkerBatchWallClock: time.Minute, WorkerIdle: time.Minute})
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

// a4Rows is a batch of rows with a numeric "v".
func a4Rows(vals ...float64) json.RawMessage {
	rs := make([]map[string]float64, len(vals))
	for i, v := range vals {
		rs[i] = map[string]float64{"v": v}
	}
	b, _ := json.Marshal(rs)
	return b
}

var a4ScoreOutputs = []domain.SandboxedOutputField{{Name: "n", Type: "integer"}, {Name: "sum", Type: "number"},
	{Name: "model", Type: "string"}, {Name: "process", Type: "integer", Optional: true}}

func a4Batch(worker, version, script string, rows json.RawMessage) domain.SandboxedBatchRequest {
	return domain.SandboxedBatchRequest{Kind: domain.SandboxedRunMethod, Label: "a4:worker", Worker: worker,
		ArtifactSet: domain.SandboxedArtifactSet{Version: version,
			Files: []domain.SandboxedRunFile{{Name: "model.txt", Data: []byte("model-" + version)}}},
		Script: script, Rows: rows, Outputs: a4ScoreOutputs}
}

func a4BatchEnforceable(t *testing.T, res domain.SandboxedBatchResult, err error) bool {
	t.Helper()
	return a4Enforceable(t, domain.SandboxedRunResult{Status: res.Status, Cause: res.Cause, Containment: res.Containment}, err)
}

// a4Process is the identity of the worker process that served the batch; a
// restart is seen by a new identity, not a new PID (under bubblewrap every
// worker is PID 2 of its own PID namespace, CAMBR-DF187).
func a4Process(t *testing.T, res domain.SandboxedBatchResult) string {
	t.Helper()
	p, ok := res.Outputs["process"]
	if !ok {
		t.Fatalf("no process in %v", res.Outputs)
	}
	return string(p)
}

// I7 Long-running mode: a worker started for one artifact set stays offline and
// within its limits across batches, returns per-batch typed outputs identical to a
// one-shot run on the same rows, and is restarted on artifact change, crash or
// limit breach (D4).
func TestA4_I7_LongRunningWorker(t *testing.T) {
	h := newA4Host(t, func(m *config.MethodsConfig) { m.MaxConcurrent = 4; m.WorkerBatchWallClockSec = 30 })
	ctx := context.Background()
	addr, stop := a4Listen(t)
	defer stop()
	script := a4Script("connect "+addr, "process")
	outs := append(append([]domain.SandboxedOutputField(nil), a4ScoreOutputs...),
		domain.SandboxedOutputField{Name: "connected:" + addr, Type: "boolean"})
	proc := ""
	for i := 1; i <= 10; i++ {
		rows := a4Rows(float64(i), 0.25, float64(3*i))
		req := a4Batch("model:i7", "A", script, rows)
		req.Outputs = outs
		res, err := h.run.RunBatch(ctx, req)
		if !a4BatchEnforceable(t, res, err) {
			return
		}
		if err != nil {
			t.Fatalf("batch %d: %+v %v", i, res, err)
		}
		if p := a4Process(t, res); proc == "" {
			proc = p
		} else if p != proc {
			t.Fatalf("batch %d ran in another process: the worker must stay up across batches", i)
		}
		if string(res.Outputs["connected:"+addr]) != "false" {
			t.Fatalf("the worker reached %s: it must be offline", addr)
		}
		// Identical to a one-shot run on the same rows.
		one, err := h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: a4Script("score rows.json"),
			Files:   []domain.SandboxedRunFile{{Name: "rows.json", Data: rows}, {Name: "model.txt", Data: []byte("model-A")}},
			Outputs: a4ScoreOutputs[:3]})
		if err != nil {
			t.Fatalf("one-shot %d: %v", i, err)
		}
		for _, k := range []string{"n", "sum", "model"} {
			if string(res.Outputs[k]) != string(one.Outputs[k]) {
				t.Errorf("batch %d %s: worker %s, one-shot %s", i, k, res.Outputs[k], one.Outputs[k])
			}
		}
	}
	// Artifact set A replaced by B: restarted before the next batch.
	b, err := h.run.RunBatch(ctx, a4Batch("model:i7", "B", a4Script("process"), a4Rows(1)))
	if err != nil || !b.Restarted || a4Process(t, b) == proc || string(b.Outputs["model"]) != `"model-B"` {
		t.Fatalf("artifact change: %+v %v", b, err)
	}
	// Crash and limit breaches restart (per-batch wall clock, total memory).
	for _, c := range []struct {
		directive, cause string
		limits           domain.SandboxedRunLimits
	}{
		{"crash_on 2", "exit 3", domain.SandboxedRunLimits{}},
		{"sleep_on 2 30", domain.SandboxedCauseWallClock, domain.SandboxedRunLimits{WallClock: time.Second}},
		{"hog_on 2", domain.SandboxedCauseMemory, domain.SandboxedRunLimits{MemoryMB: 128}},
	} {
		key := "model:i7-" + c.cause
		mk := func() domain.SandboxedBatchRequest {
			r := a4Batch(key, "A", a4Script(c.directive, "process"), a4Rows(1))
			r.Limits = c.limits
			return r
		}
		first, err := h.run.RunBatch(ctx, mk())
		if err != nil {
			t.Fatalf("%s batch 1: %v", c.directive, err)
		}
		if bad, err := h.run.RunBatch(ctx, mk()); bad.Status != domain.SandboxedRunFailed || !strings.HasPrefix(bad.Cause, c.cause) || err == nil {
			t.Fatalf("%s batch 2: status=%s cause=%q", c.directive, bad.Status, bad.Cause)
		}
		next, err := h.run.RunBatch(ctx, mk())
		if err != nil || !next.Restarted || a4Process(t, next) == a4Process(t, first) {
			t.Fatalf("%s batch 3 must run on a restarted worker: %+v %v", c.directive, next, err)
		}
	}
	// The worker counts against the per-host concurrency limit: with the only
	// slot held by an idle worker, a one-shot run waits in the queue and
	// cannot start before its deadline.
	h2 := newA4Host(t, func(m *config.MethodsConfig) { m.MaxConcurrent = 1 })
	if _, err := h2.run.RunBatch(ctx, a4Batch("model:slot", "A", a4Script("process"), a4Rows(1))); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if res, _ := h2.run.Run(short, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: a4Script("set ok=true")}); res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseCancelled {
		t.Fatalf("a run beside a worker holding the only slot must wait and not start: %+v", res)
	}
}

// I8 Artifact outputs: declared artifacts become run-ledger entries classified
// from the run's inputs with the computation record as provenance; an undeclared
// or over-100 MiB artifact makes the run failed (D4).
func TestA4_I8_ArtifactOutputsBecomeLedgerEntries(t *testing.T) {
	h := newA4Host(t, nil)
	ctx := context.Background()
	if h.cfg.Execution.Methods.WithDefaults().MaxArtifactBytes != 100<<20 {
		t.Fatalf("the artifact cap must default to 100 MiB")
	}
	res, err := h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Label: "method:fit@1",
		Script: a4Script("artifact model.pkl 2048"), Provenance: "cmp_i8",
		Artifacts:            []domain.SandboxedArtifactDecl{{Name: "model.pkl"}},
		InputClassifications: [][]string{{"finance"}},
		Files:                []domain.SandboxedRunFile{{Name: "train.csv", Data: []byte("x,y\n1,2\n")}}})
	if !a4Enforceable(t, res, err) {
		return
	}
	a4Succeeded(t, res, err)
	recs := h.ledger.records()
	if len(res.Artifacts) != 1 || len(recs) != 1 || res.Artifacts[0].LedgerID == "" {
		t.Fatalf("one run-ledger entry: artifacts %+v, records %d", res.Artifacts, len(recs))
	}
	r := recs[0]
	if r.Kind != domain.LedgerArtifact || len(r.Body) != 2048 ||
		!strings.Contains(string(r.ArgsJSON), `"computation":"cmp_i8"`) ||
		len(r.SourceClassifications) != 1 || r.SourceClassifications[0][0] != "finance" {
		t.Fatalf("entry: kind=%s body=%d args=%s classes=%v", r.Kind, len(r.Body), r.ArgsJSON, r.SourceClassifications)
	}
	if len(res.Outputs) != 0 {
		t.Fatalf("an artifact is never inlined as JSON: %v", res.Outputs)
	}
	// Undeclared extra file -> failed naming it.
	res, err = h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Provenance: "cmp_i8",
		Script:    a4Script("artifact model.pkl 10", "artifact extra.bin 10"),
		Artifacts: []domain.SandboxedArtifactDecl{{Name: "model.pkl"}}})
	if res.Status != domain.SandboxedRunFailed || !strings.Contains(res.Cause, "undeclared artifact extra.bin") || err == nil {
		t.Errorf("undeclared: %+v", res)
	}
	// A declared artifact of 101 MiB -> failed naming the cap.
	res, err = h.run.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Provenance: "cmp_i8",
		Script:    a4Script("artifact big.parquet 105906176"),
		Artifacts: []domain.SandboxedArtifactDecl{{Name: "big.parquet"}}})
	if res.Status != domain.SandboxedRunFailed || !strings.Contains(res.Cause, "over the 104857600-byte artifact cap") || err == nil {
		t.Errorf("101 MiB: %+v", res)
	}
	if len(h.ledger.records()) != 1 {
		t.Errorf("failed runs recorded artifacts: %d records", len(h.ledger.records()))
	}
	h.assertNoRunFolders(t)
}

// X3 A long-running worker that crashes or breaches a limit mid-batch returns no
// partial outputs for that batch and is restarted by the kernel; a request
// against a worker whose artifact set changed is refused until it restarts (D4).
func TestA4_X3_WorkerCrashMidBatch(t *testing.T) {
	h := newA4Host(t, func(m *config.MethodsConfig) { m.MaxConcurrent = 4 })
	ctx := context.Background()
	first, err := h.run.RunBatch(ctx, a4Batch("model:x3", "A", a4Script("crash_on 2", "process"), a4Rows(1, 2)))
	if !a4BatchEnforceable(t, first, err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	crashed, err := h.run.RunBatch(ctx, a4Batch("model:x3", "A", a4Script("crash_on 2", "process"), a4Rows(1, 2)))
	if crashed.Status != domain.SandboxedRunFailed || len(crashed.Outputs) != 0 || !errors.Is(err, domain.ErrSandboxedRunFailed) {
		t.Fatalf("crash mid-batch: the caller gets an error and no rows: %+v %v", crashed, err)
	}
	next, err := h.run.RunBatch(ctx, a4Batch("model:x3", "A", a4Script("crash_on 2", "process"), a4Rows(3)))
	if err != nil || !next.Restarted || a4Process(t, next) == a4Process(t, first) {
		t.Fatalf("the next batch is served by a restarted worker: %+v %v", next, err)
	}
	// Artifact set changed while a request is queued -> that request refused.
	if _, err := h.run.RunBatch(ctx, a4Batch("model:x3q", "A", a4Script("sleep_on 2 2"), a4Rows(1))); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var queued domain.SandboxedBatchResult
	var queuedErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = h.run.RunBatch(ctx, a4Batch("model:x3q", "A", a4Script("sleep_on 2 2"), a4Rows(1)))
	}()
	time.Sleep(300 * time.Millisecond)
	go func() {
		defer wg.Done()
		queued, queuedErr = h.run.RunBatch(ctx, a4Batch("model:x3q", "A", a4Script("sleep_on 2 2"), a4Rows(1)))
	}()
	time.Sleep(300 * time.Millisecond)
	b, err := h.run.RunBatch(ctx, a4Batch("model:x3q", "B", a4Script("process"), a4Rows(1)))
	wg.Wait()
	if err != nil || !b.Restarted || string(b.Outputs["model"]) != `"model-B"` {
		t.Fatalf("set B: %+v %v", b, err)
	}
	if queued.Status != domain.SandboxedRunRefused || queued.Cause != domain.SandboxedCauseArtifactSetChanged ||
		!errors.Is(queuedErr, domain.ErrSandboxedRunRefused) {
		t.Fatalf("queued set-A request: status=%s cause=%q err=%v", queued.Status, queued.Cause, queuedErr)
	}
}
