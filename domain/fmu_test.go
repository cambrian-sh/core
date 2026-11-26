package domain

import (
	"archive/zip"
	"bytes"
	"testing"
)

func zipOf(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, n := range names {
		f, err := w.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte("x"))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// ADR-0175 D13 (ENG-2789): an FMU is recognised by its name or by its
// content (a zip with modelDescription.xml at the root), renamed or not; an
// ordinary zip or a file is not one.
func TestIsFMU(t *testing.T) {
	fmu := zipOf(t, "modelDescription.xml", "binaries/win64/pump.dll")
	for name, tc := range map[string]struct {
		name string
		data []byte
		want bool
	}{
		"named":           {"pump.FMU", nil, true},
		"content renamed": {"pump.zip", fmu, true},
		"no name":         {"", fmu, true},
		"plain zip":       {"data.zip", zipOf(t, "a.csv", "sub/modelDescription.xml"), false},
		"csv":             {"a.csv", []byte("a,b\n1,2\n"), false},
		"broken zip":      {"", []byte("PK\x03\x04garbage"), false},
	} {
		if got := IsFMU(tc.name, tc.data); got != tc.want {
			t.Errorf("%s: IsFMU = %v, want %v", name, got, tc.want)
		}
	}
}
