package objects

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0185 D2 (ENG-3115): the link mode of the point-in-time reads.

func TestLinkMode_FixedAtConstructionConfirmedByDefault(t *testing.T) {
	if m := NewReader(nil, nil, nil).LinkMode(); m != domain.ObjectLinksConfirmed {
		t.Fatalf("default mode %q", m)
	}
	if m := NewReader(nil, nil, nil, WithCandidateLinks()).LinkMode(); m != domain.ObjectLinksConfirmedAndCandidate {
		t.Fatalf("study mode %q", m)
	}
}

func TestLinkMode_ConfirmedModeIsTodaysRule(t *testing.T) {
	for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed, domain.ObjectViewKnown} {
		for _, mode := range []string{"", domain.ObjectLinksConfirmed, "anything else"} {
			if got, want := linkAdmittedAsOfIn("l", "p.t", view, mode), linkConfirmedAsOfIn("l", "p.t", view); got != want {
				t.Fatalf("view %s mode %q: %s, want today's %s", view, mode, got, want)
			}
		}
		cand := linkAdmittedAsOfIn("l", "p.t", view, domain.ObjectLinksConfirmedAndCandidate)
		for _, w := range []string{linkConfirmedAsOfIn("l", "p.t", view), "l.state = 'candidate'", "l.retracted_at IS NULL", "l.valid_from", "l.valid_to"} {
			if !strings.Contains(cand, w) {
				t.Fatalf("view %s: candidate rule %s lacks %s", view, cand, w)
			}
		}
	}
}

// U2: the candidate mode is built in exactly one place, the kernel's study
// reader, and reached only through the study seam bound once on
// KernelServices.StudyObjects. Every other reader, and so every other
// caller of the point-in-time read (chat answers, list_objects, monitors,
// rules, actions, alias closure), reads confirmed links only.
func TestCandidateLinkReaderCallSites(t *testing.T) {
	want := []string{
		"app/boot_plugins.go: StudyObjectsSeam",
		"app/substrate.go: WithCandidateLinks",
		"app/substrate.go: studyObjectReads",
	}
	root := filepath.Join("..", "..")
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
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var name string
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			case *ast.Ident:
				name = fn.Name
			}
			switch name {
			case "WithCandidateLinks", "StudyObjectsSeam", "studyObjectReads":
				got = append(got, rel+": "+name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("candidate-link reader call sites:\n%s\nwant:\n%s\nA new caller needs ADR-0185's review: only the study layer reads candidate links.",
			strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
