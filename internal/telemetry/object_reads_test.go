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

// objectReadAllocLimit is the most heap allocations one read plus its five
// statement samples may make. The measured count is 30 in both normal and
// -race builds (CAMBR-DF205); the two spare allow a small change in the OTel
// SDK, while one more allocation per sample (36) fails.
const objectReadAllocLimit = 32

// objectReadTimeLimit is the wall-clock limit for the same work. It is checked
// only without the race detector: under -race the same work measured 107µs on
// this machine and 261µs on GitHub with no data race, so time there measures
// the detector and the machine's load, not the recorder (CAMBR-DF205).
const objectReadTimeLimit = 100 * time.Microsecond

// On costs microseconds at most: one read sample plus five statement samples
// into a real SDK provider. The allocation limit holds in every build; the
// time limit only without -race.
func TestObjectReadMetrics_OnCostsMicroseconds(t *testing.T) {
	m := NewObjectReadMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader())))
	ctx := context.Background()
	families := []string{"observations", "items", "mints", "links", "erased"}
	record := func() {
		for _, f := range families {
			m.RecordObjectReadStatement(ctx, domain.ObjectReadStatementSample{Family: f, Shape: "point", View: "observed", Duration: time.Millisecond, Rows: 3})
		}
		m.RecordObjectRead(ctx, domain.ObjectReadSample{Shape: "point", View: "observed", Kind: "order", Namespace: "acme", Outcome: "ok",
			Duration: time.Millisecond, Candidates: 5})
	}
	if allocs := testing.AllocsPerRun(200, record); allocs > objectReadAllocLimit {
		t.Fatalf("recording one read with its statements makes %.0f allocations, limit %d", allocs, objectReadAllocLimit)
	}
	if raceBuild {
		t.Log("race detector on: the wall-clock limit is not checked")
		return
	}
	res := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			record()
		}
	})
	if per := time.Duration(res.NsPerOp()); per > objectReadTimeLimit {
		t.Fatalf("recording one read with its statements costs %v, limit %v", per, objectReadTimeLimit)
	}
	t.Logf("one read + 5 statements, telemetry on: %d ns/op, %d allocs/op", res.NsPerOp(), res.AllocsPerOp())
}
