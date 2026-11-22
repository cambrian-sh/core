package telemetry

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/cambrian-sh/core/domain"
)

func collectMetrics(t *testing.T, rd *sdkmetric.ManualReader) map[string]metricdata.Aggregation {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := rd.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]metricdata.Aggregation{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m.Data
		}
	}
	return out
}

func attr(set attribute.Set, k string) string {
	v, _ := set.Value(attribute.Key(k))
	return v.AsString()
}

// ENG-2693: a read sample becomes one duration point and a candidates increment
// under exactly the five bounded labels; a statement sample becomes a statement
// duration point and a rows increment under family, shape and view.
func TestObjectReadMetrics_RecordsSamplesUnderBoundedLabels(t *testing.T) {
	rd := sdkmetric.NewManualReader()
	m := NewObjectReadMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(rd)))
	ctx := context.Background()
	if !m.Enabled(ctx) {
		t.Fatal("instruments on a real provider are not enabled")
	}
	m.RecordObjectRead(ctx, domain.ObjectReadSample{Shape: "point", View: "observed", Kind: "order", Namespace: "acme", Outcome: "ok",
		Duration: 3 * time.Millisecond, Candidates: 7})
	m.RecordObjectRead(ctx, domain.ObjectReadSample{Shape: "list", View: "current", Kind: "order", Namespace: "acme", Outcome: "ok",
		Duration: time.Millisecond})
	m.RecordObjectReadStatement(ctx, domain.ObjectReadStatementSample{Family: "observations", Shape: "point", View: "observed",
		Duration: 2 * time.Millisecond, Rows: 5})

	got := collectMetrics(t, rd)
	h, _ := got["cambrian_object_read_duration_seconds"].(metricdata.Histogram[float64])
	if len(h.DataPoints) != 2 {
		t.Fatalf("duration points: %+v", h.DataPoints)
	}
	for _, dp := range h.DataPoints {
		if dp.Attributes.Len() != 5 || attr(dp.Attributes, "kind") != "order" || attr(dp.Attributes, "namespace") != "acme" {
			t.Errorf("labels %v", dp.Attributes.ToSlice())
		}
	}
	c, _ := got["cambrian_object_read_candidates_total"].(metricdata.Sum[int64])
	if len(c.DataPoints) != 1 || c.DataPoints[0].Value != 7 || attr(c.DataPoints[0].Attributes, "shape") != "point" {
		t.Errorf("candidates: %+v (a read with none adds no point)", c.DataPoints)
	}
	sh, _ := got["cambrian_object_read_statement_duration_seconds"].(metricdata.Histogram[float64])
	if len(sh.DataPoints) != 1 || sh.DataPoints[0].Attributes.Len() != 3 || attr(sh.DataPoints[0].Attributes, "family") != "observations" {
		t.Errorf("statement duration: %+v", sh.DataPoints)
	}
	sr, _ := got["cambrian_object_read_statement_rows_total"].(metricdata.Sum[int64])
	if len(sr.DataPoints) != 1 || sr.DataPoints[0].Value != 5 {
		t.Errorf("statement rows: %+v", sr.DataPoints)
	}
}

// With no exporter (a no-op provider, what the global is before initTelemetry)
// the recorder is disabled, so the reader skips its bookkeeping.
func TestObjectReadMetrics_DisabledWithoutAnExporter(t *testing.T) {
	if NewObjectReadMetrics(noop.NewMeterProvider()).Enabled(context.Background()) {
		t.Fatal("no-op provider reports enabled")
	}
}

// On costs microseconds at most: one read sample plus five statement samples
// into a real SDK provider.
func TestObjectReadMetrics_OnCostsMicroseconds(t *testing.T) {
	m := NewObjectReadMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader())))
	ctx := context.Background()
	res := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for _, f := range []string{"observations", "items", "mints", "links", "erased"} {
				m.RecordObjectReadStatement(ctx, domain.ObjectReadStatementSample{Family: f, Shape: "point", View: "observed", Duration: time.Millisecond, Rows: 3})
			}
			m.RecordObjectRead(ctx, domain.ObjectReadSample{Shape: "point", View: "observed", Kind: "order", Namespace: "acme", Outcome: "ok",
				Duration: time.Millisecond, Candidates: 5})
		}
	})
	if per := time.Duration(res.NsPerOp()); per > 100*time.Microsecond {
		t.Fatalf("recording one read with its statements costs %v", per)
	}
	t.Logf("one read + 5 statements, telemetry on: %d ns/op, %d allocs/op", res.NsPerOp(), res.AllocsPerOp())
}
