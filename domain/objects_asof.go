package domain

import "time"

// As-of object reads (ADR-0161 D6, owner decision 2026-11-20): GetObject and
// ListObjects answered as of a time T in one of two history views, series
// reads with window summaries, and the batched point-in-time read over
// (entity, T) pairs. No history table and no second store: every answer is
// computed from the typed rows by the same current-value function
// (internal/objects.Current) over a different candidate set.
//
// Access: every candidate (observation, event, knowledge-item value, link,
// the entity's mint) is fenced BEFORE the current value is picked, so a reader
// gets exactly what they would get if the rows hidden from them did not exist
// (ADR-0161 A1) — a hidden row never wins, never adds a conflict, a point, a
// count or a link.

// The two history views (ADR-0161 D6).
const (
	// ObjectViewObserved: what Cambrian held at T — rows applied by T, learned
	// by T and not covered by a retirement interval at T. Decision audits use it.
	ObjectViewObserved = "observed"
	// ObjectViewReconstructed: what Cambrian would have held at T under today's
	// mappings — rows of the current mapping revisions learned by T;
	// `superseded` retirements apply as of now, `source_deleted` retirements
	// by their time ≤ T.
	ObjectViewReconstructed = "reconstructed"
	// ObjectViewKnown: rows of the current mapping revisions KNOWN by T (ADR-0161
	// D6 revision 7) — a row counts once its known-at (its source_recorded_at,
	// the time the source itself recorded the value, else its learned_at) is at
	// or before T. Dataset building (ADR-0165 D1) reads it; ObjectAsOf.Unrecorded
	// says what happens to rows without a recording time.
	ObjectViewKnown = "known"
)

// The `known` view's options for rows without a recording time (ADR-0161 D6
// revision 7): the three cases of ADR-0165 D1.
const (
	// ObjectUnrecordedExclude (the default, also for ""): such a row counts by
	// its learned_at, so a history row learned after T is absent.
	ObjectUnrecordedExclude = "exclude"
	// ObjectUnrecordedEstimate: such a row counts from its event time (never
	// later than its learned_at), its value labelled estimated. A batched read
	// may declare an availability delay per source and property
	// (ObjectsBatchRequest.AvailabilityDelays): an observation row then counts
	// from its event time plus that delay, still never later than its
	// learned_at.
	ObjectUnrecordedEstimate = "estimate"
	// ObjectUnrecordedAdmit: such a row counts whatever T, labelled unrecorded.
	ObjectUnrecordedAdmit = "admit"
	// ObjectUnrecordedHistory (ADR-0192 D3; ENG-3262): such a row counts
	// from its event time (plus a declared availability delay, never later
	// than its learned_at) when its evidence is a declared history load
	// (evidence.history_load: an ingress's history lane or an operator's
	// initial-load window), labelled history_load; any other such row counts
	// by its learned_at, as under exclude. Live rows keep the strict rule.
	ObjectUnrecordedHistory = "history"
)

// The basis of a value's known_at in the `known` view (ADR-0161 D6 revision 7).
const (
	KnownBasisRecorded   = "recorded"   // known_at = source_recorded_at
	KnownBasisLearned    = "learned"    // known_at = learned_at (no recording time)
	KnownBasisEstimated  = "estimated"  // known_at = the event time (+ its declared availability delay; unrecorded=estimate)
	KnownBasisUnrecorded = "unrecorded" // admitted whatever T (unrecorded=admit); known_at = learned_at
	// KnownBasisHistoryLoad: known_at = the event time (+ its declared
	// availability delay) of a row from a declared history load
	// (unrecorded=history; ADR-0192 D3).
	KnownBasisHistoryLoad = "history_load"
)

// The bounds an as-of list resolves through (ADR-0161 D6, owner decision: an
// unbounded as-of list is refused with ErrCannotExpress).
const (
	ObjectBoundEntities    = "entities"
	ObjectBoundLinks       = "links"
	ObjectBoundEventWindow = "event_window"
	// ObjectBoundPoint is a GetObject as of T (always allowed).
	ObjectBoundPoint = "point"
)

// Bounds of the as-of reads (checked before anything runs; over one is
// refused, never truncated silently).
const (
	// ObjectsAsOfMaxEntities bounds an as-of list's entity set.
	ObjectsAsOfMaxEntities = 1000
	// ObjectsAsOfMaxResolved bounds how many objects a link filter or an
	// event window may resolve to before the list is refused as too broad.
	ObjectsAsOfMaxResolved = 10000
	// ObjectsBatchMaxPairs is the batched point-in-time read's size limit: a
	// request with more pairs is refused naming it.
	ObjectsBatchMaxPairs = 10000
	// ObjectsBatchDefaultPageSize / ObjectsBatchMaxPageSize page a batch.
	ObjectsBatchDefaultPageSize = 1000
	ObjectsBatchMaxPageSize     = 2000
	// ObjectsSeriesMaxN bounds a "last N values" window; ObjectsSeriesMaxPoints
	// bounds the points one series read returns.
	ObjectsSeriesMaxN      = 10000
	ObjectsSeriesMaxPoints = 10000
	// ObjectsSeriesDefaultN is the window GetObject shows a series property in
	// (the latest N points with their summary).
	ObjectsSeriesDefaultN = 100
	// ObjectsBatchMaxSeries bounds the series windows one batch computes per pair.
	ObjectsBatchMaxSeries = 8
)

// SeriesFloatTolerance is the declared tolerance of window summaries (ADR-0161
// D6): avg, sum and slope are computed in a fixed order (event time, then row
// id), so two reads of one window agree exactly; against an exact reference
// they agree within this relative tolerance.
const SeriesFloatTolerance = 1e-9

// ObjectTimeWindow is a half-open event-time window [From, To).
type ObjectTimeWindow struct {
	From time.Time
	To   time.Time
}

// Contains reports whether t falls in [From, To).
func (w ObjectTimeWindow) Contains(t time.Time) bool {
	return !t.Before(w.From) && t.Before(w.To)
}

// ObjectAsOf asks for an answer as of At in View (ADR-0161 D6).
type ObjectAsOf struct {
	At   time.Time
	View string
	// Unrecorded is the `known` view's option for rows without a recording
	// time: ObjectUnrecordedExclude ("" = exclude), Estimate or Admit. Refused
	// on the other views.
	Unrecorded string
	// EventWindow (optional) restricts values to those whose event time falls
	// in the window ("the value on 1 May as known at T"). On a list it is also
	// a bound.
	EventWindow *ObjectTimeWindow
	// Entities is the entity-set bound of an as-of list (full entity ids, at
	// most ObjectsAsOfMaxEntities). Ignored by GetObject.
	Entities []string
	// Paged answers an as-of list over its event window in pages (ADR-0161
	// D6 amendment, ENG-2877): instead of refusing a window that resolves to
	// more than ObjectsAsOfMaxResolved objects, each request reads the next
	// candidates in entity-id order — at most ObjectsAsOfMaxResolved of them
	// for a group request, a page of rows for a list — and NextPageToken
	// continues after the last one read. A group request's buckets (or
	// totals) then cover only that page's objects; the caller adds the pages
	// up, which is exact for sum and count because the pages are disjoint.
	// Requires an EventWindow; a list takes no OrderBy (entity-id order). A
	// page is read in its own transaction, so pages read at different moments
	// (fix At to keep the answer stable). Ignored by GetObject.
	Paged bool
}

// ObjectAsOfAnswer states the view and bound an as-of answer was computed
// under (every as-of answer carries one).
type ObjectAsOfAnswer struct {
	At   time.Time
	View string
	// Unrecorded is the `known` view's option the answer was computed under
	// ("" on the other views).
	Unrecorded  string
	Bound       string
	EventWindow *ObjectTimeWindow
}

// ObjectSeriesWindow selects a series window: LastDuration (event time in
// (T − LastDuration, T]) or LastN (the N latest by event time). Exactly one.
type ObjectSeriesWindow struct {
	LastDuration time.Duration
	LastN        int
}

// ObjectSeriesPoint is one value of a series window.
type ObjectSeriesPoint struct {
	Value      StatementValue
	At         time.Time
	Source     string
	EvidenceID string
	LearnedAt  *time.Time
}

// ObjectWindowSummary summarises a series window (ADR-0161 D6), computed in a
// fixed order (event time, then id). Points is the number of points; Coverage
// is the share of the window the points span: for a duration window
// (last point − first point) / duration, clamped to [0, 1]; for a last-N
// window points / N. First and Last bound the points' event times. The
// numeric summaries are set only for a number series; Sum only when the
// property is additive (ADR-0161 D9); Slope (per hour, least squares over
// event time) only with two or more distinct event times.
type ObjectWindowSummary struct {
	Points    int
	Coverage  float64
	First     *time.Time
	Last      *time.Time
	LastValue *StatementValue
	Avg       *float64
	Min       *float64
	Max       *float64
	Sum       *float64
	Slope     *float64
}

// ObjectSeries is one series property's window: its points (newest last) and
// summary.
type ObjectSeries struct {
	Property string
	Window   ObjectSeriesWindow
	Points   []ObjectSeriesPoint
	Summary  ObjectWindowSummary
}

// ObjectSeriesRequest reads one series property of one object (ADR-0161 D6,
// called by ADR-0163 rule inputs). AsOf nil = the current read (T = now).
type ObjectSeriesRequest struct {
	Namespace string
	EntityID  string
	Property  string
	AsOf      *ObjectAsOf
	Window    ObjectSeriesWindow
	// OmitPoints returns only the summary.
	OmitPoints bool
	// Fns names the summaries the caller means to use (avg, min, max, count,
	// sum, slope, last); empty = all that apply. A requested sum the property
	// does not admit is refused with ErrCannotExpress (ADR-0161 D9): a balance
	// summed over time, or a non-additive series.
	Fns []string
}

// ObjectSeriesResult answers an ObjectSeriesRequest.
type ObjectSeriesResult struct {
	EntityID string
	Series   ObjectSeries
	AsOf     *ObjectAsOfAnswer
}

// ObjectAsOfPair is one (entity, T) of a batched point-in-time read.
type ObjectAsOfPair struct {
	EntityID string
	At       time.Time
}

// ObjectSeriesSpec is one series window a batch computes for every pair.
type ObjectSeriesSpec struct {
	Property string
	Window   ObjectSeriesWindow
}

// ObjectsBatchRequest is the batched point-in-time read (ADR-0161 D6,
// revision 4): for every pair, the entity's properties, confirmed links and
// events by role as of its own T in View, fenced under the requester's scope,
// with window summaries computed by the one summary implementation. It is the
// only way dataset building (ADR-0165) reads the substrate at scale.
type ObjectsBatchRequest struct {
	Namespace string
	// RequireTags (optional) limits the read to rows that carry every one of
	// these scope tags, such as the one area a study about people is
	// approved for (ADR-2110, CAMBR-TK327). The enforcing seam ANDs them into
	// the principal's read predicate before the store reads, so the limit is
	// applied in SQL and only ever narrows. The page token and the read
	// citation are bound to them.
	RequireTags []string
	View        string
	// Unrecorded: as ObjectAsOf.Unrecorded (the `known` view only).
	Unrecorded string
	// AvailabilityDelays (optional; the `known` view's estimate option only)
	// say how long after its event time a value of a source (and property)
	// becomes available (ADR-0165 D1, owner decision 2026-11-22 on ENG-2677).
	// An observation row without a recording time then counts from its event
	// time plus the delay of its (source, property), else of its source
	// (Property ""), else none — never later than its learned_at. The read
	// still picks one winner per property, so the newest value that was
	// available at T wins instead of a newer one that was not. Events are
	// not delayed. The measurement of the delays is the caller's; core only
	// applies them.
	AvailabilityDelays []ObjectAvailabilityDelay
	Pairs              []ObjectAsOfPair
	// EventWindow (optional) returns the events each entity took part in with
	// event time in (T − EventWindow, T], grouped by role.
	EventWindow time.Duration
	Series      []ObjectSeriesSpec
	// PageSize 0 = ObjectsBatchDefaultPageSize; at most ObjectsBatchMaxPageSize.
	PageSize int
	// PageToken continues a batch; bound to the pair set, view and windows.
	PageToken string
}

// ObjectsBatchMaxDelays bounds ObjectsBatchRequest.AvailabilityDelays.
const ObjectsBatchMaxDelays = 1000

// ObjectAvailabilityDelay is one declared availability delay: the values of
// Source (its logical source id, the evidence's source_id) for Property (""
// = every property of the source) become available Delay after their event
// time.
type ObjectAvailabilityDelay struct {
	Source   string
	Property string
	Delay    time.Duration
}

// ObjectBatchEvent is one event an entity took part in, in one role.
type ObjectBatchEvent struct {
	EventID    string
	EventType  string
	Role       string
	At         time.Time
	EvidenceID string
}

// ObjectsBatchItem is one pair's answer. Found false: the entity was not an
// object the requester may know existed at T (ADR-0128 D12 over the fenced
// candidates) — the same answer as for an id that never existed.
type ObjectsBatchItem struct {
	EntityID string
	At       time.Time
	// DeclVersion is the declarations version in force at At that the pair
	// was answered under (ADR-0161 D6).
	DeclVersion int64
	Found       bool
	Kind        string
	Properties  []ObjectProperty
	Links       []ObjectLink
	Events      []ObjectBatchEvent
	Series      []ObjectSeries
	// ErasedInputs are the inputs the view admitted at T that have since been
	// erased (ADR-0161 D12), fenced like the point read's
	// (ObjectView.ErasedInputs). A pair whose every readable input was erased
	// is Found with only this report, as the point read answers it.
	ErasedInputs []ObjectErasedInput
	// ModelValues: as ObjectView.ModelValues, evaluated at this pair's T
	// (only answers scored and recorded by T). Set only on a found item.
	ModelValues []ObjectModelValue
}

// ObjectsBatchResult answers one page of a batch, items in pair order.
type ObjectsBatchResult struct {
	View string
	// Unrecorded is the `known` view's option ("" on the other views).
	Unrecorded string
	// DeclVersion is the namespace's current declarations version; each
	// item states the version in force at its own T.
	DeclVersion   int64
	Items         []ObjectsBatchItem
	NextPageToken string
}
