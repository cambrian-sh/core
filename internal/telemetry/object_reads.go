package telemetry

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/cambrian-sh/core/domain"
)

// ObjectReadMetrics is domain.ObjectReadRecorder over OTel (ENG-2693): every
// object read becomes one point of cambrian_object_read_duration_seconds and,
// when it ranked candidates, an increment of cambrian_object_read_candidates_total,
// both labelled shape, view, kind, namespace, outcome (bounded by the reader,
// internal/objects/metrics.go). Safe for concurrent use.
type ObjectReadMetrics struct {
	duration   metric.Float64Histogram
	candidates metric.Int64Counter
	// stmtDuration / stmtRows: each history statement family inside a read
	// (observations, items, mints, links, confirmations, erased), labelled
	// family, shape, view.
	stmtDuration metric.Float64Histogram
	stmtRows     metric.Int64Counter
}

// readDurationBuckets are the histogram's bounds in seconds: from half a
// millisecond (a point read on a warm cache) to the 5 s statement timeout and
// beyond (a read runs several statements).
var readDurationBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// NewObjectReadMetrics builds the instruments from mp (nil = the global
// provider app.initTelemetry installs). An instrument the SDK refuses is
// reported and replaced by a no-op: a metric must never fail a read (AGENTS.md
// §3.2: a fallback, not a silent one).
func NewObjectReadMetrics(mp metric.MeterProvider) *ObjectReadMetrics {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	meter := mp.Meter("github.com/cambrian-sh/core/internal/objects")
	m := &ObjectReadMetrics{}
	var err error
	if m.duration, err = meter.Float64Histogram("cambrian_object_read_duration_seconds",
		metric.WithDescription("Duration of one object read (GetObject, as-of GetObject, ListObjects, batched read, ReadSeries) by shape, view, kind and outcome"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(readDurationBuckets...)); err != nil {
		slog.Warn("telemetry: object read duration histogram unavailable; reads are not timed", "err", err)
		m.duration = noop.Float64Histogram{}
	}
	if m.candidates, err = meter.Int64Counter("cambrian_object_read_candidates_total",
		metric.WithDescription("Readable candidate rows (the latest row per property, source and value type) handed to the winner choice by object reads"),
		metric.WithUnit("{row}")); err != nil {
		slog.Warn("telemetry: object read candidates counter unavailable", "err", err)
		m.candidates = noop.Int64Counter{}
	}
	if m.stmtDuration, err = meter.Float64Histogram("cambrian_object_read_statement_duration_seconds",
		metric.WithDescription("Duration of one history statement inside an object read, by candidate family (observations, items, mints, links, confirmations, erased), shape and view"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(readDurationBuckets...)); err != nil {
		slog.Warn("telemetry: object read statement histogram unavailable", "err", err)
		m.stmtDuration = noop.Float64Histogram{}
	}
	if m.stmtRows, err = meter.Int64Counter("cambrian_object_read_statement_rows_total",
		metric.WithDescription("Rows returned by the history statements of object reads (after the access check), by family, shape and view"),
		metric.WithUnit("{row}")); err != nil {
		slog.Warn("telemetry: object read statement rows counter unavailable", "err", err)
		m.stmtRows = noop.Int64Counter{}
	}
	return m
}

// Enabled reports whether either instrument records (false with no exporter:
// the global no-op provider).
func (m *ObjectReadMetrics) Enabled(ctx context.Context) bool {
	return m.duration.Enabled(ctx) || m.candidates.Enabled(ctx) || m.stmtDuration.Enabled(ctx) || m.stmtRows.Enabled(ctx)
}

// RecordObjectReadStatement records one history statement of a read.
func (m *ObjectReadMetrics) RecordObjectReadStatement(ctx context.Context, s domain.ObjectReadStatementSample) {
	attrs := metric.WithAttributes(
		attribute.String("family", s.Family),
		attribute.String("shape", s.Shape),
		attribute.String("view", s.View),
	)
	m.stmtDuration.Record(ctx, s.Duration.Seconds(), attrs)
	if s.Rows > 0 {
		m.stmtRows.Add(ctx, s.Rows, attrs)
	}
}

// RecordObjectRead records one read.
func (m *ObjectReadMetrics) RecordObjectRead(ctx context.Context, s domain.ObjectReadSample) {
	attrs := metric.WithAttributes(
		attribute.String("shape", s.Shape),
		attribute.String("view", s.View),
		attribute.String("kind", s.Kind),
		attribute.String("namespace", s.Namespace),
		attribute.String("outcome", s.Outcome),
	)
	m.duration.Record(ctx, s.Duration.Seconds(), attrs)
	if s.Candidates > 0 {
		m.candidates.Add(ctx, s.Candidates, attrs)
	}
}

var _ domain.ObjectReadRecorder = (*ObjectReadMetrics)(nil)
