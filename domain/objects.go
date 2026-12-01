package domain

import (
	"context"
	"errors"
	"time"
)

// The objects query and GetObject (ADR-0149 D6, D7): the read side of the
// per-kind object tables (objects_<kind>, ADR-0149 D3). One closed request type,
// one result type, one port; internal/objects is the only implementation.
//
// Every value in a request is typed (StatementValue) and every name is checked
// against the live declarations before anything runs: an unknown kind,
// property, link or operator, a literal of the wrong type, or a request over a
// bound is refused with ErrObjectsInvalid. Caller strings never reach an SQL
// identifier position.
//
// Access is per PROPERTY (ADR-0149 D3): for a caller, a property value whose
// visibility companions its predicate cannot read is exactly an absent value —
// it is not returned, matches no filter except is_null, sorts last, groups
// under the empty key and feeds no metric. An object the caller may not know
// exists (ADR-0128 D12) is not listed and reads as not found.

// ErrObjectsInvalid refuses a request the declarations or the bounds do not
// admit (gRPC INVALID_ARGUMENT, Google AIP-160). Nothing ran.
var ErrObjectsInvalid = errors.New("invalid objects request")

// ErrObjectNotFound is GetObject's answer for an id that is not an object, an
// object the caller may not know exists, and an id that never existed — the
// same answer for all three (ADR-0128 D12).
var ErrObjectNotFound = errors.New("object not found")

// ErrObjectsRebuilding refuses a current read whose answer depends on values
// an object table's background rebuild has not recomputed yet (ENG-1114): a
// list touching a property the ontology change made stale, or GetObject of an
// object the walk has not reached (gRPC UNAVAILABLE: retry later). The error
// text names the table and the progress, "rebuilding, n of m". As-of reads
// read history, not the tables, and are never refused with it.
var ErrObjectsRebuilding = errors.New("object table rebuilding")

// Operators of an ObjectCondition (ADR-0149 D6). Which apply to which value
// type is the validator's table: = != < <= > >= in for numbers and dates;
// = != in prefix for text; = in for entity refs; is_null for every type.
const (
	ObjectOpEq     = "eq"
	ObjectOpNe     = "ne"
	ObjectOpLt     = "lt"
	ObjectOpLe     = "le"
	ObjectOpGt     = "gt"
	ObjectOpGe     = "ge"
	ObjectOpIn     = "in"
	ObjectOpPrefix = "prefix"
	ObjectOpIsNull = "is_null"
)

// Metric functions of an objects request.
const (
	ObjectMetricCount = "count"
	ObjectMetricSum   = "sum"
	ObjectMetricAvg   = "avg"
	ObjectMetricMin   = "min"
	ObjectMetricMax   = "max"
)

// Bounds of an objects request (ADR-0149 D6 principle 6: checked before
// anything runs; a request over one is refused, never truncated silently).
const (
	ObjectsDefaultPageSize = 50
	ObjectsMaxPageSize     = 200
	ObjectsMaxLinkHops     = 2
	ObjectsMaxGroups       = 1000
	ObjectsMaxConditions   = 16
	ObjectsMaxInValues     = 100
	ObjectsMaxLinkFilters  = 4
	ObjectsMaxOrderBy      = 3
	ObjectsMaxGroupBy      = 2
	ObjectsMaxMetrics      = 8
)

// ObjectsQuery is the closed objects request (ADR-0149 D6). A request with
// GroupBy or Metrics is a GROUP request (buckets, no paging); any other is a
// LIST request (rows, keyset paging).
type ObjectsQuery struct {
	// Namespace "" = the default namespace.
	Namespace string
	// Kind is a declared kind with an object table (KindSpec.Table).
	Kind string
	// Where conditions are ANDed.
	Where []ObjectCondition
	// Links are filters over confirmed links from the object (≤ 2 hops), ANDed.
	Links []ObjectLinkFilter
	// OrderBy sorts a list; the entity id is always the final, ascending key.
	// Absent values sort last in either direction.
	OrderBy []ObjectOrder
	// GroupBy buckets by these properties (absent values form one bucket).
	GroupBy []string
	// Metrics are computed per bucket (or once, with no GroupBy: totals).
	Metrics []ObjectMetric
	// Fields masks a list's returned properties; empty = every declared one.
	Fields []string
	// PageSize 0 = ObjectsDefaultPageSize; at most ObjectsMaxPageSize.
	PageSize int
	// PageToken continues a list; it is bound to the request it came from and
	// refused under changed parameters (AIP-158). Only PageSize may change.
	// AsOf is one of the bound parameters.
	PageToken string
	// AsOf (optional) answers the request as of a time in a history view
	// (ADR-0161 D6). An as-of list must carry a bound — AsOf.Entities, a link
	// filter or AsOf.EventWindow — or it is refused with ErrCannotExpress.
	AsOf *ObjectAsOf
	// IncludeStale lets stale values (ADR-0161 D9: a property declaring
	// freshness whose winning source has not confirmed the object within it, at
	// the evaluation time) take part in filters, sort, groups, metrics and the
	// returned rows. By default a stale value counts as absent there.
	IncludeStale bool
	// GroupTotals asks a group request for one bucket: each metric over every
	// object the groups hold, which equals adding the groups up (ENG-2877).
	// GroupBy still names the grouping the declarations require (a
	// semi_additive sum must be grouped by one of its summable dimensions,
	// ADR-0161 D9), so the totals are the groups' sum without returning more
	// than ObjectsMaxGroups buckets. Only count and sum metrics take totals.
	GroupTotals bool
	// IncludeClasses asks an ungrouped metric request (a count over the
	// kind) for the classification labels of the objects it counted
	// (ObjectsResult.Classes): the union of the tags of every counted row's
	// fence classes. A caller that records a number derived from the count
	// (a study's answerability check) classifies it by what it counted
	// (ENG-2892). Refused with GroupBy and with AsOf.
	IncludeClasses bool
}

// IsGroup reports whether q asks for buckets rather than rows.
func (q ObjectsQuery) IsGroup() bool { return len(q.GroupBy) > 0 || len(q.Metrics) > 0 }

// ObjectCondition is one typed test of one property. Values holds one literal
// (none for is_null; one or more for in), each of the property's declared type.
type ObjectCondition struct {
	Property string
	Op       string
	Values   []StatementValue
}

// ObjectLinkFilter keeps objects that reach, over confirmed links of the
// declared relations in Path (followed from → to, 1 or 2 hops), an object
// satisfying Where.
type ObjectLinkFilter struct {
	Path  []string
	Where ObjectCondition
}

// ObjectOrder is one sort key.
type ObjectOrder struct {
	Property string
	Desc     bool
}

// ObjectMetric is count (no Property) or sum|avg (number) / min|max (number,
// date) of a property.
type ObjectMetric struct {
	Fn       string
	Property string
}

// ObjectValue is one property's current value as the caller may see it.
// Value.Type "" means absent (a group key or metric with no value).
type ObjectValue struct {
	Property string
	Value    StatementValue
	// Unit is the property's declared storage unit (ADR-0161 D2), "" when it
	// declares none. A list never reads per-row units: a count-like property
	// (no storage unit, values kept in their source unit) shows its unit on
	// GetObject only.
	Unit string
	// SourceRecordedAt, KnownAt and KnownBasis: as on ObjectProperty, set by
	// an as-of list in the `known` view (ADR-0161 D6 revision 7).
	SourceRecordedAt *time.Time
	KnownAt          *time.Time
	KnownBasis       string
}

// ObjectRow is one listed object: its visible values among the requested fields.
type ObjectRow struct {
	EntityID string
	Values   []ObjectValue
	// ErasedInputs (as-of lists only) are the inputs the view admitted at T
	// for this row's object that have since been erased (ADR-0161 D12),
	// fenced like GetObjectAsOf's. The list is exact except there: an erased
	// input may have changed whether or where the row is listed.
	ErasedInputs []ObjectErasedInput
	// ModelValues: as ObjectView.ModelValues, for this listed object.
	ModelValues []ObjectModelValue
}

// ObjectGroup is one bucket: its key (one value per GroupBy property, absent =
// Type "") and one value per metric (count and sum/avg are numbers, min/max the
// property's type; absent when no visible value fed it).
type ObjectGroup struct {
	Key     []ObjectValue
	Metrics []StatementValue
}

// ObjectsResult answers an ObjectsQuery: Rows and NextPageToken for a list,
// Groups for a group request. Truncated: more than ObjectsMaxGroups buckets
// exist (the first ObjectsMaxGroups by key are returned).
type ObjectsResult struct {
	Kind string
	// DeclVersion is the declarations snapshot version the request was
	// validated and planned against (ADR-0149 D2).
	DeclVersion   int64
	Rows          []ObjectRow
	NextPageToken string
	Groups        []ObjectGroup
	Truncated     bool
	// AsOf states the view and bound of an as-of answer; nil for a current one.
	AsOf *ObjectAsOfAnswer
	// Classes are the classification labels of the objects an ungrouped
	// metric request counted, sorted, when the query set IncludeClasses.
	Classes []string
}

// ObjectProperty is one property on an object page (D7): the current value
// with its provenance. Alternatives are other sources' current values the
// caller may read that differ from it (ADR-0149 D4: losing values are kept and
// shown); Conflict is len(Alternatives) > 0 — a disagreement the caller cannot
// see is not reported.
type ObjectProperty struct {
	Property     string
	Value        StatementValue
	At           time.Time
	Source       string
	EvidenceID   string
	Conflict     bool
	Alternatives []ObjectAlternative
	// Measurement is how the current value was measured (ADR-0161 D4), when
	// its observation stated it; nil otherwise.
	Measurement *MeasurementContext
	// Conformance is the latest characteristic evaluation of the current
	// value's observation (ADR-0161 D3): in or out of spec, naming the
	// characteristic version; nil when nothing judged it.
	Conformance *ConformanceEvaluation
	// Unit is the unit of the shown value (ADR-0161 D2): the winning row's
	// stored unit, else the property's declared storage unit; "" when neither
	// says one. A count-like property keeps each source's unit, so "3 box"
	// and "12 pcs" are told apart.
	Unit string
	// LearnedAt / AppliedAt / MappingRevision are the winning row's clocks
	// (ADR-0161 D5), set on as-of answers. LearnedAt nil = unknown.
	LearnedAt       *time.Time
	AppliedAt       *time.Time
	MappingRevision int
	// SourceRecordedAt, KnownAt and KnownBasis are set on `known` view answers
	// (ADR-0161 D6 revision 7): the winning row's recording time (nil when it
	// has none), the time it counts from and why (KnownBasis*).
	SourceRecordedAt *time.Time
	KnownAt          *time.Time
	KnownBasis       string
	// HistoryLoad marks, on as-of answers, a winning row from a declared
	// history load (its evidence's history_load, ADR-0192 D2), whatever its
	// known basis: a reader that admits such rows (D4: covered from their
	// first event time) needs the mark in every view and at every T, not
	// only where the basis says history_load (ENG-3292).
	HistoryLoad bool
	// PreConnectionLastValue marks, on an event-window read, a value of a
	// property whose source history coverage is `overwritten` with an event
	// time before the source's connection date: the last value the source
	// still had when Cambrian connected, never a value known at that time
	// (ADR-0161 D6, D7) [F14].
	PreConnectionLastValue bool
	// Stale marks a value of a property that declares freshness whose winning
	// source last confirmed the object longer ago than the limit, at the
	// evaluation time (now, or the as-of time); Age is that time since the
	// confirmation (ADR-0161 D9). A stale value is shown with its flag; fresher
	// values of other sources the caller may read are its Alternatives.
	Stale bool
	Age   time.Duration
}

// ObjectAlternative is another source's current value for a property.
type ObjectAlternative struct {
	Value      StatementValue
	At         time.Time
	Source     string
	EvidenceID string
	// Unit is the alternative row's stored unit (else the declared one).
	Unit string
}

// ObjectLifecycle is the object's lifecycle state (KindLifecycle) and the
// states it may move to next. State "" = no visible state; Allowed are then the
// declared initial states.
type ObjectLifecycle struct {
	StatePredicate string
	State          string
	Allowed        []string
}

// Link directions on an object page.
const (
	ObjectLinkOut = "out"
	ObjectLinkIn  = "in"
)

// ObjectLink is one confirmed link touching the object, typed by its relation's
// declaration (ADR-0149 D5). Label is the relation for an outgoing link and its
// declared Inverse (when there is one) for an incoming one.
type ObjectLink struct {
	LinkID     string
	Relation   string
	Label      string
	Family     string
	Direction  string
	OtherRef   string
	OtherKind  string
	EvidenceID string
	AssertedAt time.Time
	ValidFrom  *time.Time
	ValidTo    *time.Time
	// State and Confidence: the link's state as the read admitted it
	// (LinkStateConfirmed, or LinkStateCandidate on a reader built for
	// studies, ObjectLinksConfirmedAndCandidate) and its stored confidence
	// (ADR-0185 D2, D3). Set by the point-in-time reads; empty and nil on
	// the current reads.
	State      string   `json:",omitempty"`
	Confidence *float64 `json:",omitempty"`
	// Producer is the pass that wrote the link (Link.Producer, name@version),
	// set by the point-in-time reads beside State and Confidence: a study's
	// dataset names the producers its candidate links came from and its run
	// records each used link's producer at read time (ADR-0185 D3, D4
	// safeguards 1 and 5). Empty on the current reads.
	Producer string `json:",omitempty"`
	// SupportingEvidence are the evidence rows the link was derived from
	// besides EvidenceID (Link.SupportingEvidence), set by the point-in-time
	// reads: a study's snapshot keeps them in its lineage, so erasing any of
	// them reaches the results that crossed the link (ADR-0185 D4 safeguard
	// 7, ADR-0137). Empty on the current reads.
	SupportingEvidence []string `json:",omitempty"`
}

// Link modes of the point-in-time reads (ADR-0185 D2). A reader's mode is
// fixed when it is built (AGENTS.md §2.3): every reader reads confirmed links
// only, except the one reader the kernel builds for the study layer
// (KernelServices.StudyObjects), which also admits candidate links that were
// never retracted, under the same scope fences.
const (
	ObjectLinksConfirmed             = "confirmed"
	ObjectLinksConfirmedAndCandidate = "confirmed_and_candidate"
)

// Timeline entry kinds.
const (
	ObjectTimelineEvent    = "event"
	ObjectTimelineProperty = "property"
)

// ObjectTimelineEntry is one entry of the object's recent timeline: an event it
// took part in, or a recorded value of one of its properties.
type ObjectTimelineEntry struct {
	Kind       string
	At         time.Time
	EventID    string
	EventType  string
	Roles      map[string]string
	Property   string
	Value      StatementValue
	EvidenceID string
}

// ObjectView is GetObject's answer (ADR-0149 D7): everything the caller may see
// about one object, in one call. Nothing the caller cannot see is present —
// omitted, never redacted. Derived properties (L5) and available actions (L4)
// have no section until those layers land.
type ObjectView struct {
	EntityID  string
	Kind      string
	Namespace string
	// CreatedAt and FirstSeenEvidence come from the entity handle; set only
	// when the caller may read the evidence that minted it.
	CreatedAt         *time.Time
	FirstSeenEvidence string
	DeclVersion       int64
	UpdatedAt         time.Time
	Properties        []ObjectProperty
	// Extras are an OPEN kind's undeclared properties (the row's extra jsonb),
	// read-only and each fenced by its own classification and parties; ordered by
	// name. They are never filterable in ListObjects (D6 refuses unknown
	// properties) and never make an object exist for a caller (D12): an object
	// whose only readable values are extras is not found
	// (T-20261113-listobjects-getobject-do-not-expose-undeclared).
	Extras    []ObjectProperty
	Lifecycle *ObjectLifecycle
	// Aliases are confirmed identity links; Links every other confirmed link.
	Aliases  []ObjectLink
	Links    []ObjectLink
	Timeline []ObjectTimelineEntry
	// Series are the declared series properties (ADR-0161 D1): no single
	// current value, so each is shown as its latest ObjectsSeriesDefaultN
	// visible points with their window summary.
	Series []ObjectSeries
	// Evidence lists, once each, the evidence ids the sections above cite.
	Evidence []string
	// AsOf states the view of an as-of answer; nil for a current one.
	AsOf *ObjectAsOfAnswer
	// ErasedInputs are the inputs an as-of answer's view admitted at T that
	// have since been erased (ADR-0137): the answer is exact except there
	// (ADR-0161 D12). Content-free; shown only to a reader who could have
	// read the erased row. Nil on a current answer.
	ErasedInputs []ObjectErasedInput
	// Cleared are the declared properties with no value because every source
	// that gave one has since cleared it at the source (ADR-0161 D6, typed
	// absence): "cleared at T (source S)". Each is shown only to a reader who
	// may read the clearing row; name order. A clear never makes an object
	// exist (ADR-0128 D12 counts values).
	Cleared []ObjectCleared
	// ModelValues are the recorded answers of the model uses that serve this
	// object, as the reader may see them (ADR-0165 D13): added by the
	// kernel's model-value source after the access fence; nil without one.
	// Never what makes an object exist.
	ModelValues []ObjectModelValue
}

// ObjectErasedInput is one erased input of an as-of answer (ADR-0161 D12):
// what kind of row it was and when, never what it said.
type ObjectErasedInput struct {
	// Kind is "observation" or "event"; Property the observation's predicate
	// or the event's type.
	Kind     string
	Property string
	// Source is the evidence source that delivered it; MappingRevision the
	// ingress mapping revision that wrote it (0 = none or unknown).
	Source          string
	MappingRevision int
	AppliedAt       time.Time
	LearnedAt       time.Time
	ErasedAt        time.Time
}

// Objects is the plugin seam over the object tables: it runs AS a principal,
// whose read predicate the kernel resolves (never chosen by the caller,
// ADR-0118 D1). A principal with no read predicate is refused with
// ErrQueryDenied.
//
// The as-of reads (ADR-0161 D6) run on the same seam: ListObjects with
// ObjectsQuery.AsOf, GetObjectAsOf, ReadSeries and BatchAsOf.
type Objects interface {
	ListObjects(ctx context.Context, principal PrincipalRef, q ObjectsQuery) (ObjectsResult, error)
	GetObject(ctx context.Context, principal PrincipalRef, namespace, entityID string) (ObjectView, error)
	// GetObjectAsOf is GetObject as of asOf.At in asOf.View (a point read:
	// always allowed; asOf.Entities is ignored).
	GetObjectAsOf(ctx context.Context, principal PrincipalRef, namespace, entityID string, asOf ObjectAsOf) (ObjectView, error)
	// ReadSeries reads one series property's window and its summary.
	ReadSeries(ctx context.Context, principal PrincipalRef, req ObjectSeriesRequest) (ObjectSeriesResult, error)
	// BatchAsOf is the batched point-in-time read over (entity, T) pairs.
	BatchAsOf(ctx context.Context, principal PrincipalRef, req ObjectsBatchRequest) (ObjectsBatchResult, error)
}
