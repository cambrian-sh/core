package config_test

// Acceptance test of ADR-0165 (datasets and model lifecycle, revision 2, accepted
// rev 2302) owned by the config package — written before the feature code (M4-T1,
// ENG-2374). Skips naming its M4 ticket; with CAMBRIAN_ACCEPTANCE_RED=1 it runs on
// and fails on the missing block. Field names are proposals M4-T2 may change.

import (
	"os"
	"reflect"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

// I2 (config half) The per-dataset staging cap (D2) and the events-per-parameter
// threshold that chooses the evaluation design (D5) live in a new `datasets` block
// of the execution config — a block, never a loose field on ExecutionConfig
// (AGENTS.md §3.4) — and are read in the same change (the stager's cap,
// stagedinputs acceptance I2; the design rule, Python U9).
func TestA5_I2_DatasetsConfigBlock(t *testing.T) {
	if os.Getenv("CAMBRIAN_ACCEPTANCE_RED") != "1" {
		t.Skip("pending ENG-2376 (M4-T2): no execution.datasets config block")
	}
	f, ok := reflect.TypeOf(config.ExecutionConfig{}).FieldByName("Datasets")
	if !ok {
		t.Fatal("ADR-0165 D2/D5: config.ExecutionConfig has no Datasets block")
	}
	if f.Type.Kind() != reflect.Struct {
		t.Fatalf("Datasets is %s; want a named block struct", f.Type.Kind())
	}
	if tag := f.Tag.Get("json"); tag != "datasets" {
		t.Fatalf("Datasets json tag = %q; want \"datasets\"", tag)
	}
	// Intended: the block carries the per-dataset staging cap (bytes) and the
	// events-per-parameter threshold, both with documented defaults, validated
	// (cap > 0, threshold > 0), and covered by the schema-version migration if
	// the layout changes (internal/config/execution_migrate.go).
	if f.Type.NumField() < 2 {
		t.Fatalf("Datasets block has %d fields; want at least the staging cap and the events-per-parameter threshold", f.Type.NumField())
	}
}
