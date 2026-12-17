package pyrun

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/pyenv"
	"github.com/cambrian-sh/core/internal/sandbox"
)

// TestE2E_RealCPython runs the real bootstrap on a real CPython through the
// real sandbox (ADR-0164 D4, ENG-2358): the audit hook reports the connection
// attempt, the attempt fails (offline), the script reads its staged input and
// parameters, the thread variables are 1, and its typed outputs validate.
//
//	CAMBRIAN_PYRUN_PYTHON_HOME=<a CPython 3.12+ installation> go test -run RealCPython ./internal/pyrun/
//
// On Windows the installation's interpreter, DLLs and standard library (not
// site-packages) are copied into a fresh folder that first gets the agents'
// runtime read grant — what pyenv does for a managed generation (ADR-0157
// D7.7.5) — so the AppContainer can read it. Elsewhere the installation is
// used where it is.
func TestE2E_RealCPython(t *testing.T) {
	home := os.Getenv("CAMBRIAN_PYRUN_PYTHON_HOME")
	if home == "" {
		t.Skip("set CAMBRIAN_PYRUN_PYTHON_HOME to a CPython 3.12+ installation")
	}
	interp := realInterpreter(t, home)
	env := newE2E(t, interp, nil)
	addr, stop := listen(t)
	defer stop()
	host, port, _ := strings.Cut(addr, ":")
	src := `import json, os, socket
inputs = os.environ["CAMBRIAN_INPUTS"]
with open(os.path.join(inputs, "parameters.json"), encoding="utf-8") as f:
    params = json.load(f)
with open(os.path.join(inputs, "series.csv"), encoding="utf-8") as f:
    rows = [l for l in f.read().splitlines()[1:] if l]
vals = [float(r.split(",")[1]) for r in rows]
connected = True
try:
    s = socket.create_connection(("` + host + `", ` + port + `), timeout=3)
    s.close()
except OSError:
    connected = False
out = {"mean": sum(vals) / len(vals), "n": len(vals), "alpha": params["alpha"],
       "connected": connected, "threads": os.environ.get("OPENBLAS_NUM_THREADS", "") + os.environ.get("OMP_NUM_THREADS", "")}
with open(os.path.join(os.environ["CAMBRIAN_OUTPUTS"], "outputs.json"), "w", encoding="utf-8") as f:
    json.dump(out, f)
`
	res, err := env.runner.Run(context.Background(), domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunExploratory, Label: "test:real-cpython", Script: src,
		Files:      []domain.SandboxedRunFile{{Name: "series.csv", Data: []byte("t,v\n1,2\n2,4\n3,6\n")}},
		Parameters: json.RawMessage(`{"alpha": 0.05}`),
		Outputs: []domain.SandboxedOutputField{{Name: "mean", Type: "number"}, {Name: "n", Type: "integer"},
			{Name: "alpha", Type: "number"}, {Name: "connected", Type: "boolean"}, {Name: "threads", Type: "string"}},
	})
	if !enforceable(t, res, err) {
		return
	}
	mustSucceed(t, res, err)
	assertKernelOnlyMechanism(t, res.Containment)
	if string(res.Outputs["mean"]) != "4.0" || string(res.Outputs["n"]) != "3" || string(res.Outputs["threads"]) != `"11"` {
		t.Errorf("outputs %v", res.Outputs)
	}
	if boolOut(t, res, "connected") {
		t.Errorf("the real interpreter reached %s: the run must be offline", addr)
	}
	if len(res.NetworkAttempts) == 0 || !strings.Contains(strings.Join(res.NetworkAttempts, " "), port) {
		t.Errorf("the audit hook did not report the attempt: %v\nstderr: %s", res.NetworkAttempts, res.Stderr)
	}
	assertNoRunFolders(t, env)
}

func realInterpreter(t *testing.T, home string) pyenv.Interpreter {
	t.Helper()
	if runtime.GOOS != "windows" {
		for _, p := range []string{filepath.Join(home, "bin", "python3"), filepath.Join(home, "python3")} {
			if _, err := os.Stat(p); err == nil {
				return pyenv.Interpreter{Path: p, Home: home}
			}
		}
		t.Fatalf("no python3 under %s", home)
	}
	dst, err := os.MkdirTemp("", "pyrunpy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dst) })
	// The runs hold the Python runs' own capability (ENG-3074), never the
	// agents'; the copy is pre-granted to it like a managed generation.
	if err := sandbox.GrantPythonRunRuntimeRead(dst); err != nil {
		t.Fatalf("grant the Python run read ACE on %s: %v", dst, err)
	}
	ents, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		n := strings.ToLower(e.Name())
		if !e.IsDir() && (n == "python.exe" || strings.HasSuffix(n, ".dll")) {
			copyFile(t, filepath.Join(home, e.Name()), filepath.Join(dst, e.Name()))
		}
	}
	for _, d := range []string{"DLLs", "Lib"} {
		src := filepath.Join(home, d)
		_ = filepath.WalkDir(src, func(p string, de fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // best effort copy of a stdlib tree
			}
			rel, _ := filepath.Rel(src, p)
			if de.IsDir() && (strings.EqualFold(de.Name(), "site-packages") || de.Name() == "__pycache__" ||
				strings.EqualFold(de.Name(), "test") || strings.EqualFold(de.Name(), "idlelib") || strings.EqualFold(de.Name(), "tkinter")) {
				return filepath.SkipDir
			}
			target := filepath.Join(dst, d, rel)
			if de.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			copyFile(t, p, target)
			return nil
		})
	}
	return pyenv.Interpreter{Path: filepath.Join(dst, "python.exe"), Home: dst, PythonRunGranted: true}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestE2E_RealCPythonWorkerAndArtifacts runs the bootstrap's worker branch and
// an artifact output on a real CPython (ADR-0164 D4 revision 3, ENG-2379): the
// entry point's score(rows) serves several batches in one process, prints go
// to stderr (not the protocol), an exception in score fails that batch only
// and the next batch restarts; a one-shot run's declared artifact is recorded.
func TestE2E_RealCPythonWorkerAndArtifacts(t *testing.T) {
	home := os.Getenv("CAMBRIAN_PYRUN_PYTHON_HOME")
	if home == "" {
		t.Skip("set CAMBRIAN_PYRUN_PYTHON_HOME to a CPython 3.12+ installation")
	}
	led := &recLedger{}
	env := newE2E(t, realInterpreter(t, home), func(o *Options) { o.Ledger = led })
	defer env.runner.Close()
	ctx := context.Background()
	src := `import os
with open(os.path.join(os.environ["CAMBRIAN_INPUTS"], "model.txt"), encoding="utf-8") as f:
    MODEL = f.read()
print("loading the model")  # must not break the protocol
# A per-process identity: under bubblewrap every worker is PID 2.
PROCESS = int.from_bytes(os.urandom(6), "big")
def score(rows):
    if any(r.get("v") == -1 for r in rows):
        raise ValueError("planted")
    print("scoring", len(rows))
    return {"n": len(rows), "sum": float(sum(r["v"] for r in rows)), "model": MODEL, "process": PROCESS}
`
	proc := int64(0)
	for i, rows := range []json.RawMessage{rowsJSON(1, 2), rowsJSON(3), rowsJSON(-1), rowsJSON(4)} {
		res, err := env.runner.RunBatch(ctx, batchReq("model:real", "v1", src, rows))
		if !batchEnforceable(t, res, err) {
			return
		}
		switch i {
		case 0, 1:
			if err != nil {
				t.Fatalf("batch %d: %+v %v", i, res, err)
			}
			if p := processOf(t, res); proc == 0 {
				proc = p
			} else if p != proc {
				t.Errorf("batch %d in another process", i)
			}
		case 2:
			if res.Status != domain.SandboxedRunFailed || !strings.Contains(res.Cause, "ValueError: planted") {
				t.Fatalf("batch 2: %+v", res)
			}
		case 3:
			if err != nil || !res.Restarted || string(res.Outputs["model"]) != `"model-v1"` || string(res.Outputs["sum"]) != "4.0" {
				t.Fatalf("batch 3: %+v %v", res, err)
			}
		}
	}
	res, err := env.runner.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Provenance: "cmp_real",
		Script:    `import os` + "\n" + `open(os.path.join(os.environ["CAMBRIAN_OUTPUTS"], "model.pkl"), "wb").write(b"x" * 64)` + "\n",
		Artifacts: []domain.SandboxedArtifactDecl{{Name: "model.pkl"}}})
	mustSucceed(t, res, err)
	if len(res.Artifacts) != 1 || res.Artifacts[0].SizeBytes != 64 || len(led.records()) != 1 {
		t.Fatalf("artifacts %+v records %d", res.Artifacts, len(led.records()))
	}
}

// TestE2E_RealCPythonMethodPackages is the ADR-0164 D4 import smoke for the
// method packages of the base release lock (ENG-2359): statsmodels and
// lifelines import and fit inside the sandboxed run, offline, from wheels the
// lock pins by hash; duckdb (ADR-0165 D2, ENG-2378) writes and reads a Parquet
// file in the run's own folders; OR-Tools CP-SAT and HiGHS (ADR-0170 D3,
// ENG-2540) each solve a two-variable problem to its known optimum; SimPy
// (ADR-0170 D8, ENG-2546) runs a two-customer queue to its known end time. Run on
// demand (it installs the packages into the copied interpreter, from the network
// or uv's cache):
//
//	CAMBRIAN_PYRUN_PYTHON_HOME=<CPython 3.12 prefix> CAMBRIAN_PYRUN_METHOD_LOCK=<hashed requirements> \
//	  go test -run RealCPythonMethodPackages ./internal/pyrun/
//
// CAMBRIAN_PYRUN_METHOD_LOCK holds the method packages' lines of agents/base.lock
// (with their dependencies and hashes); uv must be on PATH. It installs with
// --link-mode copy, as pyenv does, so every file inherits the folder's grant.
func TestE2E_RealCPythonMethodPackages(t *testing.T) {
	home, lock := os.Getenv("CAMBRIAN_PYRUN_PYTHON_HOME"), os.Getenv("CAMBRIAN_PYRUN_METHOD_LOCK")
	if home == "" || lock == "" {
		t.Skip("set CAMBRIAN_PYRUN_PYTHON_HOME and CAMBRIAN_PYRUN_METHOD_LOCK")
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv not on PATH")
	}
	interp := realInterpreter(t, home)
	site := filepath.Join(interp.Home, "Lib", "site-packages")
	if runtime.GOOS != "windows" {
		site = filepath.Join(t.TempDir(), "site")
	}
	cmd := exec.Command(uv, "pip", "install", "--no-config", "--require-hashes", "--no-deps", "--only-binary", ":all:", "--link-mode", "copy",
		"--python", interp.Path, "--target", site, "-r", lock)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install the method packages: %v\n%s", err, out)
	}
	env := newE2E(t, interp, nil)
	src := `import json, os
import numpy as np
import statsmodels, statsmodels.api as sm
import lifelines
from lifelines import KaplanMeierFitter
import duckdb
import ortools
from ortools.sat.python import cp_model
import highspy
import simpy
m = cp_model.CpModel()
a, b = m.new_int_var(0, 10, "a"), m.new_int_var(0, 10, "b")
m.add(a + 2 * b <= 14)
m.add(3 * a - b >= 0)
m.add(a - b <= 2)
m.maximize(3 * a + 4 * b)
solver = cp_model.CpSolver()
solver.parameters.num_workers = 1
cp_status = solver.solve(m)
h = highspy.Highs()
h.setOptionValue("output_flag", False)
x, y_ = h.addVariable(0, 4), h.addVariable(1, 7)
h.addConstr(x + y_ <= 7)
h.maximize(x + y_ * 2)
lp_obj = h.getInfo().objective_function_value
sim = simpy.Environment()
desk = simpy.Resource(sim, capacity=1)
done = []
def customer(arrive, service):
    yield sim.timeout(arrive)
    with desk.request() as req:
        yield req
        yield sim.timeout(service)
    done.append(sim.now)
sim.process(customer(0, 3))
sim.process(customer(1, 2))
sim.run()
rng = np.random.default_rng(7)
x = np.arange(50, dtype=float)
y = 2.0 * x + 1.0 + rng.normal(0, 0.1, 50)
ols = sm.OLS(y, sm.add_constant(x)).fit()
km = KaplanMeierFitter().fit([5, 6, 6, 2, 4, 4, 7, 9], event_observed=[1, 0, 0, 1, 1, 1, 0, 1])
part = os.path.join(os.environ["CAMBRIAN_OUTPUTS"], "part.parquet").replace("\\", "/")
con = duckdb.connect()
con.execute(f"COPY (SELECT range AS x, range * 2 AS y FROM range(100)) TO '{part}' (FORMAT parquet)")
total = con.execute(f"SELECT sum(y) FROM read_parquet('{part}')").fetchone()[0]
con.close()
os.remove(part)
out = {"statsmodels": statsmodels.__version__, "lifelines": lifelines.__version__, "duckdb": duckdb.__version__,
       "ortools": ortools.__version__, "highspy_obj": float(lp_obj),
       "simpy": simpy.__version__, "simpy_end": float(max(done)),
       "cpsat_obj": float(solver.objective_value) if cp_status == cp_model.OPTIMAL else -1.0,
       "slope": float(ols.params[1]), "median": float(km.median_survival_time_), "parquet_sum": float(total)}
with open(os.path.join(os.environ["CAMBRIAN_OUTPUTS"], "outputs.json"), "w", encoding="utf-8") as f:
    json.dump(out, f)
`
	res, err := env.runner.Run(context.Background(), domain.SandboxedRunRequest{Kind: domain.SandboxedRunExploratory,
		Label: "test:method-packages", Script: src,
		Outputs: []domain.SandboxedOutputField{{Name: "statsmodels", Type: "string"}, {Name: "lifelines", Type: "string"},
			{Name: "duckdb", Type: "string"}, {Name: "slope", Type: "number"}, {Name: "median", Type: "number"},
			{Name: "parquet_sum", Type: "number"}, {Name: "ortools", Type: "string"}, {Name: "cpsat_obj", Type: "number"},
			{Name: "highspy_obj", Type: "number"}, {Name: "simpy", Type: "string"}, {Name: "simpy_end", Type: "number"}}})
	if !enforceable(t, res, err) {
		return
	}
	mustSucceed(t, res, err)
	assertKernelOnlyMechanism(t, res.Containment)
	var slope, parquetSum, cpsat, lp, simEnd float64
	_ = json.Unmarshal(res.Outputs["slope"], &slope)
	_ = json.Unmarshal(res.Outputs["parquet_sum"], &parquetSum)
	_ = json.Unmarshal(res.Outputs["cpsat_obj"], &cpsat)
	_ = json.Unmarshal(res.Outputs["highspy_obj"], &lp)
	_ = json.Unmarshal(res.Outputs["simpy_end"], &simEnd)
	// CP-SAT: max 3a + 4b s.t. a + 2b <= 14, 3a - b >= 0, a - b <= 2 is 34 at
	// (6, 4); HiGHS: max x + 2y s.t. x + y <= 7, 0 <= x <= 4, 1 <= y <= 7 is 14.
	// SimPy: one desk, customers at 0 (3 min) and 1 (2 min): the second leaves at 5.
	if string(res.Outputs["statsmodels"]) != `"0.15.0"` || string(res.Outputs["lifelines"]) != `"0.30.3"` ||
		string(res.Outputs["duckdb"]) != `"1.5.6"` || parquetSum != 9900 || slope < 1.99 || slope > 2.01 ||
		string(res.Outputs["ortools"]) != `"9.15.6755"` || cpsat != 34 || lp != 14 ||
		string(res.Outputs["simpy"]) != `"4.1.2"` || simEnd != 5 {
		t.Fatalf("outputs %v", res.Outputs)
	}
	t.Logf("method packages in the sandbox: %v (%s)", res.Outputs, res.Containment)

	// ADR-0164 D5: the environment identity's BLAS is probed through a
	// contained run on the real numeric stack. Only where the test owns the
	// interpreter's home (a copied folder on Windows) can it carry a marker.
	if runtime.GOOS == "windows" {
		writeBaseMarker(t, interp.Home, pyenv.Inputs{Platform: "windows-x86_64", PythonVersion: "3.12", LockSHA256: "test-lock"})
		e, err := env.runner.Environment(context.Background())
		if err != nil || !strings.Contains(strings.ToLower(e.BLAS), "openblas") || e.ReleaseLock != "test-lock" {
			t.Fatalf("environment %+v, %v", e, err)
		}
		t.Logf("environment identity: %+v", e)
	}
}

// TestE2E_RealCPythonModulePaths runs a module that lives in a registered
// read-only module folder (ENG-2586: how premium's methods package reaches the
// sandbox) on a real CPython through the real sandbox, as a method and as
// exploratory code: the module imports, reads its staged parameters and writes
// typed outputs, while a write into its own folder fails and the run stays
// offline.
//
//	CAMBRIAN_PYRUN_PYTHON_HOME=<a CPython 3.12+ installation> go test -run RealCPythonModulePaths ./internal/pyrun/
func TestE2E_RealCPythonModulePaths(t *testing.T) {
	home := os.Getenv("CAMBRIAN_PYRUN_PYTHON_HOME")
	if home == "" {
		t.Skip("set CAMBRIAN_PYRUN_PYTHON_HOME to a CPython 3.12+ installation")
	}
	interp := realInterpreter(t, home)
	mods, err := os.MkdirTemp("", "pyrunmods")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(mods) })
	pkg := filepath.Join(mods, "cambrian_e2e_pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "__init__.py"), []byte("SCALE = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := `import json, os
from cambrian_e2e_pkg import SCALE
with open(os.path.join(os.environ["CAMBRIAN_INPUTS"], "parameters.json"), encoding="utf-8") as f:
    x = json.load(f)["x"]
wrote = True
try:
    with open(os.path.join(os.path.dirname(__file__), "planted.txt"), "w") as f:
        f.write("x")
except OSError:
    wrote = False
with open(os.path.join(os.environ["CAMBRIAN_OUTPUTS"], "outputs.json"), "w", encoding="utf-8") as f:
    json.dump({"y": x * SCALE, "wrote_module_folder": wrote}, f)
`
	if err := os.WriteFile(filepath.Join(pkg, "double.py"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	env := newE2E(t, interp, func(o *Options) { o.ModulePaths = []string{mods} })
	for _, kind := range []domain.SandboxedRunKind{domain.SandboxedRunMethod, domain.SandboxedRunExploratory} {
		res, err := env.runner.Run(context.Background(), domain.SandboxedRunRequest{
			Kind: kind, Label: "test:module-paths", Module: "cambrian_e2e_pkg.double",
			Parameters: json.RawMessage(`{"x": 21}`),
			Outputs:    []domain.SandboxedOutputField{{Name: "y", Type: "integer"}, {Name: "wrote_module_folder", Type: "boolean"}},
		})
		if !enforceable(t, res, err) {
			return
		}
		mustSucceed(t, res, err)
		assertKernelOnlyMechanism(t, res.Containment)
		if string(res.Outputs["y"]) != "42" {
			t.Errorf("%s: outputs %v", kind, res.Outputs)
		}
		if boolOut(t, res, "wrote_module_folder") {
			t.Errorf("%s: the run wrote into the read-only module folder", kind)
		}
		if _, err := os.Stat(filepath.Join(pkg, "planted.txt")); err == nil {
			t.Errorf("%s: planted.txt exists in the module folder", kind)
		}
	}
	assertNoRunFolders(t, env)
}

// TestE2E_RealCPythonExcelInput reads an .xlsx input with pandas through the
// real sandbox as exploratory code — what run_python runs (ENG-2600: openpyxl
// joined the base lock so agents can read Excel files). The packages come
// from the repository's agents/base.lock at their pinned versions and hashes.
//
//	CAMBRIAN_PYRUN_PYTHON_HOME=<a CPython 3.12 installation> go test -run RealCPythonExcelInput ./internal/pyrun/
func TestE2E_RealCPythonExcelInput(t *testing.T) {
	home := os.Getenv("CAMBRIAN_PYRUN_PYTHON_HOME")
	if home == "" {
		t.Skip("set CAMBRIAN_PYRUN_PYTHON_HOME to a CPython 3.12 installation")
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv not on PATH")
	}
	lock, err := os.ReadFile(filepath.Join("..", "..", "agents", "base.lock"))
	if err != nil {
		t.Fatal(err)
	}
	reqs := lockEntries(t, string(lock), "openpyxl", "et-xmlfile", "pandas", "numpy", "python-dateutil", "pytz", "tzdata", "six")
	reqFile := filepath.Join(t.TempDir(), "excel.txt")
	if err := os.WriteFile(reqFile, []byte(reqs), 0o644); err != nil {
		t.Fatal(err)
	}
	interp := realInterpreter(t, home)
	site := filepath.Join(interp.Home, "Lib", "site-packages")
	if runtime.GOOS != "windows" {
		site = filepath.Join(t.TempDir(), "site")
	}
	cmd := exec.Command(uv, "pip", "install", "--no-config", "--require-hashes", "--no-deps", "--only-binary", ":all:", "--link-mode", "copy",
		"--python", interp.Path, "--target", site, "-r", reqFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install the base-lock pins: %v\n%s", err, out)
	}
	env := newE2E(t, interp, nil)
	src := `import json, os
import openpyxl
import pandas as pd
df = pd.read_excel(os.path.join(os.environ["CAMBRIAN_INPUTS"], "orders.xlsx"))
out = {"openpyxl": openpyxl.__version__, "rows": int(len(df)), "total": float(df["qty"].sum()),
       "columns": list(df.columns)}
with open(os.path.join(os.environ["CAMBRIAN_OUTPUTS"], "outputs.json"), "w", encoding="utf-8") as f:
    json.dump(out, f)
`
	res, err := env.runner.Run(context.Background(), domain.SandboxedRunRequest{Kind: domain.SandboxedRunExploratory,
		Label: "test:excel-input", Script: src,
		Files: []domain.SandboxedRunFile{{Name: "orders.xlsx", Data: minimalXLSX(t, [][]string{{"order", "qty"}, {"A-1", "3"}, {"A-2", "4.5"}})}},
		Outputs: []domain.SandboxedOutputField{{Name: "openpyxl", Type: "string"}, {Name: "rows", Type: "integer"},
			{Name: "total", Type: "number"}, {Name: "columns", Type: "array"}}})
	if !enforceable(t, res, err) {
		return
	}
	mustSucceed(t, res, err)
	assertKernelOnlyMechanism(t, res.Containment)
	if string(res.Outputs["openpyxl"]) != `"3.1.5"` || string(res.Outputs["rows"]) != "2" || string(res.Outputs["total"]) != "7.5" ||
		string(res.Outputs["columns"]) != `["order", "qty"]` {
		t.Fatalf("outputs %v", res.Outputs)
	}
	assertNoRunFolders(t, env)
}

// lockEntries returns the named projects' entries (pin line and hash lines)
// from a hashed lock, failing if one is missing.
func lockEntries(t *testing.T, lock string, names ...string) string {
	t.Helper()
	norm := func(s string) string { return strings.ToLower(strings.NewReplacer("_", "-", ".", "-").Replace(s)) }
	want := map[string]bool{}
	for _, n := range names {
		want[norm(n)] = true
	}
	var b strings.Builder
	found := map[string]bool{}
	keep := false
	for _, line := range strings.Split(strings.ReplaceAll(lock, "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "    "):
			if keep {
				b.WriteString(line + "\n")
			}
		case strings.Contains(line, "=="):
			name := norm(strings.TrimSpace(strings.SplitN(line, "==", 2)[0]))
			keep = want[name]
			if keep {
				found[name] = true
				b.WriteString(line + "\n")
			}
		default:
			keep = false
		}
	}
	for n := range want {
		if !found[n] {
			t.Fatalf("agents/base.lock pins no %s", n)
		}
	}
	return b.String()
}

// minimalXLSX builds a one-sheet workbook (inline strings, numbers where a cell
// parses as one) without any spreadsheet library.
func minimalXLSX(t *testing.T, rows [][]string) []byte {
	t.Helper()
	var sheet strings.Builder
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	for r, row := range rows {
		fmt.Fprintf(&sheet, `<row r="%d">`, r+1)
		for c, v := range row {
			ref := fmt.Sprintf("%c%d", 'A'+c, r+1)
			if _, err := strconv.ParseFloat(v, 64); err == nil {
				fmt.Fprintf(&sheet, `<c r="%s"><v>%s</v></c>`, ref, v)
			} else {
				fmt.Fprintf(&sheet, `<c r="%s" t="inlineStr"><is><t>%s</t></is></c>`, ref, v)
			}
		}
		sheet.WriteString(`</row>`)
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	parts := map[string]string{
		"[Content_Types].xml":        `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>`,
		"_rels/.rels":                `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
		"xl/workbook.xml":            `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Orders" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   sheet.String(),
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"[Content_Types].xml", "_rels/.rels", "xl/workbook.xml", "xl/_rels/workbook.xml.rels", "xl/worksheets/sheet1.xml"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(parts[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
