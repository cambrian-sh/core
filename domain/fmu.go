package domain

import (
	"archive/zip"
	"bytes"
	"errors"
	"strings"
)

// Customer FMUs are not supported (ADR-0175 D13; ENG-2789). A Functional
// Mock-up Unit is a zip archive holding a modelDescription.xml and native
// binaries for each platform it runs on. Native binaries break the wheels-only
// sandbox (ADR-0164 D4): nothing in it may run code that did not come from the
// hashed release lock. So an FMU is refused where bytes enter the platform
// (the artifact upload) and again where they enter a sandboxed run (staging).
// A later isolated runner (FMPy) needs its own decision.

// ErrFMUNotSupported: the content is an FMU.
var ErrFMUNotSupported = errors.New("FMUs are not supported: an FMU carries native binaries, which the wheels-only sandbox refuses (ADR-0175 D13)")

// fmuDescription is the file every FMU carries at its archive root (FMI 2.0
// and 3.0).
const fmuDescription = "modelDescription.xml"

// IsFMU reports whether a file is an FMU: named *.fmu, or a zip archive with
// modelDescription.xml at its root. The content is what counts; a renamed
// FMU is still one.
func IsFMU(name string, data []byte) bool {
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), ".fmu") {
		return true
	}
	if len(data) < 4 || !bytes.Equal(data[:4], []byte("PK\x03\x04")) {
		return false
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return false
	}
	for _, f := range zr.File {
		if f.Name == fmuDescription {
			return true
		}
	}
	return false
}
