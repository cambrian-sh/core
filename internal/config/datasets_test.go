package config

import (
	"strings"
	"testing"
	"time"
)

// execution.datasets (ADR-0165 D2/D5, M4-T2): defaults through the accessors,
// negatives refused at load.
func TestDatasetsConfig_DefaultsAndValidation(t *testing.T) {
	var zero DatasetsConfig
	if zero.StagedCap() != 10<<30 || zero.EventsPerParameter() != 10 || zero.Retention() != 0 {
		t.Fatalf("defaults: cap %d, epp %g, retention %v", zero.StagedCap(), zero.EventsPerParameter(), zero.Retention())
	}
	set := DatasetsConfig{MaxStagedBytes: 1 << 20, EventsPerParameterThreshold: 20, RetentionHours: 48}
	if set.StagedCap() != 1<<20 || set.EventsPerParameter() != 20 || set.Retention() != 48*time.Hour {
		t.Fatalf("set values not applied: %+v", set)
	}
	if errs := set.validate(); len(errs) != 0 {
		t.Fatalf("valid block refused: %v", errs)
	}
	bad := DatasetsConfig{MaxStagedBytes: -1, EventsPerParameterThreshold: -2, RetentionHours: -3}
	errs := bad.validate()
	if len(errs) != 3 || !strings.Contains(strings.Join(errs, ";"), "datasets.max_staged_bytes") {
		t.Fatalf("negatives: %v", errs)
	}
}
