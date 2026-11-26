package pyrun

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/cambrian-sh/core/domain"
)

// refuseFMUs walks a staged inputs folder and refuses the run when any file
// is an FMU (ADR-0175 D13): named *.fmu, or a zip archive with
// modelDescription.xml at its root. Only zip files are opened as archives.
func refuseFMUs(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if domain.IsFMU(d.Name(), nil) || zipFMU(p) {
			return fmt.Errorf("staged input %s: %w", filepath.ToSlash(rel), domain.ErrFMUNotSupported)
		}
		return nil
	})
}

// zipFMU reports whether the file at p is a zip archive holding
// modelDescription.xml at its root.
func zipFMU(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	head := make([]byte, 4)
	_, err = io.ReadFull(f, head)
	_ = f.Close() // read-only; reopened below as an archive when it is one
	if err != nil || !bytes.Equal(head, []byte("PK\x03\x04")) {
		return false
	}
	zr, err := zip.OpenReader(p)
	if err != nil {
		return false
	}
	defer zr.Close()
	for _, e := range zr.File {
		if e.Name == "modelDescription.xml" {
			return true
		}
	}
	return false
}
