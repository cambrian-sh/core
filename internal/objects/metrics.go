package objects

import (
	"context"
	"errors"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// Read metrics (ENG-2693; investigation 2026-11-22 lakehouse stack, section 14):
// how long each object read takes, per read shape and view, and how many
// candidate rows its history reads handed to the winner choice. They exist so a
// slow read in production is visible and so the as-of speed work (section 10)
// starts from numbers, not test-package durations.
//
// The reader hands one domain.ObjectReadSample per read to its
// domain.ObjectReadRecorder (WithReadRecorder); internal/telemetry turns the
// samples into OTel instruments, because only that package may import OTel
// (scripts/check-separability.sh). Labels are bounded by construction (never an
// id, a value or caller text):
//
//	shape      point | list | batch | series
//	view       current | observed | reconstructed | known | known:estimate |
//	           known:admit (the internal view names; current = no as-of)
//	kind       a declared kind the read resolved, "mixed" for a batch over several,
//	           else "unknown" (an unresolved id never labels anything)
//	namespace  the namespace of a resolved kind, else "unknown"
//	outcome    ok | not_found | invalid | error
//
// Rows the access check removed are NOT counted. The check runs inside the
// statement that reads the candidates (history.go), so the removed rows never
// reach Go, and counting them would take a second, unfenced statement per read —
// doubling the cost this metric is meant to expose. The read benchmark measures
// them instead: the same question as an unrestricted and a restricted reader
// (ENG-2691).
//
// Cost: with no recorder enabled a read pays one Enabled check — nanoseconds,
// no allocation (TestReadMetrics_OffIsCheap).

const (
	shapePoint  = "point"
	shapeList   = "list"
	shapeBatch  = "batch"
	shapeSeries = "series"

	labelUnknown = "unknown"
	labelMixed   = "mixed"
	labelCurrent = "current" // viewCurrent ("") as a label
)

// WithReadRecorder sets the recorder of the reader's read metrics (default:
// domain.NoopObjectReadRecorder; app.NewSubstrate passes internal/telemetry's).
func WithReadRecorder(rec domain.ObjectReadRecorder) ReaderOption {
	return func(r *Reader) {
		if rec != nil {
			r.metrics = rec
		}
	}
}

// readObs is one read in flight: its labels as the read resolves them, and the
// candidates its history reads counted.
type readObs struct {
	rec        domain.ObjectReadRecorder
	start      time.Time
	shape      string
	view       string
	kind       string
	namespace  string
	candidates int64
}

type readObsKey struct{}

// startRead begins timing one read of shape in view (internal view name). With
// the recorder disabled it does nothing and returns a nil observation, whose
// methods are no-ops.
func (r *Reader) startRead(ctx context.Context, shape, view string) (context.Context, *readObs) {
	if r.metrics == nil || !r.metrics.Enabled(ctx) {
		return ctx, nil
	}
	o := &readObs{rec: r.metrics, start: time.Now(), shape: shape, view: view}
	return context.WithValue(ctx, readObsKey{}, o), o
}

// resolved records the kind (and its namespace) the read resolved. A second,
// different kind makes the read "mixed".
func (o *readObs) resolved(namespace, kind string) {
	if o == nil {
		return
	}
	switch {
	case o.kind == "":
		o.kind, o.namespace = kind, namespace
	case o.kind != kind:
		o.kind = labelMixed
	}
}

// addCandidates counts n candidates on the read ctx carries (none: a write path
// or a test reusing a read helper; nothing is counted).
func addCandidates(ctx context.Context, n int) {
	if o, ok := ctx.Value(readObsKey{}).(*readObs); ok && o != nil {
		o.candidates += int64(n)
	}
}

// done hands the read's sample to the recorder. err is the read's result.
func (o *readObs) done(ctx context.Context, err error) {
	if o == nil || o.rec == nil {
		return
	}
	view := o.view
	if view == viewCurrent {
		view = labelCurrent
	}
	kind, ns := o.kind, o.namespace
	if kind == "" {
		kind, ns = labelUnknown, labelUnknown
	}
	// The read's own ctx may be cancelled by now (a client gone); a sample must
	// never be dropped for that.
	o.rec.RecordObjectRead(context.WithoutCancel(ctx), domain.ObjectReadSample{Shape: o.shape, View: view, Kind: kind,
		Namespace: ns, Outcome: readOutcome(err), Duration: time.Since(o.start), Candidates: o.candidates})
}

// History statement families (the family label of the statement samples).
const (
	familyObservations  = "observations"
	familyItems         = "items"
	familyMints         = "mints"
	familyLinks         = "links"
	familyConfirmations = "confirmations"
	familyErased        = "erased"
)

// stmtStart begins timing one history statement of the read ctx carries; the
// zero time means "no read observed" and the matching stmtDone is a no-op, so a
// write path or a disabled recorder pays one context lookup.
func stmtStart(ctx context.Context) (*readObs, time.Time) {
	o, ok := ctx.Value(readObsKey{}).(*readObs)
	if !ok || o == nil {
		return nil, time.Time{}
	}
	return o, time.Now()
}

// stmtDone records the statement of family that started at start and returned
// rows rows (ENG-2693: the owner asked for the as-of statement families timed).
func (o *readObs) stmtDone(ctx context.Context, family string, start time.Time, rows int) {
	if o == nil || o.rec == nil {
		return
	}
	view := o.view
	if view == viewCurrent {
		view = labelCurrent
	}
	o.rec.RecordObjectReadStatement(context.WithoutCancel(ctx), domain.ObjectReadStatementSample{Family: family, Shape: o.shape,
		View: view, Duration: time.Since(start), Rows: int64(rows)})
}

// readOutcome is the bounded outcome label of a read's error.
func readOutcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, domain.ErrObjectNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrObjectsInvalid), errors.Is(err, domain.ErrQueryScopeMissing):
		return "invalid"
	}
	return "error"
}

// asOfView is the view label of an as-of request: its internal history view,
// or "unknown" for a view the read will refuse (never the caller's text).
func asOfView(view, unrecorded string) string {
	v, err := historyView(view, unrecorded)
	if err != nil {
		return labelUnknown
	}
	return v
}

// batchView is the view label of a batched read. It validates the request's
// availability delays too, so a request the read refuses is "unknown", and it
// drops the folded delay table: the label stays the base view (ENG-2677).
func batchView(req domain.ObjectsBatchRequest) string {
	v, err := historyViewWithDelays(req.View, req.Unrecorded, req.AvailabilityDelays)
	if err != nil {
		return labelUnknown
	}
	return viewBase(v)
}

// listView is the view label of a ListObjects request.
func listView(q domain.ObjectsQuery) string {
	if q.AsOf != nil && !q.AsOf.At.IsZero() {
		return asOfView(q.AsOf.View, q.AsOf.Unrecorded)
	}
	return viewCurrent
}
