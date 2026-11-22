//go:build windows

package sandbox

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ENG-2667: a confined third-party server (the filesystem server) must be able
// to write the root it declares, and only that root besides its workdir. Found
// live: every approved write_file failed with EPERM because only the workdir
// was labelled low-integrity.

func startWriteProbe(t *testing.T, p *Policy, root, target string) (string, Report) {
	t.Helper()
	spec := p.Resolve("files", "third-party", "", false, ServerSpec{Network: NetworkEgress, Root: root})
	proc, rep, err := Start(context.Background(), spec, fixture(t, "write", target))
	if err != nil {
		t.Fatalf("start: %v (report %+v)", err, rep)
	}
	defer func() { _ = proc.Close() }()
	line, err := bufio.NewReader(proc).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(line), rep
}

func TestWindowsDeclaredRootIsWritableUnderLowIntegrity(t *testing.T) {
	p := testPolicy(t)
	root := t.TempDir()
	line, rep := startWriteProbe(t, p, root, filepath.Join(root, "written.txt"))
	if line != "inside=true outside=true" {
		t.Fatalf("the declared root was not writable: %q (%s)", line, rep.Summary())
	}
	if b, err := os.ReadFile(filepath.Join(root, "written.txt")); err != nil || string(b) != "escaped" {
		t.Fatalf("file in the declared root: %q %v", b, err)
	}
	if !strings.Contains(strings.Join(rep.Notes, ";"), "declared root "+root) {
		t.Fatalf("report does not name the declared root: %v", rep.Notes)
	}
}

func TestWindowsDeclaredRootDoesNotWidenWritesBeyondIt(t *testing.T) {
	p := testPolicy(t)
	root := t.TempDir()
	sibling := filepath.Join(t.TempDir(), "escaped.txt")
	line, _ := startWriteProbe(t, p, root, sibling)
	if line != "inside=true outside=false" {
		t.Fatalf("a declared root widened writes outside it: %q", line)
	}
	// A folder the server did not declare stays closed even when it is the
	// root's sibling under the same parent.
	near := filepath.Join(filepath.Dir(root), "not-declared-"+filepath.Base(root))
	if err := os.Mkdir(near, 0o700); err != nil {
		t.Fatal(err)
	}
	line, _ = startWriteProbe(t, p, root, filepath.Join(near, "escaped.txt"))
	if line != "inside=true outside=false" {
		t.Fatalf("a sibling of the declared root became writable: %q", line)
	}
}

func TestWindowsDeclaredRootOverlappingKernelStateIsRefused(t *testing.T) {
	for name, layout := range map[string]func(state string) string{
		"root contains state": func(state string) string { return filepath.Dir(state) },
		"root inside state":   func(state string) string { return filepath.Join(state, "sub") },
		"root is state":       func(state string) string { return state },
	} {
		t.Run(name, func(t *testing.T) {
			p := testPolicy(t)
			state := filepath.Join(t.TempDir(), "configs")
			if err := os.MkdirAll(filepath.Join(state, "sub"), 0o700); err != nil {
				t.Fatal(err)
			}
			p.HidePaths = []string{state}
			// on_unavailable degrade must not let it through either.
			tp := p.Tiers[TierThirdParty]
			tp.OnUnavailable = OnUnavailableDegrade
			p.Tiers[TierThirdParty] = tp
			spec := p.Resolve("files", "third-party", "", false, ServerSpec{Network: NetworkEgress, Root: layout(state)})
			_, rep, err := Start(context.Background(), spec, fixture(t, "echo"))
			var re *RefusedError
			if !errors.As(err, &re) || !rep.Refused {
				t.Fatalf("want a refusal, got %v (%+v)", err, rep)
			}
			if !strings.Contains(strings.Join(rep.Missing, ";"), "overlaps the hidden kernel path") {
				t.Fatalf("refusal does not say why: %v", rep.Missing)
			}
		})
	}
}

func TestWindowsMissingDeclaredRootFailsTheStartNamingIt(t *testing.T) {
	p := testPolicy(t)
	root := filepath.Join(t.TempDir(), "absent")
	spec := p.Resolve("files", "third-party", "", false, ServerSpec{Network: NetworkEgress, Root: root})
	_, _, err := Start(context.Background(), spec, fixture(t, "echo"))
	if err == nil || !strings.Contains(err.Error(), root) {
		t.Fatalf("want a start error naming %s, got %v", root, err)
	}
}
