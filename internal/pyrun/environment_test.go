package pyrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/pyenv"
)

// homePython hands out an interpreter whose home is a fixed folder.
type homePython struct{ home string }

func (h homePython) Interpreter() (pyenv.Interpreter, error) {
	return pyenv.Interpreter{Path: filepath.Join(h.home, "python"), Home: h.home}, nil
}

// countingStager counts snapshot requests (each is one launch attempt) and
// refuses them.
type countingStager struct{ n atomic.Int64 }

func (c *countingStager) StageSnapshot(context.Context, []domain.SandboxedRunFile, []string) (domain.StagedCall, error) {
	c.n.Add(1)
	return nil, errors.New("not staged in unit tests")
}

func writeBaseMarker(t *testing.T, dir string, in pyenv.Inputs) pyenv.Marker {
	t.Helper()
	m := pyenv.Marker{Kind: "base", ID: in.ID(), Inputs: in, Health: "ok"}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "generation.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

// ADR-0164 D5: the environment identity a computation stamp is keyed by is the
// current base generation's digest, its release-lock hash and platform, plus
// the BLAS probed once per generation.
func TestEnvironment_FromTheGenerationMarkerAndOneProbePerGeneration(t *testing.T) {
	home := t.TempDir()
	in := pyenv.Inputs{Platform: "windows-x86_64", PythonVersion: "3.12.13", LockSHA256: "lock-sha"}
	m := writeBaseMarker(t, home, in)
	st := &countingStager{}
	o := baseOptions()
	o.Python, o.Stager = homePython{home}, st
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}

	// The probe is a contained run: a host that cannot run it gives no
	// identity (and so no method runs), never a guessed one.
	if _, err := r.Environment(context.Background()); !errors.Is(err, domain.ErrSandboxedRunRefused) || st.n.Load() != 1 {
		t.Fatalf("probe refused: err %v, launches %d", err, st.n.Load())
	}

	// Once probed, the generation's BLAS is reused: no further launch.
	r.blas = map[string]string{m.ID: "openblas 0.3.29 Haswell"}
	env, err := r.Environment(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := domain.SandboxedEnvironment{Generation: in.ID(), ReleaseLock: "lock-sha", Platform: "windows-x86_64", BLAS: "openblas 0.3.29 Haswell"}
	if env != want || st.n.Load() != 1 {
		t.Fatalf("env %+v (launches %d), want %+v", env, st.n.Load(), want)
	}

	// A new generation (another lock) is another identity and probes again.
	writeBaseMarker(t, home, pyenv.Inputs{Platform: "windows-x86_64", PythonVersion: "3.12.13", LockSHA256: "lock-2"})
	if _, err := r.Environment(context.Background()); err == nil || st.n.Load() != 2 {
		t.Fatalf("a new generation must probe again: err %v, launches %d", err, st.n.Load())
	}
}

// A home without a base marker, or with one whose digest does not match its
// inputs, has no identity: refused, nothing launched.
func TestEnvironment_RefusesWithoutAValidBaseMarker(t *testing.T) {
	for name, write := range map[string]func(dir string){
		"missing": func(string) {},
		"layer": func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "generation.json"), []byte(`{"kind":"layer","id":"x"}`), 0o600)
		},
		"tampered": func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "generation.json"), []byte(`{"kind":"base","id":"not-the-digest","inputs":{"platform":"p"}}`), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			write(home)
			st := &countingStager{}
			o := baseOptions()
			o.Python, o.Stager = homePython{home}, st
			r, err := New(o)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Environment(context.Background()); !errors.Is(err, domain.ErrSandboxedRunRefused) || st.n.Load() != 0 {
				t.Fatalf("err %v, launches %d", err, st.n.Load())
			}
		})
	}
	if _, err := Unavailable(errors.New("no managed env")).Environment(context.Background()); !errors.Is(err, domain.ErrSandboxedRunRefused) {
		t.Fatalf("unavailable: %v", err)
	}
}
