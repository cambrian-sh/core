package kernel

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/pyenv"
	"github.com/cambrian-sh/core/internal/pyrun"
	"github.com/cambrian-sh/core/internal/sandbox"
)

type fixedInterpreter struct{ i pyenv.Interpreter }

func (f fixedInterpreter) Interpreter() (pyenv.Interpreter, error) { return f.i, nil }

func TestModulePaths_ConfiguredFirstNoRepeats(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "other")
	if got := modulePaths([]string{dir, " "}, []string{dir, other}); !slices.Equal(got, []string{filepath.Clean(dir), other}) {
		t.Fatalf("modulePaths = %v, want the configured folder first and no repeats", got)
	}
}

// CAMBR-TK332: the one composition gives a runner over an interpreter, and
// refuses every run without one or with a module folder that does not exist.
func TestNewSandboxedPythonRun_ComposedOrRefusing(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Execution.Methods.WorkRoot = t.TempDir()
	py := fixedInterpreter{pyenv.Interpreter{Path: filepath.Join(t.TempDir(), "python")}}
	run := NewSandboxedPythonRun(cfg, py, nil, nil, []string{t.TempDir()})
	t.Cleanup(func() { _ = run.Close() })
	if _, ok := run.(*pyrun.Runner); !ok {
		t.Fatalf("composed %T, want the runner", run)
	}
	for name, r := range map[string]SandboxedRun{
		"no environment":   NewSandboxedPythonRun(cfg, nil, nil, nil, nil),
		"no module folder": NewSandboxedPythonRun(cfg, py, nil, nil, []string{filepath.Join(t.TempDir(), "missing")}),
	} {
		res, err := r.Run(context.Background(), domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: "pass"})
		if err == nil || res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseUnavailable {
			t.Errorf("%s: %v %+v, want every run refused", name, err, res)
		}
	}
}

// CAMBR-TK332: both tiers of the policy deny the network, confine writes, hide
// the kernel's folders and refuse when a control is missing.
func TestMethodsSandboxPolicy_RefusesWhatItCannotContain(t *testing.T) {
	cfg := config.DefaultConfig()
	kernelDir := t.TempDir()
	cfg.Execution.Agents.Sandbox.KernelDir = kernelDir
	m := cfg.Execution.Methods.WithDefaults()
	p := MethodsSandboxPolicy(cfg, m)
	for _, tier := range []sandbox.Tier{sandbox.TierFirstParty, sandbox.TierThirdParty} {
		tp, ok := p.Tiers[tier]
		if !ok || !tp.DenyNetwork || !tp.ConfineFS || !tp.HideState || tp.OnUnavailable != sandbox.OnUnavailableRefuse || tp.Runner != sandbox.RunnerNative {
			t.Errorf("tier %s: %+v", tier, tp)
		}
	}
	if !slices.Contains(p.HidePaths, kernelDir) {
		t.Errorf("hidden paths %v do not hold the kernel's folder", p.HidePaths)
	}
}
