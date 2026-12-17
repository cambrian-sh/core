package pyrun

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/pyenv"
	"github.com/cambrian-sh/core/internal/sandbox"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// End-to-end through the real path (ADR-0164 D4, ENG-2358): the real
// stagedinputs stager writes the snapshot, the real sandbox launches the run
// (Windows: Job Object + AppContainer; Linux: bubblewrap + ulimits) and the
// runner validates what comes back. The interpreter is testdata/fakepython,
// which follows the run protocol (see its doc); TestE2E_RealCPython runs the
// same path on a real CPython when CAMBRIAN_PYRUN_PYTHON_HOME names one.
//
// On a host whose sandbox cannot enforce the kernel-only tier (Linux without
// bubblewrap, a Windows host without AppContainer) every run is refused —
// which is itself the I2 refuse path; those tests then assert the refusal.

func goExe(t *testing.T) string {
	t.Helper()
	g, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH")
	}
	return g
}

func itoa(n int) string { return strconv.Itoa(n) }

var (
	fakeOnce sync.Once
	fakePath string
	fakeErr  error
)

// fakePython builds testdata/fakepython once into its own directory (the
// directory is shown read-only to every run as the interpreter's home).
func fakePython(t *testing.T) pyenv.Interpreter {
	t.Helper()
	g := goExe(t)
	fakeOnce.Do(func() {
		dir, err := os.MkdirTemp("", "pyrunfake")
		if err != nil {
			fakeErr = err
			return
		}
		name := "python"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		fakePath = filepath.Join(dir, name)
		cmd := exec.Command(g, "build", "-o", fakePath, "./testdata/fakepython")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeErr = errors.New(string(out))
		}
	})
	if fakeErr != nil {
		t.Fatalf("build fakepython: %v", fakeErr)
	}
	return pyenv.Interpreter{Path: fakePath, Home: filepath.Dir(fakePath)}
}

type fixedPython struct{ i pyenv.Interpreter }

func (f fixedPython) Interpreter() (pyenv.Interpreter, error) { return f.i, nil }

// e2eEnv is a kernel-shaped host: a hidden kernel directory with a secret, the
// run's work root, and the real stager.
type e2eEnv struct {
	root, secret string
	runner       *Runner
	policy       *sandbox.Policy
}

func newE2E(t *testing.T, interp pyenv.Interpreter, mut func(*Options)) e2eEnv {
	t.Helper()
	root, err := os.MkdirTemp("", "pyrun")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	kernel := filepath.Join(root, "kernel")
	secret := filepath.Join(kernel, "configs", "secret.key")
	if err := os.MkdirAll(filepath.Dir(secret), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "methods")
	tp := sandbox.TierPolicy{OnUnavailable: sandbox.OnUnavailableRefuse, Runner: sandbox.RunnerNative,
		ConfineFS: true, HideState: true, DenyNetwork: true, MemoryMB: 512, CPUTimeSec: 60,
		MaxProcesses: 8, MaxTasks: 64, ScratchMB: 256}
	third := tp
	third.LowPrivilege = true
	p := &sandbox.Policy{
		DefaultTier: sandbox.TierThirdParty,
		Tiers:       map[sandbox.Tier]sandbox.TierPolicy{sandbox.TierFirstParty: tp, sandbox.TierThirdParty: third},
		WorkRoot:    filepath.Join(work, "runs"),
		WorkdirEnv:  WorkdirEnv(runtime.GOOS),
		HidePaths:   []string{kernel, work},
	}
	o := Options{
		Policy: p, Python: fixedPython{interp},
		Stager:        stagedinputs.New(stagedinputs.Config{Root: filepath.Join(work, "staged"), MaxFiles: 8, MaxTotalBytes: 1 << 20}, nil),
		Limits:        domain.SandboxedRunLimits{CPUTime: time.Minute, WallClock: 2 * time.Minute, MemoryMB: 512},
		MaxConcurrent: 2, MaxQueued: 16, MaxOutputBytes: 1 << 20,
		MaxArtifactBytes: 1 << 20, WorkerBatchWallClock: 30 * time.Second, WorkerIdle: time.Minute,
	}
	if mut != nil {
		mut(&o)
	}
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return e2eEnv{root: root, secret: secret, runner: r, policy: p}
}

// enforceable reports whether this host's sandbox can enforce the run's tier;
// when it cannot, the run must have been refused unenforceable and started
// nothing (the I2 refuse path), and the caller stops.
func enforceable(t *testing.T, res domain.SandboxedRunResult, err error) bool {
	t.Helper()
	if res.Status == domain.SandboxedRunRefused && strings.HasPrefix(res.Cause, domain.SandboxedCauseUnenforced) {
		if !errors.Is(err, domain.ErrSandboxedRunRefused) {
			t.Fatalf("an unenforceable run must be refused with ErrSandboxedRunRefused: %v", err)
		}
		t.Logf("this host cannot enforce the kernel-only tier; the run was refused as required: %s", res.Containment)
		return false
	}
	return true
}

func script(lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString("#fixture: " + l + "\n")
	}
	return b.String()
}

func mustSucceed(t *testing.T, res domain.SandboxedRunResult, err error) {
	t.Helper()
	if err != nil || res.Status != domain.SandboxedRunSucceeded {
		t.Fatalf("run did not succeed: status=%s cause=%q err=%v\ncontainment: %s\nstderr: %s",
			res.Status, res.Cause, err, res.Containment, res.Stderr)
	}
}

func boolOut(t *testing.T, res domain.SandboxedRunResult, key string) bool {
	t.Helper()
	raw, ok := res.Outputs[key]
	if !ok {
		t.Fatalf("output %q missing: %v", key, res.Outputs)
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatalf("output %q: %v", key, err)
	}
	return b
}

func listen(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				select {
				case <-stop:
					return
				default:
					return
				}
			}
			_ = c.Close()
		}
	}()
	return ln.Addr().String(), func() { close(stop); _ = ln.Close() }
}

// I2 + I3 core: the run is offline (a connection to a listening loopback port
// fails inside the run and the attempt is reported), cannot read the kernel's
// state or write outside its working directory, sees exactly its staged inputs
// (read-only) and the parameters, runs with thread counts pinned to 1, and
// leaves no staged or working directory behind.
//
// Acceptance: "Given run_python with a staged input file, When the code
// writes to the input and opens a socket to a non-allowlisted host, Then both
// fail."
// Scenario: ENGINE-REQ-12 Sandbox cannot write inputs or reach the net
func TestE2E_OfflineConfinedStagedRun(t *testing.T) {
	env := newE2E(t, fakePython(t), nil)
	addr, stop := listen(t)
	defer stop()
	outside := filepath.Join(env.root, "outside.txt")
	req := domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunMethod, Label: "test:offline@1",
		Script: script("connect "+addr, "read "+env.secret, "write "+outside, "inputs series.csv",
			"write_input series.csv", "env OPENBLAS_NUM_THREADS,OMP_NUM_THREADS,MKL_NUM_THREADS"),
		Files:      []domain.SandboxedRunFile{{Name: "series.csv", Data: []byte("t,v\n1,2\n")}},
		Parameters: json.RawMessage(`{"alpha": 0.05}`),
		Outputs: []domain.SandboxedOutputField{
			{Name: "connected:" + addr, Type: "boolean"}, {Name: "read:" + env.secret, Type: "boolean"},
			{Name: "wrote:" + outside, Type: "boolean"}, {Name: "files", Type: "array"},
			{Name: "parameters", Type: "object"}, {Name: "content", Type: "string"},
			{Name: "inputs_dir", Type: "string"}, {Name: "wrote_input", Type: "boolean"}, {Name: "env", Type: "object"},
			{Name: "content_error", Type: "string", Optional: true},
		},
	}
	res, err := env.runner.Run(context.Background(), req)
	if !enforceable(t, res, err) {
		return
	}
	mustSucceed(t, res, err)
	assertKernelOnlyMechanism(t, res.Containment)
	if boolOut(t, res, "connected:"+addr) {
		t.Errorf("the run reached %s: it must be offline", addr)
	}
	if len(res.NetworkAttempts) != 1 || !strings.Contains(res.NetworkAttempts[0], addr) {
		t.Errorf("the connection attempt was not reported: %v", res.NetworkAttempts)
	}
	if boolOut(t, res, "read:"+env.secret) {
		t.Errorf("the run read the kernel's secret %s", env.secret)
	}
	if boolOut(t, res, "wrote:"+outside) && !privateTmp(res.Containment, outside) {
		t.Errorf("the run wrote outside its working directory: %s", outside)
	}
	// The guarantee: nothing the run writes outside its working directory
	// reaches the host.
	if _, err := os.Stat(outside); err == nil {
		t.Errorf("%s exists on the host", outside)
	}
	var files []string
	_ = json.Unmarshal(res.Outputs["files"], &files)
	if strings.Join(files, ",") != "parameters.json,series.csv" {
		t.Errorf("the run must see exactly its staged inputs, saw %v", files)
	}
	var content string
	_ = json.Unmarshal(res.Outputs["content"], &content)
	if content != "t,v\n1,2\n" {
		t.Errorf("staged content %q", content)
	}
	if string(res.Outputs["parameters"]) != `{"alpha":0.05}` {
		t.Errorf("parameters %s", res.Outputs["parameters"])
	}
	if boolOut(t, res, "wrote_input") {
		t.Errorf("the staged inputs must be read-only to the run")
	}
	var envOut map[string]string
	_ = json.Unmarshal(res.Outputs["env"], &envOut)
	for k, v := range envOut {
		if v != "1" {
			t.Errorf("%s = %q inside the run, want 1", k, v)
		}
	}
	var inputsDir string
	_ = json.Unmarshal(res.Outputs["inputs_dir"], &inputsDir)
	if _, err := os.Stat(inputsDir); !os.IsNotExist(err) {
		t.Errorf("the staged folder %s survived the run (err %v)", inputsDir, err)
	}
	assertNoRunFolders(t, env)
}

// privateTmp reports a path the run sees in a private, throwaway /tmp:
// bubblewrap mounts a fresh tmpfs at /tmp, so a write to a host temp path
// succeeds inside the sandbox and never reaches the host (CAMBR-DF187). The
// caller still checks the host.
func privateTmp(containment, path string) bool {
	if !strings.Contains(containment, "bwrap") {
		return false
	}
	rel, err := filepath.Rel("/tmp", path)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..")
}

// assertNoRunFolders: no working directory and no staged folder is left.
func assertNoRunFolders(t *testing.T, env e2eEnv) {
	t.Helper()
	for _, d := range []string{filepath.Join(env.root, "methods", "staged"), filepath.Join(env.root, "methods", "runs")} {
		var left []string
		_ = filepath.WalkDir(d, func(p string, de os.DirEntry, err error) error {
			if err == nil && p != d && de.IsDir() && (strings.HasPrefix(de.Name(), "run-") || strings.HasPrefix(de.Name(), "pyrun-")) {
				left = append(left, p)
			}
			return nil
		})
		if len(left) > 0 {
			t.Errorf("run folders left behind: %v", left)
		}
	}
}

// I2 limits + X1: CPU-time, wall-clock and memory limits end the run failed
// naming the limit; a non-zero exit is failed "exit N"; outputs that violate
// the declared schema are failed "schema: <field>"; a run that writes no
// declared outputs is failed. Each identical request runs again (nothing is
// cached by the run).
func TestE2E_LimitsAndFailureCauses(t *testing.T) {
	env := newE2E(t, fakePython(t), nil)
	cases := []struct {
		name   string
		script string
		limits domain.SandboxedRunLimits
		decl   []domain.SandboxedOutputField
		cause  string
	}{
		{"cpu", script("spin"), domain.SandboxedRunLimits{CPUTime: time.Second}, nil, domain.SandboxedCauseCPUTime},
		{"wall", script("sleep 30"), domain.SandboxedRunLimits{WallClock: 2 * time.Second}, nil, domain.SandboxedCauseWallClock},
		{"memory", script("hog"), domain.SandboxedRunLimits{MemoryMB: 128}, nil, domain.SandboxedCauseMemory},
		{"exit", script("exit 3"), domain.SandboxedRunLimits{}, nil, "exit 3"},
		{"schema", script(`set mean="abc"`), domain.SandboxedRunLimits{},
			[]domain.SandboxedOutputField{{Name: "mean", Type: domain.SandboxedOutputNumber}}, "schema: mean"},
		{"no outputs", script("raw_outputs -"), domain.SandboxedRunLimits{},
			[]domain.SandboxedOutputField{{Name: "mean", Type: domain.SandboxedOutputNumber}}, domain.SandboxedCauseNoOutputs},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Label: "test:" + c.name,
				Script: c.script, Limits: c.limits, Outputs: c.decl}
			for attempt := 0; attempt < 2; attempt++ {
				start := time.Now()
				res, err := env.runner.Run(context.Background(), req)
				if !enforceable(t, res, err) {
					return
				}
				if res.Status != domain.SandboxedRunFailed || !strings.HasPrefix(res.Cause, c.cause) ||
					!errors.Is(err, domain.ErrSandboxedRunFailed) {
					t.Fatalf("attempt %d: status=%s cause=%q err=%v (want failed %q)\nstderr: %s",
						attempt, res.Status, res.Cause, err, c.cause, res.Stderr)
				}
				if c.name == "wall" && time.Since(start) > 20*time.Second {
					t.Fatalf("the wall-clock limit did not stop the run in time (%s)", time.Since(start))
				}
				if res.Duration <= 0 {
					t.Fatalf("attempt %d: a failed run that is not re-run would carry no duration: %+v", attempt, res)
				}
			}
			assertNoRunFolders(t, env)
		})
	}
}

// I2 queue on the real path: max_concurrent 2, five runs → never more than 2
// at once, all succeed.
func TestE2E_ConcurrencyBound(t *testing.T) {
	env := newE2E(t, fakePython(t), func(o *Options) { o.MaxConcurrent = 2 })
	var wg sync.WaitGroup
	errs := make(chan string, 5)
	refusedRuns := 0
	var mu sync.Mutex
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := env.runner.Run(context.Background(), domain.SandboxedRunRequest{
				Kind: domain.SandboxedRunMethod, Script: script("sleep 1", "set ok=true"),
				Outputs: []domain.SandboxedOutputField{{Name: "ok", Type: "boolean"}}})
			if res.Status == domain.SandboxedRunRefused && strings.HasPrefix(res.Cause, domain.SandboxedCauseUnenforced) {
				mu.Lock()
				refusedRuns++
				mu.Unlock()
				return
			}
			if err != nil {
				errs <- res.Cause + ": " + res.Stderr
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if refusedRuns == 5 {
		t.Log("this host cannot enforce the kernel-only tier; every run was refused")
		return
	}
	if p := env.runner.Peak(); p > 2 || p < 1 {
		t.Fatalf("peak concurrent runs %d, want at most 2", p)
	}
}

// I2 refuse path: a host whose sandbox cannot enforce a wanted control refuses
// the run and starts nothing. A runner name no platform supports makes every
// control unavailable, on every host.
func TestE2E_RefusesWhenUnenforceable(t *testing.T) {
	marker := filepath.Join(os.TempDir(), "pyrun-refuse-marker")
	_ = os.Remove(marker)
	env := newE2E(t, fakePython(t), func(o *Options) {
		for tier, tp := range o.Policy.Tiers {
			tp.Runner = "no-such-runner"
			o.Policy.Tiers[tier] = tp
		}
	})
	res, err := env.runner.Run(context.Background(), domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunMethod, Script: script("write " + marker)})
	if res.Status != domain.SandboxedRunRefused || !strings.HasPrefix(res.Cause, domain.SandboxedCauseUnenforced) ||
		!errors.Is(err, domain.ErrSandboxedRunRefused) {
		t.Fatalf("status=%s cause=%q err=%v", res.Status, res.Cause, err)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Fatal("a refused run started a process")
	}
	assertNoRunFolders(t, env)
}

// I3 caps: an input over the declared size cap, a non-plain file name and a
// ledger id with no ledger are refused before launch, with nothing on disk.
func TestE2E_InputCapsRefuseBeforeLaunch(t *testing.T) {
	env := newE2E(t, fakePython(t), nil)
	for name, req := range map[string]domain.SandboxedRunRequest{
		"over cap":     {Files: []domain.SandboxedRunFile{{Name: "big.bin", Data: make([]byte, 2<<20)}}},
		"path name":    {Files: []domain.SandboxedRunFile{{Name: "../escape.csv", Data: []byte("x")}}},
		"ledger input": {LedgerInputs: []string{"led_0123456789abcdef"}},
		// ADR-0175 D13 (ENG-2789): an FMU never reaches a run.
		"fmu": {Files: []domain.SandboxedRunFile{{Name: "pump.fmu", Data: []byte("x")}}},
	} {
		req.Kind, req.Script = domain.SandboxedRunMethod, script("set ok=true")
		res, err := env.runner.Run(context.Background(), req)
		if res.Status != domain.SandboxedRunRefused || !strings.HasPrefix(res.Cause, domain.SandboxedCauseInputs) ||
			!errors.Is(err, domain.ErrSandboxedRunRefused) {
			t.Errorf("%s: status=%s cause=%q err=%v", name, res.Status, res.Cause, err)
		}
	}
	assertNoRunFolders(t, env)
}

// Exploratory code runs at the third-party tier, in its own launch (ADR-0164 D6).
func TestE2E_ExploratoryRunsAtThirdPartyTier(t *testing.T) {
	env := newE2E(t, fakePython(t), nil)
	res, err := env.runner.Run(context.Background(), domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunExploratory, Script: script("set ok=true"),
		Outputs: []domain.SandboxedOutputField{{Name: "ok", Type: "boolean"}}})
	if !enforceable(t, res, err) {
		return
	}
	mustSucceed(t, res, err)
	if !strings.Contains(res.Containment, "third-party") {
		t.Fatalf("containment %q", res.Containment)
	}
}

// assertKernelOnlyMechanism: the run's network is denied by the platform's
// kernel-only mechanism (Windows: an AppContainer with no network capability;
// Linux: bubblewrap's own network namespace), not merely reported.
func assertKernelOnlyMechanism(t *testing.T, containment string) {
	t.Helper()
	want := map[string]string{"windows": sandbox.MechanismAppContainer, "linux": "bwrap", "darwin": sandbox.MechanismSeatbelt}[runtime.GOOS]
	if want != "" && !strings.Contains(containment, want) {
		t.Errorf("containment %q does not name %s", containment, want)
	}
	if strings.Contains(containment, "degraded") || strings.Contains(containment, "REFUSED") {
		t.Errorf("containment %q", containment)
	}
}
