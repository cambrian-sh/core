package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
)

// modulePathPlugin registers a read-only Python package folder, as premium
// registers its methods package (ENG-2586).
type modulePathPlugin struct{ dir string }

func (modulePathPlugin) Manifest() PluginManifest { return PluginManifest{ID: "module-path-test"} }
func (p modulePathPlugin) Register(r *Registry) error {
	return r.AddSandboxModulePath(p.dir)
}

func TestRegistry_AddSandboxModulePath(t *testing.T) {
	r := &Registry{}
	if err := r.AddSandboxModulePath("relative/python"); err == nil {
		t.Fatal("a relative module path must be refused")
	}
	dir := t.TempDir()
	for i := 0; i < 2; i++ {
		if err := r.AddSandboxModulePath(dir); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.modulePaths) != 1 || r.modulePaths[0] != filepath.Clean(dir) {
		t.Fatalf("module paths = %v, want one entry %s", r.modulePaths, dir)
	}
	if got := modulePaths([]string{dir, " "}, []string{dir, "/other"}); len(got) != 2 || got[0] != filepath.Clean(dir) {
		t.Fatalf("modulePaths = %v, want the configured folder first and no repeats", got)
	}
}

// ENG-2586 end to end through the kernel's own composition: a plugin registers a
// module folder at Register, applyPlugins carries it, newSandboxedPythonRun
// composes the run with it after execution.methods.module_paths, and a contained
// run (the stand-in interpreter, through the real sandbox) is handed both
// folders, can read the plugin's package and cannot write into it.
func TestA4_ModulePaths_PluginFolderReachesTheContainedRun(t *testing.T) {
	plugDir, err := os.MkdirTemp("", "a4mods")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(plugDir) })
	pkgFile := filepath.Join(plugDir, "cambrian_methods", "__init__.py")
	if err := os.MkdirAll(filepath.Dir(pkgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pkgFile, []byte("# methods package\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgDir, err := os.MkdirTemp("", "a4cfgmods")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(cfgDir) })

	composed, err := applyPlugins(Options{Plugins: []Plugin{modulePathPlugin{dir: plugDir}}})
	if err != nil {
		t.Fatal(err)
	}
	h := newA4HostWith(t, func(m *config.MethodsConfig) { m.ModulePaths = []string{cfgDir} }, composed.modulePaths)
	planted := filepath.Join(plugDir, "cambrian_methods", "planted.py")
	readKey, wroteKey := "read:"+pkgFile, "wrote:"+planted
	res, err := h.run.Run(context.Background(), domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunMethod, Label: "test:module-paths",
		Script: "#fixture: paths\n#fixture: read " + pkgFile + "\n#fixture: write " + planted + "\n",
		Outputs: []domain.SandboxedOutputField{{Name: "paths", Type: domain.SandboxedOutputArray},
			{Name: readKey, Type: domain.SandboxedOutputBoolean}, {Name: wroteKey, Type: domain.SandboxedOutputBoolean}},
	})
	if res.Status == domain.SandboxedRunRefused && res.Cause == domain.SandboxedCauseUnenforced {
		t.Skipf("this host cannot enforce the kernel-only tier: %s", res.Containment)
	}
	if err != nil || res.Status != domain.SandboxedRunSucceeded {
		t.Fatalf("run: %v %+v", err, res)
	}
	var paths []string
	if err := json.Unmarshal(res.Outputs["paths"], &paths); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || paths[0] != filepath.Clean(cfgDir) || paths[1] != filepath.Clean(plugDir) {
		t.Errorf("the run's module paths = %v, want [%s %s]", paths, cfgDir, plugDir)
	}
	if string(res.Outputs[readKey]) != "true" {
		t.Errorf("the run could not read the plugin's package: %s", res.Outputs[readKey])
	}
	if string(res.Outputs[wroteKey]) != "false" {
		t.Errorf("the run wrote into the read-only module folder")
	}
	if _, err := os.Stat(planted); err == nil {
		t.Error("planted.py exists in the module folder")
	}
	h.assertNoRunFolders(t)
}

// A configured module folder that does not exist refuses every run at boot,
// naming the folder, instead of running without the code.
func TestA4_ModulePaths_MissingFolderRefusesEveryRun(t *testing.T) {
	missing := filepath.Join(os.TempDir(), "a4-no-such-module-folder-eng2586")
	cfg := config.DefaultConfig()
	cfg.Execution.Methods.WorkRoot = t.TempDir()
	cfg.Execution.Methods.ModulePaths = []string{missing}
	run := newSandboxedPythonRun(cfg, a4PythonGate{a4FakePython(t)}, nil, &a4Ledger{}, nil)
	t.Cleanup(func() { _ = run.Close() })
	res, err := run.Run(context.Background(), domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: "#fixture: set a=1"})
	if err == nil || res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseUnavailable {
		t.Fatalf("a missing module folder must refuse every run: %v %+v", err, res)
	}
}
