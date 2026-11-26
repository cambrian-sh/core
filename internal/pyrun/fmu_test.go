package pyrun

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0175 D13 (ENG-2789): a staged inputs folder holding an FMU, by name or
// by content, is refused; ordinary inputs pass.
func TestRefuseFMUs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.csv"), []byte("a\n1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := refuseFMUs(dir); err != nil {
		t.Fatalf("plain inputs refused: %v", err)
	}
	f, err := os.Create(filepath.Join(dir, "sub_led_1.bin"))
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	e, _ := w.Create("modelDescription.xml")
	_, _ = e.Write([]byte("<fmiModelDescription/>"))
	_ = w.Close()
	_ = f.Close()
	if err := refuseFMUs(dir); !errors.Is(err, domain.ErrFMUNotSupported) {
		t.Fatalf("an FMU by content passed: %v", err)
	}
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "pump.fmu"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := refuseFMUs(dir2); !errors.Is(err, domain.ErrFMUNotSupported) {
		t.Fatalf("an FMU by name passed: %v", err)
	}
}

// ADR-0175 D12: an environment installed from a lock other than the release
// lock is development-only; without a release lock to compare, none is.
func TestDevelopmentOnly(t *testing.T) {
	if developmentOnly("abc", "ABC") || !developmentOnly("abc", "def") || developmentOnly("", "def") {
		t.Fatal("development-only is the installed lock differing from the release lock")
	}
}
