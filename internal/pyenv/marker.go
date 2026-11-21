package pyenv

import (
	"fmt"
	"path/filepath"
)

// ReadMarker reads the base generation marker (generation.json) of the
// generation directory dir: what a consumer that runs on the generation names
// it by (the sandboxed Python run's environment identity, ADR-0164 D5). A
// directory without a base marker, or a marker whose digest is not its
// inputs' digest, is an error.
func ReadMarker(dir string) (Marker, error) {
	var m Marker
	if err := readJSON(filepath.Join(dir, fileMarker), &m); err != nil {
		return Marker{}, err
	}
	if m.Kind != "base" {
		return Marker{}, fmt.Errorf("%s: marker kind %q is not a base generation", dir, m.Kind)
	}
	if m.ID == "" || m.ID != m.Inputs.ID() {
		return Marker{}, fmt.Errorf("%s: marker id does not match its inputs", dir)
	}
	return m, nil
}
