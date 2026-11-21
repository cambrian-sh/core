package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Ontology change events (ADR-0168 D1, ENG-2513).
//
// Every evidence-backed write — typed rows from ingest, committed knowledge,
// an approval resolution, an action record transition — emits one ontology
// change event per object it changed, on the existing signal bus. The event
// is written to an outbox IN THE SAME TRANSACTION as the write
// (OntologyChangeOutbox), so a rolled-back write leaves no event and a
// committed write exactly one; a relay then delivers the outbox in order to
// the reactive engine's durable intake (ontologyevents.Relay).
//
// The event names what changed, never the values: object id, kind, the
// changed property names, the logical source name, the origin (live, fill,
// repair), the event time, the learned time and the declarations version.
// A monitor re-reads current state when it evaluates (ADR-0168 D2), so a
// value in the event would only be a second, stale copy of it.
//
// Pipelines arm on an event by kind and logical source name (the `ontology`
// trigger), never on an ingress instance id: the signal's stream id is
// OntologyStreamID(kind, source), and the engine's exact and prefix stream
// matching does the routing — no second matcher.

// OntologyOrigin says how the write that changed the object came to happen.
// Fills, replays and repairs never notify (ADR-0168 D5); the monitor layer
// reads this to tell them from live changes.
type OntologyOrigin string

const (
	// OntologyOriginLive is a change that happened now: a live delivery, a
	// person's commit, an approval answered, an action moving on.
	OntologyOriginLive OntologyOrigin = "live"
	// OntologyOriginFill is a change written by a history fill (evidence
	// written with backfill=true, ADR-0119).
	OntologyOriginFill OntologyOrigin = "fill"
	// OntologyOriginRepair is a change written by a repair promotion of a new
	// mapping revision over stored evidence (ADR-0147).
	OntologyOriginRepair OntologyOrigin = "repair"
)

// Valid reports whether o is one of the three origins.
func (o OntologyOrigin) Valid() bool {
	switch o {
	case OntologyOriginLive, OntologyOriginFill, OntologyOriginRepair:
		return true
	}
	return false
}

// Logical source names of the kernel's own writers. Ingest events carry the
// evidence's source id instead — the one logical source id per source system
// that connectors declare (ADR-0162 D8; the Odoo package's manifest names it).
const (
	OntologySourceKnowledge = "knowledge"
	OntologySourceApprovals = "approvals"
	OntologySourceActions   = "actions"
)

// Object kinds of the kernel's own records, for the approval and action
// writers: the approval id and the action key are their object ids.
const (
	OntologyKindApproval = "approval"
	OntologyKindAction   = "action"
)

// OntologyStreamPrefix starts every ontology change signal's stream id.
const OntologyStreamPrefix = "ontology/"

// OntologyStreamID is the signal stream an event of kind from source arrives
// on: "ontology/<kind>/<source>". With source "" it is the prefix pattern
// "ontology/<kind>/*" that matches every source of the kind (the engine's
// prefix stream matching, ADR-0104 D1). A kind never contains "/"
// (ValidateEntityKind), so "ontology/order/*" cannot match "ontology/order_line/…".
func OntologyStreamID(kind, source string) string {
	if source == "" {
		return OntologyStreamPrefix + kind + "/*"
	}
	return OntologyStreamPrefix + kind + "/" + source
}

// OntologyChangeEvent is one object changed by one write.
type OntologyChangeEvent struct {
	// Key is the event's deterministic identity (AGENTS.md §2.6): the
	// writer's own natural key for the write plus the object. A retried write
	// maps onto the same key and the outbox keeps one row.
	Key         string
	NamespaceID string
	ObjectID    string
	Kind        string
	// ChangedProperties are property names only, sorted and distinct. An
	// event row (a typed event, not an observation) names itself as
	// "event:<type>".
	ChangedProperties []string
	// LogicalSource is the logical source name: never an ingress instance id
	// on its own, but the source's declared logical id (see the constants).
	LogicalSource string
	Origin        OntologyOrigin
	// EventTime is the domain clock of the change (the row's occurred_at, the
	// item's asserted_at, the resolution time).
	EventTime time.Time
	// LearnedAt is when Cambrian received it (the evidence's ingested_at, or
	// the write time for a kernel record).
	LearnedAt time.Time
	// DeclVersion is the ontology declarations version the write was checked
	// against (0 = none declared).
	DeclVersion int64
}

// ErrOntologyEventInvalid marks an event the outbox refuses.
var ErrOntologyEventInvalid = errors.New("ontology change event invalid")

// Validate refuses an event the outbox must not hold: no key, object, kind or
// logical source, a kind with "/" (it would break stream matching), an origin
// outside {live, fill, repair}, or no event time.
func (e OntologyChangeEvent) Validate() error {
	switch {
	case e.Key == "":
		return fmt.Errorf("%w: no key", ErrOntologyEventInvalid)
	case e.ObjectID == "":
		return fmt.Errorf("%w: no object id", ErrOntologyEventInvalid)
	case e.Kind == "" || strings.Contains(e.Kind, "/"):
		return fmt.Errorf("%w: kind %q", ErrOntologyEventInvalid, e.Kind)
	case e.LogicalSource == "":
		return fmt.Errorf("%w: no logical source name", ErrOntologyEventInvalid)
	case !e.Origin.Valid():
		return fmt.Errorf("%w: unknown origin %q (live, fill or repair)", ErrOntologyEventInvalid, e.Origin)
	case e.EventTime.IsZero():
		return fmt.Errorf("%w: no event time", ErrOntologyEventInvalid)
	}
	return nil
}

// OntologyEventKey derives an event key from the writer's natural key parts
// and the object: "oce_" + the hex sha256 of the parts joined by NUL.
func OntologyEventKey(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(p))
	}
	return "oce_" + hex.EncodeToString(h.Sum(nil))
}

// SortedProperties returns the distinct names of props, sorted.
func SortedProperties(props []string) []string {
	seen := make(map[string]bool, len(props))
	out := make([]string, 0, len(props))
	for _, p := range props {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// Signal payload keys of an ontology change signal.
const (
	OntologyPayloadKey         = "event_key"
	OntologyPayloadNamespace   = "namespace_id"
	OntologyPayloadObject      = "object_id"
	OntologyPayloadKind        = "kind"
	OntologyPayloadProperties  = "changed_properties"
	OntologyPayloadSource      = "logical_source"
	OntologyPayloadOrigin      = "origin"
	OntologyPayloadEventTime   = "event_time"
	OntologyPayloadLearnedAt   = "learned_at"
	OntologyPayloadDeclVersion = "decl_version"
)

// OntologyFromAgent is the producer named on an ontology change signal.
const OntologyFromAgent = "system:kernel"

// Signal renders the event as the signal the relay delivers. The timestamp
// is the learned time, so the engine's idempotency key (stream, payload,
// time) is stable across a redelivery of the same outbox row.
func (e OntologyChangeEvent) Signal() Signal {
	props := make([]any, len(e.ChangedProperties))
	for i, p := range e.ChangedProperties {
		props[i] = p
	}
	return Signal{
		StreamID:  OntologyStreamID(e.Kind, e.LogicalSource),
		FromAgent: OntologyFromAgent,
		Payload: map[string]any{
			OntologyPayloadKey:         e.Key,
			OntologyPayloadNamespace:   e.NamespaceID,
			OntologyPayloadObject:      e.ObjectID,
			OntologyPayloadKind:        e.Kind,
			OntologyPayloadProperties:  props,
			OntologyPayloadSource:      e.LogicalSource,
			OntologyPayloadOrigin:      string(e.Origin),
			OntologyPayloadEventTime:   e.EventTime.UTC().Format(time.RFC3339Nano),
			OntologyPayloadLearnedAt:   e.LearnedAt.UTC().Format(time.RFC3339Nano),
			OntologyPayloadDeclVersion: e.DeclVersion,
		},
		RawText:   fmt.Sprintf("%s %s changed (%s) from %s [%s]", e.Kind, e.ObjectID, strings.Join(e.ChangedProperties, ", "), e.LogicalSource, e.Origin),
		Timestamp: e.LearnedAt.UTC(),
	}
}

// OntologyChangeItem is one pending outbox row.
type OntologyChangeItem struct {
	ID    int64
	Event OntologyChangeEvent
}

// OntologyChangeOutbox is the outbox's read side for the relay. The write
// side is not a port on purpose: every writer emits inside its own
// transaction, through the one Postgres writer next to it, so there is no
// call a caller could make outside a write's transaction.
type OntologyChangeOutbox interface {
	// DeliverPending hands up to limit pending events, oldest first, to
	// deliver one at a time; each one deliver accepts (nil) is removed in the
	// same transaction, and the first refusal stops the batch with the rest
	// still pending (order is kept: a later event never overtakes an earlier
	// one). Returns how many were delivered.
	DeliverPending(ctx context.Context, limit int, deliver func(OntologyChangeItem) error) (int, error)
}

// DurableSignalReceiver is the journal-first intake (ADR-0112 §6): the
// signal is durable once it returns a sequence. The premium reactive engine
// satisfies it; the relay prefers it so "delivered" means journaled.
type DurableSignalReceiver interface {
	OnSignalDurable(ctx context.Context, signal Signal) (uint64, error)
}

// OntologyChangeRecorder lets a typed-row writer outside the kernel (the
// premium projector) add events to its typed-row transaction. A
// TypedRowTx implements it; the recorder fills what the writer cannot know
// (see RecordOntologyChanges).
type OntologyChangeRecorder interface {
	// RecordOntologyChanges writes changes to the outbox in this
	// transaction. For each change: Kind "" is resolved from the object id
	// (the declared kind of its stem, else the stem; an id without a kind
	// stem is not an ontology object and writes nothing); LogicalSource ""
	// is the evidence's source id; LearnedAt zero is the evidence's
	// ingested_at; DeclVersion 0 is the namespace's declarations version.
	RecordOntologyChanges(ctx context.Context, changes []ObjectChange) error
}

// ObjectChange is one object a typed-row write changed, as its writer
// knows it.
type ObjectChange struct {
	NamespaceID string
	ObjectID    string
	Kind        string
	Properties  []string
	EvidenceID  EvidenceID
	// WriteKey is the writer's natural key for the write (with the object it
	// becomes the event key): e.g. evidence id + mapping revision.
	WriteKey      string
	LogicalSource string
	Origin        OntologyOrigin
	EventTime     time.Time
	LearnedAt     time.Time
	DeclVersion   int64
}

// ontologyOriginKey carries a writer's origin to the store writes that emit
// on their own (ADR-0168 D1): a retirement, a reinstatement, a standalone
// typed-row write. The writer knows how the change came to happen (a fill, a
// repair, a live delivery); the store knows which objects changed.
type ontologyOriginKey struct{}

// WithOntologyOrigin returns ctx carrying origin for the ontology change
// events the store writes under it. An invalid origin is ignored.
func WithOntologyOrigin(ctx context.Context, origin OntologyOrigin) context.Context {
	if !origin.Valid() {
		return ctx
	}
	return context.WithValue(ctx, ontologyOriginKey{}, origin)
}

// OntologyOriginFrom returns the origin WithOntologyOrigin set, or def.
func OntologyOriginFrom(ctx context.Context, def OntologyOrigin) OntologyOrigin {
	if o, ok := ctx.Value(ontologyOriginKey{}).(OntologyOrigin); ok {
		return o
	}
	return def
}
