package pyrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/pyenv"
	"github.com/cambrian-sh/core/internal/sandbox"
)

// envExitCode makes the test binary exit at once with that code (exitWith).
const envExitCode = "PYRUN_TEST_EXIT_CODE"

func TestMain(m *testing.M) {
	if c := os.Getenv(envExitCode); c != "" {
		n, _ := strconv.Atoi(c)
		os.Exit(n)
	}
	goleak.VerifyTestMain(m, goleak.Cleanup(func(int) {
		if fakePath != "" {
			_ = os.RemoveAll(filepath.Dir(fakePath))
		}
	}))
}

// Unit tests of the runner's own logic (ADR-0164 D4, ENG-2358): request
// validation, the declared-output schema, limit clamping, failure causes and
// the bounded queue. The real launches are in e2e_test.go.

func strictPolicy() *sandbox.Policy {
	tp := sandbox.TierPolicy{OnUnavailable: sandbox.OnUnavailableRefuse, Runner: sandbox.RunnerNative,
		ConfineFS: true, HideState: true, DenyNetwork: true}
	return &sandbox.Policy{Tiers: map[sandbox.Tier]sandbox.TierPolicy{sandbox.TierFirstParty: tp, sandbox.TierThirdParty: tp}}
}

func baseOptions() Options {
	return Options{Policy: strictPolicy(), Python: blockingPython{}, Stager: nopStager{},
		Limits:        domain.SandboxedRunLimits{CPUTime: time.Minute, WallClock: time.Minute, MemoryMB: 512},
		MaxConcurrent: 1, MaxQueued: 0, MaxOutputBytes: 1 << 20,
		MaxArtifactBytes: 1 << 20, WorkerBatchWallClock: time.Minute, WorkerIdle: time.Minute}
}

type nopStager struct{}

func (nopStager) StageSnapshot(context.Context, []domain.SandboxedRunFile, []string) (domain.StagedCall, error) {
	return nil, errors.New("not staged in unit tests")
}

// blockingPython holds a run's slot until release is closed, then refuses.
type blockingPython struct {
	entered chan struct{}
	release chan struct{}
}

func (b blockingPython) Interpreter() (pyenv.Interpreter, error) {
	if b.entered != nil {
		b.entered <- struct{}{}
		<-b.release
	}
	return pyenv.Interpreter{}, errors.New("no env in unit tests")
}

// New refuses every policy that would leave a run uncontained (§2.3: the
// enforcing dependency is a required constructor argument).
func TestNew_RefusesWithoutContainment(t *testing.T) {
	if _, err := New(baseOptions()); err != nil {
		t.Fatalf("a strict policy must build: %v", err)
	}
	cases := map[string]func(o *Options){
		"nil policy":      func(o *Options) { o.Policy = nil },
		"nil python":      func(o *Options) { o.Python = nil },
		"nil stager":      func(o *Options) { o.Stager = nil },
		"disabled policy": func(o *Options) { o.Policy.Disabled = true },
		"no cpu limit":    func(o *Options) { o.Limits.CPUTime = 0 },
		"no wall limit":   func(o *Options) { o.Limits.WallClock = 0 },
		"no memory limit": func(o *Options) { o.Limits.MemoryMB = 0 },
		"no slots":        func(o *Options) { o.MaxConcurrent = 0 },
		"no output cap":   func(o *Options) { o.MaxOutputBytes = 0 },
		"no artifact cap": func(o *Options) { o.MaxArtifactBytes = 0 },
		"no idle limit":   func(o *Options) { o.WorkerIdle = 0 },
		"network allowed": func(o *Options) {
			tp := o.Policy.Tiers[sandbox.TierThirdParty]
			tp.DenyNetwork = false
			o.Policy.Tiers[sandbox.TierThirdParty] = tp
		},
		"writes unconfined": func(o *Options) {
			tp := o.Policy.Tiers[sandbox.TierFirstParty]
			tp.ConfineFS = false
			o.Policy.Tiers[sandbox.TierFirstParty] = tp
		},
		"degrade tier": func(o *Options) {
			tp := o.Policy.Tiers[sandbox.TierFirstParty]
			tp.OnUnavailable = sandbox.OnUnavailableDegrade
			o.Policy.Tiers[sandbox.TierFirstParty] = tp
		},
		"missing tier": func(o *Options) { delete(o.Policy.Tiers, sandbox.TierThirdParty) },
		// ENG-2586: a module folder that is relative or absent refuses, never runs without it.
		"relative module path": func(o *Options) { o.ModulePaths = []string{"methods/python"} },
		"missing module path": func(o *Options) {
			o.ModulePaths = []string{filepath.Join(os.TempDir(), "pyrun-no-such-module-folder-eng2586")}
		},
	}
	for name, mut := range cases {
		o := baseOptions()
		mut(&o)
		if _, err := New(o); err == nil {
			t.Errorf("%s: New must refuse", name)
		}
	}
}

func TestValidate_RefusesMalformedRequests(t *testing.T) {
	ok := domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Module: "cambrian_methods.imr"}
	if err := validate(ok); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}
	bad := map[string]domain.SandboxedRunRequest{
		"no kind":         {Module: "m"},
		"both entries":    {Kind: domain.SandboxedRunExploratory, Module: "m", Script: "x"},
		"no entry":        {Kind: domain.SandboxedRunExploratory},
		"bad module":      {Kind: domain.SandboxedRunMethod, Module: "os; import x"},
		"dup output":      {Kind: domain.SandboxedRunMethod, Module: "m", Outputs: []domain.SandboxedOutputField{{Name: "a", Type: "number"}, {Name: "a", Type: "number"}}},
		"bad type":        {Kind: domain.SandboxedRunMethod, Module: "m", Outputs: []domain.SandboxedOutputField{{Name: "a", Type: "float"}}},
		"reserved file":   {Kind: domain.SandboxedRunMethod, Module: "m", Files: []domain.SandboxedRunFile{{Name: ParametersFile}}},
		"bad parameters":  {Kind: domain.SandboxedRunMethod, Module: "m", Parameters: json.RawMessage("{")},
		"negative limits": {Kind: domain.SandboxedRunMethod, Module: "m", Limits: domain.SandboxedRunLimits{MemoryMB: -1}},
	}
	for name, req := range bad {
		if err := validate(req); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
	r, err := New(baseOptions())
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(context.Background(), bad["no entry"])
	if !errors.Is(err, domain.ErrSandboxedRunRefused) || res.Status != domain.SandboxedRunRefused ||
		!strings.HasPrefix(res.Cause, domain.SandboxedCauseInvalid) {
		t.Fatalf("invalid request: %+v %v", res, err)
	}
}

func TestValidateOutputs_DeclaredTypesOnly(t *testing.T) {
	decl := []domain.SandboxedOutputField{
		{Name: "mean", Type: domain.SandboxedOutputNumber},
		{Name: "n", Type: domain.SandboxedOutputInteger},
		{Name: "label", Type: domain.SandboxedOutputString},
		{Name: "ok", Type: domain.SandboxedOutputBoolean},
		{Name: "xs", Type: domain.SandboxedOutputArray},
		{Name: "meta", Type: domain.SandboxedOutputObject, Optional: true},
	}
	good := `{"mean": 1.5, "n": 3, "label": "a", "ok": true, "xs": [1]}`
	out, cause := ValidateOutputs([]byte(good), decl)
	if cause != "" || string(out["mean"]) != "1.5" || len(out) != 5 {
		t.Fatalf("valid outputs: %v %q", out, cause)
	}
	for body, want := range map[string]string{
		`{"mean": "abc", "n": 3, "label": "a", "ok": true, "xs": []}`:     "schema: mean",
		`{"mean": 1, "n": 3.5, "label": "a", "ok": true, "xs": []}`:       "schema: n",
		`{"mean": 1, "n": 3, "label": 1, "ok": true, "xs": []}`:           "schema: label",
		`{"mean": 1, "n": 3, "label": "a", "ok": "yes", "xs": []}`:        "schema: ok",
		`{"mean": 1, "n": 3, "label": "a", "ok": true, "xs": {}}`:         "schema: xs",
		`{"n": 3, "label": "a", "ok": true, "xs": []}`:                    "schema: mean: missing",
		`{"mean": 1, "n": 3, "label": "a", "ok": true, "xs": [], "z": 1}`: "schema: z: not a declared output",
		`[1, 2]`: "schema: outputs.json is not a JSON object",
	} {
		if _, cause := ValidateOutputs([]byte(body), decl); !strings.HasPrefix(cause, want) {
			t.Errorf("%s: cause %q, want prefix %q", body, cause, want)
		}
	}
}

func TestLimitsFor_LowersNeverRaises(t *testing.T) {
	r, err := New(baseOptions())
	if err != nil {
		t.Fatal(err)
	}
	l := r.limitsFor(domain.SandboxedRunLimits{CPUTime: time.Second, WallClock: time.Hour, MemoryMB: 4096})
	if l.CPUTime != time.Second || l.WallClock != time.Minute || l.MemoryMB != 512 {
		t.Fatalf("limits: %+v", l)
	}
	if l := r.limitsFor(domain.SandboxedRunLimits{}); l != r.o.Limits {
		t.Fatalf("zero request limits must keep the configured ones: %+v", l)
	}
}

func TestExitCause(t *testing.T) {
	if c := exitCause(nil, "", "", false); c != "" {
		t.Fatalf("clean exit: %q", c)
	}
	if c := exitCause(errors.New("x"), "memory: the process tree reached its 128 MiB limit", "", false); !strings.HasPrefix(c, "memory:") {
		t.Fatalf("kill reason must win: %q", c)
	}
	err := exec.Command(goExe(t), "tool", "-nonexistent-flag-xyz").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Skipf("could not get a non-zero exit: %v", err)
	}
	if c := exitCause(err, "", "", false); c != "exit "+itoa(ee.ExitCode()) {
		t.Fatalf("exit cause %q", c)
	}
	if c := exitCause(err, "", "Traceback…\nMemoryError\n", false); !strings.HasPrefix(c, domain.SandboxedCauseMemory) {
		t.Fatalf("MemoryError cause %q", c)
	}
}

// CAMBR-DF186: bubblewrap reports a run killed by SIGXCPU (the CPU-time soft
// limit) as exit 128+SIGXCPU; with a CPU-time limit that exit names the
// limit, without one it stays a plain exit code. Windows has no SIGXCPU:
// there every exit code stays a plain one.
func TestExitCause_CPUSignalAsWrapperExitCode(t *testing.T) {
	n := 0
	for s := 1; s < 65; s++ {
		if isCPUSignal(syscall.Signal(s)) {
			n = s
			break
		}
	}
	if n == 0 && runtime.GOOS != "windows" {
		t.Fatal("no signal is named as the CPU-time signal on this platform")
	}
	code := 128 + n
	if n == 0 {
		code = 152 // SIGXCPU's number on Linux
	}
	err := exitWith(t, code)
	want := "exit " + strconv.Itoa(code)
	if c := exitCause(err, "", "", true); n > 0 && !strings.HasPrefix(c, domain.SandboxedCauseCPUTime) {
		t.Fatalf("%s with a CPU-time limit: cause %q", want, c)
	} else if n == 0 && c != want {
		t.Fatalf("%s on a platform without SIGXCPU: cause %q", want, c)
	}
	if c := exitCause(err, "", "", false); c != want {
		t.Fatalf("%s without a CPU-time limit: cause %q", want, c)
	}
	if c := exitCause(exitWith(t, 137), "", "", true); c != "exit 137" {
		t.Fatalf("exit 137 (SIGKILL) is not a CPU-time cause: %q", c)
	}
}

// exitWith runs this test binary as a process that exits with code (TestMain
// reads envExitCode) and returns its wait error.
func exitWith(t *testing.T, code int) error {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), envExitCode+"="+strconv.Itoa(code))
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != code {
		t.Fatalf("could not get exit %d: %v", code, err)
	}
	return err
}

func TestNetworkAttempts(t *testing.T) {
	got := networkAttempts("x\n" + NetworkAttemptPrefix + "socket.connect (('127.0.0.1', 5432),)\nTraceback\n")
	if len(got) != 1 || !strings.Contains(got[0], "5432") {
		t.Fatalf("attempts: %v", got)
	}
}

// ADR-0164 D4 / I2 (queue): with max_concurrent runs holding a slot and
// max_queued waiting, the next run is refused queue_full at once; a waiting
// run gets a slot when one frees; a cancelled waiter leaves the queue.
func TestRun_BoundedQueue(t *testing.T) {
	bp := blockingPython{entered: make(chan struct{}), release: make(chan struct{})}
	o := baseOptions()
	o.Python, o.MaxConcurrent, o.MaxQueued = bp, 2, 1
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	req := domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Module: "m"}
	var wg sync.WaitGroup
	results := make(chan domain.SandboxedRunResult, 3)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _ := r.Run(context.Background(), req)
			results <- res
		}()
		<-bp.entered // holds a slot
	}
	wg.Add(1)
	go func() { // the one allowed to wait
		defer wg.Done()
		res, _ := r.Run(context.Background(), req)
		results <- res
	}()
	deadline := time.Now().Add(5 * time.Second)
	for r.waiting.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if r.waiting.Load() != 1 {
		t.Fatalf("waiting = %d, want 1", r.waiting.Load())
	}
	res, err := r.Run(context.Background(), req)
	if res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseQueueFull || !errors.Is(err, domain.ErrSandboxedRunRefused) {
		t.Fatalf("over the queue: %+v %v", res, err)
	}
	// A cancelled request does not take the queue place for ever.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res, _ := r.Run(ctx, req); res.Cause != domain.SandboxedCauseQueueFull {
		t.Fatalf("queue still full, a cancelled request is refused queue_full first: %+v", res)
	}
	close(bp.release)
	<-bp.entered // the waiter got a slot
	wg.Wait()
	close(results)
	n := 0
	for res := range results {
		n++
		if res.Cause != domain.SandboxedCauseUnavailable {
			t.Errorf("run past the queue: %+v", res)
		}
	}
	if n != 3 || r.Peak() != 2 {
		t.Fatalf("runs %d, peak %d (want 3, 2)", n, r.Peak())
	}
}

// A waiting run whose ctx ends leaves the queue, refused cancelled.
func TestRun_CancelledWhileQueued(t *testing.T) {
	bp := blockingPython{entered: make(chan struct{}), release: make(chan struct{})}
	o := baseOptions()
	o.Python, o.MaxConcurrent, o.MaxQueued = bp, 1, 4
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	req := domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Module: "m"}
	done := make(chan struct{})
	go func() { _, _ = r.Run(context.Background(), req); close(done) }()
	<-bp.entered
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res, _ := r.Run(ctx, req)
	if res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseCancelled || r.waiting.Load() != 0 {
		t.Fatalf("cancelled waiter: %+v waiting=%d", res, r.waiting.Load())
	}
	close(bp.release)
	<-done
}

func TestUnavailable_RefusesEveryRun(t *testing.T) {
	res, err := Unavailable(errors.New("no managed env")).Run(context.Background(), domain.SandboxedRunRequest{})
	if res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseUnavailable ||
		!errors.Is(err, domain.ErrSandboxedRunRefused) || !strings.Contains(err.Error(), "no managed env") {
		t.Fatalf("%+v %v", res, err)
	}
}

// ENG-3074: every run holds the Python runs' own runtime capability, never the
// agents', and its interpreter home counts as pre-granted only when the
// generation was pre-granted to that capability.
func TestSpec_PythonRunCapability(t *testing.T) {
	o := baseOptions()
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	for _, kind := range []domain.SandboxedRunKind{domain.SandboxedRunMethod, domain.SandboxedRunExploratory} {
		for _, tc := range []struct {
			interp pyenv.Interpreter
			want   bool
		}{
			{pyenv.Interpreter{Path: filepath.Join(home, "python"), Home: home, Granted: true}, false},
			{pyenv.Interpreter{Path: filepath.Join(home, "python"), Home: home, Granted: true, PythonRunGranted: true}, true},
		} {
			spec, err := r.spec(kind, o.Limits, tc.interp, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if spec.Agent.RuntimeCapability != sandbox.RuntimePythonRun {
				t.Fatalf("%s: runtime capability %q, want %q", kind, spec.Agent.RuntimeCapability, sandbox.RuntimePythonRun)
			}
			if b := spec.Agent.Binds[0]; b.Path != home || b.Granted != tc.want {
				t.Fatalf("%s: home bind %+v, want Granted=%v for %+v", kind, b, tc.want, tc.interp)
			}
		}
	}
}

// ENG-2586: each module folder is a read-only bind of every run (never writable,
// never private to one run) and goes to the bootstrap in run.json's paths.
func TestModulePaths_BoundReadOnlyAndLaidOut(t *testing.T) {
	mods := t.TempDir()
	o := baseOptions()
	o.ModulePaths = []string{mods}
	r, err := New(o)
	if err != nil {
		t.Fatalf("an existing absolute module folder must build: %v", err)
	}
	for _, kind := range []domain.SandboxedRunKind{domain.SandboxedRunMethod, domain.SandboxedRunExploratory} {
		spec, err := r.spec(kind, o.Limits, pyenv.Interpreter{Path: filepath.Join(t.TempDir(), "python")}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, b := range spec.Agent.Binds {
			if b.Path == mods {
				found = true
				if b.Write || b.Private {
					t.Errorf("%s: module folder bind = %+v, want read-only and shared", kind, b)
				}
			}
		}
		if !found {
			t.Errorf("%s: the module folder is not bound: %+v", kind, spec.Agent.Binds)
		}
	}
	work := t.TempDir()
	if err := r.layOut(work, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Module: "pkg.mod"}, t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(work, runDirName, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(b, &meta); err != nil || len(meta.Paths) != 1 || meta.Paths[0] != mods {
		t.Fatalf("run.json paths = %v (%v), want [%s]", meta.Paths, err, mods)
	}
	if !strings.Contains(bootstrap, `_r.get("paths")`) || !strings.Contains(bootstrap, "sys.path.append(_p)") {
		t.Fatal("the bootstrap does not append run.json's paths to sys.path")
	}
}
