// Package sandboxtest gives a test the kernel's sandboxed Python run (ADR-0164
// D4) over an interpreter the test names, so a fault that only the sandbox
// shows, such as a denied file read, fails the test. It is a test-support
// package (the net/http/httptest pattern, like app/migratetest): no production
// code imports it.
//
// Plugins ship Python methods and live in other modules, so they cannot reach
// internal/pyrun or internal/kernel. This is the narrow door, and it opens onto
// the composition the kernel boots with: the same runner, sandbox policy and
// stager, under the default limits of execution.methods. It is not a second way
// to build a run.
package sandboxtest

import (
	"os"
	"path/filepath"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/pyenv"
)

// TB is the part of testing.TB that New needs.
type TB interface {
	Helper()
	Cleanup(func())
	Fatalf(format string, args ...any)
}

// Python names the interpreter of the runs and what they can import.
type Python struct {
	// Path is the interpreter: a CPython 3.12 or later. Not the launcher of a
	// virtual environment: it starts another interpreter, in a folder the run
	// cannot read. Name that interpreter, and the environment's site-packages
	// folder in ModulePaths.
	Path string
	// Home is the folder tree the interpreter needs, which the run can read;
	// "" is the folder Path is in.
	Home string
	// ModulePaths are folders of Python packages, read-only for the run, in the
	// order the interpreter searches them after its own.
	ModulePaths []string
}

// New returns the kernel's sandboxed Python run over p, and closes it with the
// test. A machine that cannot enforce the containment refuses each run
// (domain.SandboxedCauseUnenforced), as a kernel on it would; the caller
// decides if its test then skips. A path of p that does not exist fails the
// test here, so it never looks like such a machine.
//
// On Windows the sandbox gives the Python runs' own capability read access to
// Home and ModulePaths, and leaves it there, as for a kernel's module folders.
func New(t TB, p Python) domain.SandboxedPythonRun {
	t.Helper()
	if p.Path == "" {
		t.Fatalf("sandboxtest: no Python interpreter given")
	}
	if p.Home == "" {
		p.Home = filepath.Dir(p.Path)
	}
	for _, path := range append([]string{p.Path, p.Home}, p.ModulePaths...) {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("sandboxtest: %v", err)
		}
	}
	// Not the test's own temporary folder: it carries the test's name, and the
	// runs' folders below it must stay short on Windows.
	root, err := os.MkdirTemp("", "sbxtest")
	if err != nil {
		t.Fatalf("sandboxtest: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) }) // best effort: a leftover temporary folder fails nothing
	cfg := config.DefaultConfig()
	cfg.Execution.Methods.WorkRoot = filepath.Join(root, "methods")
	cfg.Execution.Agents.Sandbox.WorkRoot = filepath.Join(root, "agents")
	run := kernel.NewSandboxedPythonRun(cfg, interpreter{pyenv.Interpreter{Path: p.Path, Home: p.Home}}, nil, nil, p.ModulePaths)
	t.Cleanup(func() { _ = run.Close() }) // best effort: Close never fails today
	return run
}

// interpreter is the environment gate of one fixed interpreter.
type interpreter struct{ i pyenv.Interpreter }

func (p interpreter) Interpreter() (pyenv.Interpreter, error) { return p.i, nil }
