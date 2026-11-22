package domain

import (
	"context"
	"time"
)

// ObjectReadRecorder receives one sample per object read (GetObject, as-of
// GetObject, ListObjects, the batched read, ReadSeries) — the read metrics of
// ENG-2693. internal/telemetry implements it over OTel (the only package that
// may import OTel, scripts/check-separability.sh); app.NewSubstrate injects it
// into the object reader. Implementations must be safe for concurrent use.
type ObjectReadRecorder interface {
	// Enabled reports whether a sample would be recorded at all. The reader
	// skips its bookkeeping when it is false, so a kernel without an exporter
	// pays nothing per read.
	Enabled(ctx context.Context) bool
	// RecordObjectRead records one finished read.
	RecordObjectRead(ctx context.Context, s ObjectReadSample)
	// RecordObjectReadStatement records one history statement of a read (one
	// candidate family over one chunk of (entity, T) pairs).
	RecordObjectReadStatement(ctx context.Context, s ObjectReadStatementSample)
}

// ObjectReadStatementSample is one history statement inside a read: which
// family of rows it read, for which read, how long it took and how many rows
// it returned. Labels are bounded like ObjectReadSample's.
type ObjectReadStatementSample struct {
	// Family is observations, items, mints, links, confirmations or erased.
	Family string
	// Shape and View are the read's (ObjectReadSample).
	Shape, View string
	Duration    time.Duration
	// Rows is how many rows the statement returned (after the access check).
	Rows int64
}

// ObjectReadSample is one read. Every label is bounded: never an id, a value or
// caller text.
type ObjectReadSample struct {
	// Shape is point, list, batch or series.
	Shape string
	// View is "current" (no as-of time) or the internal history view name
	// (observed, reconstructed, known, known:estimate, known:admit), "unknown"
	// for a view the read refused.
	View string
	// Kind and Namespace are those of a kind the read resolved ("mixed" for a
	// batch over several kinds), else "unknown".
	Kind, Namespace string
	// Outcome is ok, not_found, invalid or error.
	Outcome  string
	Duration time.Duration
	// Candidates is how many readable candidate rows the read handed to the
	// winner choice. Rows the access check removed are not among them.
	Candidates int64
}

// NoopObjectReadRecorder records nothing and is never enabled.
type NoopObjectReadRecorder struct{}

func (NoopObjectReadRecorder) Enabled(context.Context) bool                                         { return false }
func (NoopObjectReadRecorder) RecordObjectRead(context.Context, ObjectReadSample)                   {}
func (NoopObjectReadRecorder) RecordObjectReadStatement(context.Context, ObjectReadStatementSample) {}

var _ ObjectReadRecorder = NoopObjectReadRecorder{}
