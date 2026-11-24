package app

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/pyrun"
)

// TestPlatformScoringRunCallSites keeps the platform scoring run's fence where
// the owner put it (ADR-0165 D5, I3; ENG-2708 option A, 2026-11-24): the only
// run that stages held-back data is a separate port, built in one place and
// handed to plugins in one place, and nothing else in core touches it. A new
// site must be argued and added here; premium has its own call-site test for
// the plugin side (only its platform scoring run holds the port).
//
// Counted in every non-test file of the core module:
//   - a selector or composite-literal key named PlatformScoringRun (the port
//     type and the KernelServices field);
//   - a call of NewPlatform (pyrun's platform runner, stagedinputs' platform
//     stager), newPlatformScoringRun, StagePlatformSnapshot or
//     UnavailablePlatform.
func TestPlatformScoringRunCallSites(t *testing.T) {
	want := []string{
		"app/boot.go: domain.PlatformScoringRun",                       // the boot bundle's field
		"app/boot_plugins.go: key PlatformScoringRun",                  // KernelServices, handed to plugins
		"app/boot_plugins.go: newPlatformScoringRun()",                 // the one composition
		"app/options.go: domain.PlatformScoringRun",                    // the KernelServices field
		"app/sandboxed_python_run.go: domain.PlatformScoringRun",       // newPlatformScoringRun's result
		"app/sandboxed_python_run.go: pyrun.NewPlatform()",             // the runner
		"app/sandboxed_python_run.go: pyrun.UnavailablePlatform()",     // refuse-all when uncomposed
		"app/sandboxed_python_run.go: pyrun.UnavailablePlatform()",     // ... stager refused
		"app/sandboxed_python_run.go: pyrun.UnavailablePlatform()",     // ... runner refused
		"app/sandboxed_python_run.go: stagedinputs.NewPlatform()",      // the only platform stager
		"internal/pyrun/platform.go: domain.PlatformScoringRun",        // the implementation's assertion
		"internal/pyrun/platform.go: domain.PlatformScoringRun",        // UnavailablePlatform's result
		"internal/pyrun/platform.go: p.stager.StagePlatformSnapshot()", // the runner's stage step
	}
	root := ".." // the cambrian-core module root
	var got []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "domain/") {
			return nil // the port's own declaration
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				switch fn := x.Fun.(type) {
				case *ast.SelectorExpr:
					switch fn.Sel.Name {
					case "NewPlatform", "StagePlatformSnapshot", "UnavailablePlatform":
						got = append(got, rel+": "+exprString(fn)+"()")
					}
				case *ast.Ident:
					switch fn.Name {
					case "newPlatformScoringRun", "NewPlatform", "UnavailablePlatform":
						if !strings.HasPrefix(rel, "internal/pyrun/") || fn.Name != "NewPlatform" {
							got = append(got, rel+": "+fn.Name+"()")
						}
					}
				}
			case *ast.SelectorExpr:
				if x.Sel.Name == "PlatformScoringRun" {
					got = append(got, rel+": "+exprString(x))
				}
			case *ast.KeyValueExpr:
				if k, ok := x.Key.(*ast.Ident); ok && k.Name == "PlatformScoringRun" {
					got = append(got, rel+": key PlatformScoringRun")
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("platform scoring run sites changed (ADR-0165 D5, ENG-2708: the only run that stages held-back data).\n got: %q\nwant: %q", got, want)
	}
}

func exprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprString(x.X) + "." + x.Sel.Name
	}
	return "?"
}

// The composition (ENG-2708): over a composed runner the platform scoring run
// is pyrun's platform runner; over a run that could not be composed, every
// score is refused with the reason, never run some other way.
func TestNewPlatformScoringRun_ComposedOrRefusing(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Execution.Methods.WorkRoot = t.TempDir()
	run := newSandboxedPythonRun(cfg, a4PythonGate{a4FakePython(t)}, nil, &a4Ledger{}, nil)
	t.Cleanup(func() { _ = run.Close() })
	if _, ok := newPlatformScoringRun(cfg, run, &ledgerReaderHolder{}).(*pyrun.PlatformRunner); !ok {
		t.Fatal("over a composed runner the platform scoring run must be pyrun's platform runner")
	}
	req := domain.PlatformScoringRequest{Module: "m", ModelArtifacts: []string{"led_a"}, HeldBack: []string{"led_b"}}
	for name, p := range map[string]domain.PlatformScoringRun{
		"no runner": newPlatformScoringRun(cfg, pyrun.Unavailable(errors.New("no env")).(sandboxedRun), &ledgerReaderHolder{}),
		"no ledger": newPlatformScoringRun(cfg, run, nil),
	} {
		res, err := p.Score(context.Background(), req)
		if res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseUnavailable || !errors.Is(err, domain.ErrSandboxedRunRefused) {
			t.Errorf("%s: status %s cause %q err %v", name, res.Status, res.Cause, err)
		}
	}
}
