package sandboxtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// fakePython builds the stand-in interpreter of internal/pyrun, which follows
// the run protocol and answers "#fixture:" lines.
func fakePython(t *testing.T) string {
	t.Helper()
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH (needed to build the stand-in interpreter)")
	}
	path := filepath.Join(t.TempDir(), "python")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	cmd := exec.Command(gobin, "build", "-o", path, "../../internal/pyrun/testdata/fakepython")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fakepython: %v: %s", err, out)
	}
	return path
}

// tempDir is a folder a contained run can be given: t.TempDir's parents carry
// the test's name, which the sandbox's grants do not need.
func tempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "sandboxtest")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// enforced is false, with the refusal checked, on a machine whose sandbox
// cannot enforce the run's containment.
func enforced(t *testing.T, res domain.SandboxedRunResult, err error) bool {
	t.Helper()
	if res.Status != domain.SandboxedRunRefused || !strings.HasPrefix(res.Cause, domain.SandboxedCauseUnenforced) {
		return true
	}
	if !errors.Is(err, domain.ErrSandboxedRunRefused) || res.Containment == "" {
		t.Fatalf("a run this machine cannot contain must be refused with the reason: %v %+v", err, res)
	}
	t.Logf("this machine cannot contain the run; refused as required: %s", res.Containment)
	return false
}

// CAMBR-TK332: a script runs through the kernel's composition. It reads the
// package in its module folder and its staged input, cannot write into the
// module folder, cannot read a file it was not given and has no
// network.
func TestNew_RunsAScriptInTheKernelsSandbox(t *testing.T) {
	mods := tempDir(t)
	pkg := filepath.Join(mods, "a_package.py")
	if err := os.WriteFile(pkg, []byte("# a package\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr, planted := ln.Addr().String(), filepath.Join(mods, "planted.py")
	outside := filepath.Join(tempDir(t), "outside.txt")
	if err := os.WriteFile(outside, []byte("not given to the run"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The port a plugin gets from KernelServices.SandboxedPythonRun.
	var run domain.SandboxedPythonRun = New(t, Python{Path: fakePython(t), ModulePaths: []string{mods}})

	boolean := func(name string) domain.SandboxedOutputField {
		return domain.SandboxedOutputField{Name: name, Type: domain.SandboxedOutputBoolean}
	}
	res, err := run.Run(context.Background(), domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunMethod, Label: "test:sandboxtest",
		Files: []domain.SandboxedRunFile{{Name: "series.csv", Data: []byte("t,v\n1,2\n")}},
		Script: "#fixture: paths\n#fixture: read " + pkg + "\n#fixture: write " + planted +
			"\n#fixture: read " + outside + "\n#fixture: connect " + addr + "\n#fixture: inputs series.csv\n",
		Outputs: []domain.SandboxedOutputField{{Name: "paths", Type: domain.SandboxedOutputArray},
			{Name: "files", Type: domain.SandboxedOutputArray}, {Name: "content", Type: domain.SandboxedOutputString},
			{Name: "inputs_dir", Type: domain.SandboxedOutputString},
			{Name: "parameters", Type: domain.SandboxedOutputObject, Optional: true},
			boolean("read:" + pkg), boolean("read:" + outside), boolean("wrote:" + planted), boolean("connected:" + addr)},
	})
	if !enforced(t, res, err) {
		return
	}
	if err != nil || res.Status != domain.SandboxedRunSucceeded {
		t.Fatalf("run: %v\n%+v", err, res)
	}
	var paths []string
	if err := json.Unmarshal(res.Outputs["paths"], &paths); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != filepath.Clean(mods) {
		t.Errorf("module folders of the run = %v, want [%s]", paths, mods)
	}
	for name, want := range map[string]bool{"read:" + pkg: true, "read:" + outside: false, "wrote:" + planted: false, "connected:" + addr: false} {
		if got := string(res.Outputs[name]); got != strconv.FormatBool(want) {
			t.Errorf("%s = %s, want %v", name, got, want)
		}
	}
	if got := string(res.Outputs["content"]); got != `"t,v\n1,2\n"` {
		t.Errorf("the staged input reads %s", got)
	}
	if !strings.Contains(res.Containment, "network") {
		t.Errorf("containment %q does not name the network control", res.Containment)
	}
}

// failure is a TB that records Fatalf and stops the call, as testing.T does.
type failure struct {
	*testing.T
	msg string
}

func (f *failure) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	panic(f)
}

// CAMBR-TK332: a wrong interpreter or module folder fails the test at once. A
// run that refuses every request would look like a machine without a sandbox.
func TestNew_AWrongSetupFailsTheTest(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-there")
	python, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]Python{
		"no interpreter":      {},
		"missing interpreter": {Path: missing},
		"missing home":        {Path: python, Home: missing},
		"missing modules":     {Path: python, ModulePaths: []string{missing}},
	} {
		f := &failure{T: t}
		func() {
			defer func() {
				if r := recover(); r != nil && r != any(f) {
					panic(r)
				}
			}()
			New(f, p)
		}()
		if f.msg == "" {
			t.Errorf("%s: New did not fail the test", name)
		} else if (p.Path != "") && !strings.Contains(f.msg, "not-there") {
			t.Errorf("%s: the message does not name the path: %s", name, f.msg)
		}
	}
}

// CAMBR-TK332: only tests import this package.
func TestOnlyTestsImportThePackage(t *testing.T) {
	const self = `"github.com/cambrian-sh/core/app/sandboxtest"`
	files := 0
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, d fs.DirEntry, err error) error {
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
		files++
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, im := range f.Imports {
			if im.Path.Value == self {
				t.Errorf("%s imports the test package sandboxtest", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("walked %d files; the module root was not found", files)
	}
}
