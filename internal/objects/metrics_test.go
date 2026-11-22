package objects

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// sampleSink is a domain.ObjectReadRecorder that keeps every sample.
type sampleSink struct {
	mu      sync.Mutex
	off     bool
	samples []domain.ObjectReadSample
	stmts   []domain.ObjectReadStatementSample
}

func (s *sampleSink) Enabled(context.Context) bool { return !s.off }
func (s *sampleSink) RecordObjectRead(_ context.Context, x domain.ObjectReadSample) {
	s.mu.Lock()
	s.samples = append(s.samples, x)
	s.mu.Unlock()
}
func (s *sampleSink) RecordObjectReadStatement(_ context.Context, x domain.ObjectReadStatementSample) {
	s.mu.Lock()
	s.stmts = append(s.stmts, x)
	s.mu.Unlock()
}

func label(x domain.ObjectReadSample) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", x.Shape, x.View, x.Kind, x.Namespace, x.Outcome)
}

// ENG-2693: one read hands one sample with bounded labels and the candidates
// its history reads counted; an unresolved read labels nothing it was given
// (kind and namespace "unknown"); each history statement hands a statement
// sample under the read's shape and view.
func TestReadMetrics_OneSamplePerReadWithBoundedLabels(t *testing.T) {
	sink := &sampleSink{}
	r := &Reader{metrics: sink}

	ctx, obs := r.startRead(context.Background(), shapePoint, viewKnownEstimate)
	obs.resolved("acme", "order")
	addCandidates(ctx, 3)
	addCandidates(ctx, 4)
	so, t0 := stmtStart(ctx)
	so.stmtDone(ctx, familyObservations, t0, 7)
	obs.done(ctx, nil)

	ctx, obs = r.startRead(context.Background(), shapeBatch, domain.ObjectViewObserved)
	obs.resolved("acme", "order")
	obs.resolved("acme", "customer")
	obs.done(ctx, fmt.Errorf("wrapped: %w", domain.ErrObjectsInvalid))

	ctx, obs = r.startRead(context.Background(), shapePoint, viewCurrent)
	obs.done(ctx, domain.ErrObjectNotFound) // "order/../../secret" never resolved

	addCandidates(context.Background(), 9) // a write path: no read in ctx, nothing counted
	so, t0 = stmtStart(context.Background())
	so.stmtDone(context.Background(), familyMints, t0, 1) // likewise no statement sample

	want := []string{"point/known:estimate/order/acme/ok", "batch/observed/mixed/acme/invalid", "point/current/unknown/unknown/not_found"}
	if len(sink.samples) != len(want) {
		t.Fatalf("samples %+v", sink.samples)
	}
	for i, w := range want {
		if got := label(sink.samples[i]); got != w {
			t.Errorf("sample %d = %s, want %s", i, got, w)
		}
	}
	if sink.samples[0].Candidates != 7 || sink.samples[1].Candidates != 0 || sink.samples[0].Duration < 0 {
		t.Errorf("candidates/duration: %+v", sink.samples)
	}
	if len(sink.stmts) != 1 || sink.stmts[0] != (domain.ObjectReadStatementSample{Family: familyObservations, Shape: shapePoint,
		View: viewKnownEstimate, Duration: sink.stmts[0].Duration, Rows: 7}) {
		t.Errorf("statement samples: %+v", sink.stmts)
	}
}

// View labels are the internal view names; a view the read refuses is
// "unknown", never the caller's text.
func TestReadMetrics_ViewLabelIsBounded(t *testing.T) {
	cases := map[[2]string]string{
		{domain.ObjectViewObserved, ""}:                           domain.ObjectViewObserved,
		{domain.ObjectViewReconstructed, ""}:                      domain.ObjectViewReconstructed,
		{domain.ObjectViewKnown, ""}:                              viewKnownExclude,
		{domain.ObjectViewKnown, domain.ObjectUnrecordedAdmit}:    viewKnownAdmit,
		{"'; DROP TABLE x; --", ""}:                               labelUnknown,
		{domain.ObjectViewObserved, domain.ObjectUnrecordedAdmit}: labelUnknown,
	}
	for in, want := range cases {
		if got := asOfView(in[0], in[1]); got != want {
			t.Errorf("asOfView%v = %q, want %q", in, got, want)
		}
	}
	if got := listView(domain.ObjectsQuery{}); got != viewCurrent {
		t.Errorf("list without as-of = %q", got)
	}
	if got := readOutcome(errors.New("boom")); got != "error" {
		t.Errorf("outcome = %q", got)
	}
}

// Off is cheap: with the recorder disabled (what a kernel without an exporter
// has; the default no-op too) one read's bookkeeping, statements included,
// allocates nothing and records nothing. The time bound is generous (20 µs) so a
// loaded machine cannot flake it; a regression to real work per read would
// still trip it.
func TestReadMetrics_OffIsCheap(t *testing.T) {
	for name, rec := range map[string]domain.ObjectReadRecorder{"noop": domain.NoopObjectReadRecorder{}, "disabled": &sampleSink{off: true}} {
		r := &Reader{metrics: rec}
		res := testing.Benchmark(func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				ctx, obs := r.startRead(context.Background(), shapePoint, viewCurrent)
				obs.resolved("acme", "order")
				addCandidates(ctx, 5)
				so, t0 := stmtStart(ctx)
				so.stmtDone(ctx, familyObservations, t0, 5)
				obs.done(ctx, nil)
			}
		})
		if per := time.Duration(res.NsPerOp()); per > 20*time.Microsecond {
			t.Fatalf("%s: read bookkeeping with telemetry off costs %v per read", name, per)
		}
		if a := res.AllocsPerOp(); a != 0 {
			t.Errorf("%s: read bookkeeping with telemetry off allocates %d times per read, want 0", name, a)
		}
		if s, ok := rec.(*sampleSink); ok && (len(s.samples) != 0 || len(s.stmts) != 0) {
			t.Errorf("a disabled recorder got samples: %d reads, %d statements", len(s.samples), len(s.stmts))
		}
		t.Logf("%s: %d ns/op, %d allocs/op", name, res.NsPerOp(), res.AllocsPerOp())
	}
}
