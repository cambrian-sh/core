package config

import (
	"fmt"
	"time"
)

// DatasetsConfig is execution.datasets: the operations-brain datasets and model
// lifecycle (ADR-0165 D2, D5; M4-T2, ENG-2376). A new block rather than fields on
// ExecutionConfig or the ledger block (AGENTS.md §3.4). Every field is read at the
// composition root: MaxStagedBytes by app.wireStagedInputs (the stager's per-call
// cap on dataset parts staged by read-only link), RetentionHours by
// kernel.NewLedgerStack (the recorder's retention class for the dataset and model
// kinds), EventsPerParameterThreshold by app.buildKernelServices
// (KernelServices.Datasets, for the premium evaluation-design rule). Zero values
// take the documented defaults through the methods below, so an existing file
// needs no new keys (additive block: no schema-version change).
type DatasetsConfig struct {
	// MaxStagedBytes caps the dataset parts one sandboxed call may have staged by
	// read-only link (ADR-0165 D2: "a declared per-dataset cap"); a request over it
	// is refused by name. Linked parts do not count toward
	// execution.tools.staged_inputs.max_total_bytes, which bounds the bytes the
	// stager copies. 0 ⇒ 10 GiB.
	MaxStagedBytes int64 `json:"max_staged_bytes,omitempty"`
	// EventsPerParameterThreshold chooses the evaluation design (ADR-0165 D5):
	// events per model parameter at or above it → rolling-origin; below it → the
	// small-data path. 0 ⇒ 10 (the common events-per-variable rule of thumb).
	EventsPerParameterThreshold float64 `json:"events_per_parameter_threshold,omitempty"`
	// RetentionHours is the retention class of dataset_part, dataset_manifest and
	// model_version ledger entries. 0 (the default) keeps them until erased or
	// deleted by their owner — a live model must not lose its registry entry, nor
	// a cited snapshot its parts, to execution.ledger.retention_hours.
	RetentionHours int `json:"retention_hours,omitempty"`
}

// DefaultDatasetsMaxStagedBytes is MaxStagedBytes's default.
const DefaultDatasetsMaxStagedBytes int64 = 10 << 30

// DefaultEventsPerParameterThreshold is EventsPerParameterThreshold's default.
const DefaultEventsPerParameterThreshold = 10.0

// StagedCap is MaxStagedBytes with its default applied.
func (c DatasetsConfig) StagedCap() int64 {
	if c.MaxStagedBytes > 0 {
		return c.MaxStagedBytes
	}
	return DefaultDatasetsMaxStagedBytes
}

// EventsPerParameter is EventsPerParameterThreshold with its default applied.
func (c DatasetsConfig) EventsPerParameter() float64 {
	if c.EventsPerParameterThreshold > 0 {
		return c.EventsPerParameterThreshold
	}
	return DefaultEventsPerParameterThreshold
}

// Retention is RetentionHours as a duration; 0 = kept until erased.
func (c DatasetsConfig) Retention() time.Duration {
	return time.Duration(c.RetentionHours) * time.Hour
}

// validate checks execution.datasets: no negative value.
func (c DatasetsConfig) validate() []string {
	var errs []string
	if c.MaxStagedBytes < 0 {
		errs = append(errs, fmt.Sprintf("datasets.max_staged_bytes must be >= 0 (0 = default), got %d", c.MaxStagedBytes))
	}
	if c.EventsPerParameterThreshold < 0 {
		errs = append(errs, fmt.Sprintf("datasets.events_per_parameter_threshold must be >= 0 (0 = default), got %g", c.EventsPerParameterThreshold))
	}
	if c.RetentionHours < 0 {
		errs = append(errs, fmt.Sprintf("datasets.retention_hours must be >= 0 (0 = kept until erased), got %d", c.RetentionHours))
	}
	return errs
}
