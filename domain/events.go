package domain

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Event is one n-ary OCCURRENCE — something that happened at a time, with
// typed participants (ADR-0108; memo §7B). Participants are Roles with real
// entity edges, never keys inside a payload: "hop distance to a sanctioned
// wallet" is only computable when the receiver is a row.
type Event struct {
	ID          EventID
	NamespaceID string
	// Type names the occurrence kind ("gate_passage", "transfer"). Data — the
	// kernel never branches on a value.
	Type       string
	OccurredAt time.Time
	EvidenceID EvidenceID
	// SourceRef is the source-native reference; with the namespace it is the
	// idempotency key.
	SourceRef string
	Roles     []EventRole
	// TimeBasis says which clock OccurredAt came from (ADR-0147 D8):
	// TimeBasisEvent, TimeBasisReceived, or "" when the writer did not say.
	TimeBasis string
	// Classification is the row's own classification (ADR-0158 D1): tags that
	// can only NARROW who sees the row, on top of what its evidence allows.
	// nil ≡ empty. Write-once with the row; see NormalizeRowClassification.
	Classification []string
	// Typed-row clocks and identity columns (ADR-0161 D5) — see TypedRowClocks.
	TypedRowClocks
}

// EventID identifies one event.
type EventID string

// EventRole is one participant edge: HOW (Role) an entity took part.
type EventRole struct {
	Role     string
	EntityID string
}

// Observation is one entity/predicate/value reading at a time — the substrate's
// high-volume shape (memo §7A/§7E). A raw observation is a partitioned row and
// deliberately NOT a KnowledgeItem: promotion to the semantic layers is a
// separate, rule-driven lane this type must not imply.
type Observation struct {
	NamespaceID string
	EntityID    string
	Predicate   string
	Value       StatementValue
	// Location is where the source placed the entity, when it said so. A
	// convenience column; a traversable location belongs in an event role.
	Location   string
	OccurredAt time.Time
	Confidence float64
	EvidenceID EvidenceID
	SourceRef  string
	// TimeBasis says which clock OccurredAt came from (ADR-0147 D8):
	// TimeBasisEvent, TimeBasisReceived, or "" when the writer did not say.
	TimeBasis string
	// Classification is the row's own classification (ADR-0158 D1): tags that
	// can only NARROW who sees the row, on top of what its evidence allows.
	// nil ≡ empty. Write-once with the row; see NormalizeRowClassification.
	Classification []string
	// Unit is the unit of the stored value (ADR-0161 D5): "" when the property
	// declares no unit, and also on rows written before ADR-0161 (whose column
	// is NULL — unknown). Written as given. Observations only: an event carries
	// no value.
	Unit string
	// Measurement is how the value was measured (ADR-0161 D4); nil = not
	// stated. RecordObservation refuses an invalid one (MeasurementContext.Validate).
	Measurement *MeasurementContext
	// Typed-row clocks and identity columns (ADR-0161 D5) — see TypedRowClocks.
	TypedRowClocks
}

// TypedRowClocks are the clocks and identity columns every typed row carries
// (ADR-0161 D5, D11). A zero field means "none or unknown", never a guess:
// rows written before ADR-0161 get theirs from a background backfill, which
// leaves what it cannot know empty.
type TypedRowClocks struct {
	// MappingRevision is the ingress mapping revision that wrote the row; 0
	// when the row came from no mapping or the revision is unknown. Since
	// ADR-0147 D17 it is a part of the row's identity: the store takes it from
	// a revision-qualified SourceRef (SplitTypedRowRef); a value given here
	// must agree with the ref, and a ref that is not revision-qualified
	// carries none (CheckTypedRowIdentity), or the write is refused.
	MappingRevision int
	// SourceRevision is the evidence revision the row was projected from; ""
	// when unknown (a legacy `@r<n>` row). Taken from the ref and checked like
	// MappingRevision.
	SourceRevision string
	// SourceRecordedAt is when the SOURCE system itself recorded the value
	// (ADR-0161 D5, revision 4): declared per mapping (a record's creation time
	// for its first value, a change-log date for a later change); zero when the
	// source gives none. Never filled from LearnedAt, the event time or a
	// record-level change time. Written as given.
	SourceRecordedAt time.Time
	// LearnedAt is when Cambrian received the value: its evidence row's
	// receipt time (evidence.ingested_at), or the write time for a row that
	// cites no evidence. SET BY THE STORE inside the insert and ignored on
	// input, so no producer path can omit it (ADR-0161 X1). Zero only on a
	// pre-ADR-0161 row whose evidence row is gone (unknown).
	LearnedAt time.Time
	// LogicalSource is the connected source the row came from: its evidence
	// row's source_id ("ingress:odoo-sale-order", the ontology outbox's
	// logical_source). SET BY THE STORE inside the insert and ignored on input
	// (ENG-2651, migration 0092), so a writer cannot claim another source. ""
	// when the row cites no evidence or its evidence was gone when 0092 ran
	// (unknown).
	LogicalSource string
	// AppliedAt is when the row was written: its insert time (created_at).
	// Set by the store; ignored on input.
	AppliedAt time.Time
}

// QualifySourceRef composes a typed-row identity from its parts: the inverse
// of ParseRevisionQualifiedRef, and the core twin of the ingress mapping's
// composer (premium ingressstudio.qualifySourceRef; a differential test there
// pins the two). ADR-0147 D17 stores the parts as typed columns and renders
// the string at the edge with this one function, so every external form of
// the identity stays exactly what it is. mappingRevision <= 0 means the row is
// not revision-qualified (a direct writer's ref): base is the whole identity.
func QualifySourceRef(base string, mappingRevision int, sourceRevision string) string {
	if mappingRevision <= 0 {
		return base
	}
	ref := base + "@r" + strconv.Itoa(mappingRevision)
	if sourceRevision != "" {
		ref += "#" + sourceRevision
	}
	return ref
}

// ParseRevisionQualifiedRef splits a typed-row identity written by an ingress
// mapping (ADR-0112 §11, ADR-0147 D2): `<base>@r<mapping revision>#<source
// revision>`, or the legacy `<base>@r<mapping revision>` written before
// ADR-0147, whose source revision is unknown (""). ok is false for any other
// ref (a direct writer's, an unqualified link ref). The clock backfill
// (ADR-0161 D11) applies the same rule in SQL; TestParseRevisionQualifiedRef
// and the backfill's Pg test pin the two to the same cases.
func ParseRevisionQualifiedRef(ref string) (base string, mappingRevision int, sourceRevision string, ok bool) {
	at := strings.LastIndex(ref, "@r")
	if at <= 0 {
		return "", 0, "", false
	}
	digits := ref[at+2:]
	if hash := strings.IndexByte(digits, '#'); hash >= 0 {
		digits, sourceRevision = digits[:hash], digits[hash+1:]
		if sourceRevision == "" {
			return "", 0, "", false
		}
	}
	// At most 9 digits: always fits the INTEGER column.
	if digits == "" || len(digits) > 9 {
		return "", 0, "", false
	}
	n := 0
	for _, c := range digits {
		if c < '0' || c > '9' {
			return "", 0, "", false
		}
		n = n*10 + int(c-'0')
	}
	if n <= 0 {
		return "", 0, "", false
	}
	return ref[:at], n, sourceRevision, true
}

// CheckTypedRowIdentity refuses typed-row identity columns that contradict the
// row's source_ref (ADR-0161 D5, ADR-0147 D17). Since D17 the store keeps the
// identity only as its parts (SplitTypedRowRef) and fills the mapping and
// source revision columns from them, so a clock that disagreed with the ref
// would either be lost or change the row's identity: it is refused. A
// revision-qualified ref may come with no clocks (the store fills them from
// the ref); a ref that is not revision-qualified must carry none.
func CheckTypedRowIdentity(sourceRef string, c TypedRowClocks) error {
	if c.MappingRevision < 0 {
		return fmt.Errorf("mapping_revision %d is negative", c.MappingRevision)
	}
	id := SplitTypedRowRef(sourceRef)
	if id.MappingRevision == 0 {
		if c.MappingRevision != 0 || c.SourceRevision != "" {
			return fmt.Errorf("mapping_revision %d / source_revision %q on source_ref %q, which is not revision-qualified "+
				"(ADR-0147 D17: the revision columns are the identity's parts)", c.MappingRevision, c.SourceRevision, sourceRef)
		}
		return nil
	}
	if c.MappingRevision != 0 && c.MappingRevision != id.MappingRevision {
		return fmt.Errorf("mapping_revision %d contradicts source_ref %q (revision %d)", c.MappingRevision, sourceRef, id.MappingRevision)
	}
	if (c.MappingRevision != 0 || c.SourceRevision != "") && c.SourceRevision != id.SourceRevision() {
		return fmt.Errorf("source_revision %q contradicts source_ref %q (source revision %q)", c.SourceRevision, sourceRef, id.SourceRevision())
	}
	return nil
}

// TypedRowIdentity is a typed row's identity as the store keeps it (ADR-0147
// D17): the parts of `<base>@r<mapping revision>#<source revision>` as typed
// columns instead of one packed string. SourceRef renders the string every
// external form shows; SplitTypedRowRef is its exact inverse, so a row's
// identity round-trips losslessly whatever ref its writer used.
type TypedRowIdentity struct {
	// BaseRef is the revision-independent part; the whole ref when the ref is
	// not revision-qualified (a direct writer's ref, or "" for none).
	BaseRef string
	// MappingRevision is the ingress mapping revision; 0 when the ref is not
	// revision-qualified.
	MappingRevision int
	// SourceRevisionKey is the source revision as 32 bytes when it is a
	// lowercase 64-hex SHA-256 digest (every evidence body digest); nil
	// otherwise.
	SourceRevisionKey []byte
	// SourceRevisionText is the source revision when it is not such a digest
	// (a change-log id, ADR-0162 D6); "" when it is one, or none is known.
	SourceRevisionText string
}

// SplitTypedRowRef splits a typed-row ref into its stored parts. A ref is
// revision-qualified only when ParseRevisionQualifiedRef accepts it AND
// QualifySourceRef renders the parts back to exactly the same string (so
// "x@r007" — a non-canonical revision — stays a whole base): the split is
// lossless for every string.
func SplitTypedRowRef(ref string) TypedRowIdentity {
	base, rev, srcRev, ok := ParseRevisionQualifiedRef(ref)
	if !ok || QualifySourceRef(base, rev, srcRev) != ref {
		return TypedRowIdentity{BaseRef: ref}
	}
	id := TypedRowIdentity{BaseRef: base, MappingRevision: rev}
	if key, isDigest := sourceRevisionDigest(srcRev); isDigest {
		id.SourceRevisionKey = key
	} else {
		id.SourceRevisionText = srcRev
	}
	return id
}

// TypedRowIdentityOf rebuilds an identity from its stored columns: a NULL
// mapping revision reads as 0, a NULL key or text as none.
func TypedRowIdentityOf(base string, mappingRevision *int32, key []byte, text *string) TypedRowIdentity {
	id := TypedRowIdentity{BaseRef: base}
	if mappingRevision != nil && *mappingRevision > 0 {
		id.MappingRevision = int(*mappingRevision)
	}
	if len(key) > 0 {
		id.SourceRevisionKey = key
	} else if text != nil {
		id.SourceRevisionText = *text
	}
	return id
}

// SourceRevision is the identity's source revision as text: the digest key in
// lowercase hex, else the text form ("" when none).
func (id TypedRowIdentity) SourceRevision() string {
	if len(id.SourceRevisionKey) > 0 {
		return hex.EncodeToString(id.SourceRevisionKey)
	}
	return id.SourceRevisionText
}

// SourceRef renders the identity as the string every external form shows.
func (id TypedRowIdentity) SourceRef() string {
	return QualifySourceRef(id.BaseRef, id.MappingRevision, id.SourceRevision())
}

// sourceRevisionDigest decodes a lowercase 64-hex SHA-256 digest; anything
// else (uppercase, another length, a change id) is not one, so rendering the
// key back to hex reproduces the original string exactly.
func sourceRevisionDigest(s string) ([]byte, bool) {
	if len(s) != 64 {
		return nil, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return nil, false
		}
	}
	key, err := hex.DecodeString(s)
	if err != nil {
		return nil, false
	}
	return key, true
}

// Time bases (ADR-0147 D8). Which clock a typed row's occurred_at is.
const (
	// TimeBasisEvent: the source's own event or change time, declared by the
	// writer's mapping.
	TimeBasisEvent = "event"
	// TimeBasisReceived: our receipt time, because the source's mapping
	// declared no event time. Only live deliveries may carry it; a history fill
	// without an event time is refused before anything is written.
	TimeBasisReceived = "received"
)

// Retirement reasons (ADR-0147 D6, D11). Why a typed row stopped counting.
const (
	// RetireSuperseded: a mapping repair produced a newer revision of the row.
	RetireSuperseded = "superseded"
	// RetireSourceDeleted: the source record the row came from was deleted.
	RetireSourceDeleted = "source_deleted"
)

// EventStore persists events and observations and answers the two question
// shapes this phase gates on (memo §14):
//
//	Point lookup — "where was that car last seen?"  → exact latest STORED row
//	History      — "everywhere it went yesterday"   → exact range over STORED rows
//
// Both are plain SQL over typed rows — no embedding, no model, no ranking.
// The guarantee is exact-over-stored-data; the identity behind an entity id
// remains epistemically uncertain, and nothing here claims world truth.
type EventStore interface {
	TypedRowWriter
	TypedRowTransactor

	// PointLookup returns the LATEST stored observation for the entity and
	// predicate, or nil when none exists — "no stored observation" is an
	// answer, never an error.
	PointLookup(ctx context.Context, namespace, entityID, predicate string) (*Observation, error)

	// History returns the entity's observations for the predicate within
	// [from, to), oldest first.
	History(ctx context.Context, namespace, entityID, predicate string, from, to time.Time) ([]Observation, error)

	// EventsForEntity returns events in which the entity held ANY role within
	// [from, to), oldest first, roles hydrated — the traversal §7B exists for.
	EventsForEntity(ctx context.Context, namespace, entityID string, from, to time.Time) ([]Event, error)
}

// TypedRowWriter is the write half of the typed-row store: what a producer
// (live delivery, history fill, repair promotion) writes and retires. The
// same methods run standalone (EventStore, one transaction each) or inside
// one shared transaction (TypedRowTx).
type TypedRowWriter interface {
	// RecordEvent appends one event with its roles, atomically. Idempotent on
	// (namespace, source_ref) when SourceRef is set: a replayed delivery
	// returns the existing id with inserted=false and writes nothing.
	RecordEvent(ctx context.Context, ev Event) (id EventID, inserted bool, err error)

	// RecordObservation appends one observation. Idempotent on
	// (namespace, source_ref) when SourceRef is set. A cleared row
	// (ValueTypeCleared, ADR-0161 D5) is written only when its source's
	// current value of the property is a value; otherwise nothing is written
	// and it returns ErrNothingToClear (not a failure).
	RecordObservation(ctx context.Context, ob Observation) (inserted bool, err error)

	// RetireRows records that the typed rows written under sourceRefs no longer
	// count (ADR-0147 D6): every read above, and the query plane, skip them.
	// A record beside the rows, never a delete or an edit of them — the rows
	// stay stored. Idempotent: an already-retired ref keeps its live retirement.
	// Every retirement that takes effect is appended to the retirement log
	// (ADR-0161 D5), so a retire → reinstate → re-retire keeps both intervals.
	// reason is RetireSuperseded or RetireSourceDeleted; retiredBy names what
	// retired them ("mapping_revision:3", a tombstone evidence id). Returns how
	// many refs this call newly retired.
	RetireRows(ctx context.Context, namespace string, sourceRefs []string, reason, retiredBy string) (int, error)

	// ReinstateRows lifts a retirement, for a repair rolled back to the
	// mapping revision that wrote the rows. Refs that are not retired are
	// ignored. Each reinstatement is appended to the retirement log (ADR-0161
	// D5): the row counts again from that time. Returns how many refs this
	// call reinstated.
	ReinstateRows(ctx context.Context, namespace string, sourceRefs []string) (int, error)
}

// TypedRowTransactor runs several typed-row writes, and a plugin's own rows,
// as ONE Postgres transaction (ADR-0161 D5, review F8): a repair promotion
// writes the new revision's rows and retires the old ones per delivery, so an
// interruption never leaves both revisions counting or neither. fn's error
// (or a panic) rolls everything back; nil commits. fn must not keep tx.
type TypedRowTransactor interface {
	InTypedRowTx(ctx context.Context, fn func(ctx context.Context, tx TypedRowTx) error) error
}

// TypedRowTx is one open typed-row transaction. Each TypedRowWriter call runs
// in its own savepoint: a refused write (an error) undoes only itself, so a
// caller may count the refusal and go on, as it would against EventStore.
// Exec and Query run a plugin's own statements (its registry rows) in the same
// transaction. Deliberately not a pgx type, so domain/ and plugins stay
// driver-free (the ErasureTx precedent); a driver error is returned wrapped
// (errors.As still finds it).
type TypedRowTx interface {
	TypedRowWriter
	// OntologyChangeRecorder: the ontology change events of the objects this
	// transaction's rows changed, written to the outbox in the transaction
	// (ADR-0168 D1). Part of the transaction on purpose — a writer cannot
	// emit them anywhere else.
	OntologyChangeRecorder
	// Exec runs one statement and returns the number of rows it affected.
	Exec(ctx context.Context, sql string, args ...any) (rowsAffected int64, err error)
	// Query runs one statement and calls row once per result row with a scan
	// function over that row's columns.
	Query(ctx context.Context, sql string, args []any, row func(scan func(dest ...any) error) error) error

	// CheckTypedRows validates rows exactly as RecordEvent / RecordObservation
	// would, writing nothing: one verdict per row, nil when the row is
	// writable, an error wrapping ErrKindRefused when the declarations refuse
	// it, any other error when the row is malformed. The bulk history path
	// (ADR-0162 D1) asks first, so a refusal is counted per row exactly as the
	// per-record path counts it.
	CheckTypedRows(ctx context.Context, rows []TypedRow) []error

	// MergeTypedRows writes a chunk of rows in this transaction (ADR-0162 D2):
	// the entities' object locks taken up front in sorted order, the rows
	// staged in temporary tables and inserted with their existing
	// value-identity keys (a repeated chunk inserts nothing), and each touched
	// entity's object row recomputed once. Every row must have passed
	// CheckTypedRows — an invalid row fails the whole merge. inserted[i]
	// reports whether rows[i] was new, as RecordEvent / RecordObservation do.
	MergeTypedRows(ctx context.Context, rows []TypedRow) (inserted []bool, err error)

	// MergeChunk is MergeTypedRows with the chunk's entity mints in the same
	// transaction (ENG-2435): each mint judged exactly as EntityStore.EnsureEntity
	// judges one (a refusal is that mint's error, never the chunk's), the
	// handles inserted before any object lock is taken — the order EnsureEntity
	// writes in, so a live mint and a chunk cannot deadlock — then the rows'
	// entities and the newly minted ones locked in one sorted pass, the rows
	// written, and each touched or minted entity's object row recomputed once.
	// MergeTypedRows is MergeChunk with no mints.
	MergeChunk(ctx context.Context, rows []TypedRow, mints []Entity) (ChunkMerge, error)

	// Identity binds the identity plane to this transaction (ENG-2435): reads
	// that see the transaction's own mints, and link writes judged by links —
	// the kernel's LinkStore, whose declarations are the enforcement point —
	// exactly as its PutLink judges one. Any other LinkStore is refused: the
	// three refusals must not be re-implemented beside it.
	Identity(links LinkStore) (IdentityTx, error)
}

// ChunkMerge is what MergeChunk did: Inserted per row (as MergeTypedRows),
// Minted per mint (created, as EnsureEntity's return), MintErrs per mint (nil,
// or why that mint was refused — an error wrapping ErrLinkRefused or
// ErrRowClassificationRefused, as EnsureEntity returns it).
type ChunkMerge struct {
	Inserted []bool
	// Skipped[i] is a cleared row (ADR-0161 D5) with nothing to clear — its
	// source's current value of the property is not a value — so no row was
	// written and none is stored: not an output (RecordObservation's
	// ErrNothingToClear).
	Skipped  []bool
	Minted   []bool
	MintErrs []error
}

// IdentityTx is the identity plane inside one typed-row transaction.
type IdentityTx interface {
	// GetEntity and ResolveEntityByLocal are EntityStore's reads, seeing the
	// transaction's own mints.
	GetEntity(ctx context.Context, namespace, id string) (Entity, bool, error)
	ResolveEntityByLocal(ctx context.Context, namespace, local string, limit int) ([]Entity, error)
	// PutLinks appends links in order, each judged as LinkStore.PutLink judges
	// one (defaults, the three refusals, cardinality "one" — against the
	// committed links and the earlier links of the batch — canonical order,
	// links_dedup). created[i] is PutLink's created; errs[i] is the refusal
	// PutLink would have returned for links[i] (nothing is written for it). A
	// non-nil err is a failed statement: the transaction is no longer usable.
	PutLinks(ctx context.Context, links []Link) (created []bool, errs []error, err error)
}

// TypedRow is one row of a bulk merge: exactly one of Event and Observation is
// set.
type TypedRow struct {
	Event       *Event
	Observation *Observation
}

// EvidenceTransformer is the transformation stage's add-many seam (ADR-0108
// D3): the outbox consumer hands each evidence row — bytes included — to every
// registered transformer, AFTER the archive write and never before (the two
// refusals, memo §10). Delivery is at-least-once, so a transformer must be
// replay-safe; the typed stores' source_ref idempotency makes that structural
// rather than each transformer's private discipline.
//
// A transformer that does not recognise the evidence returns (false, nil) —
// "not mine" and "mine but failed" must never look the same, because the
// second leaves the outbox item pending for retry and the first must not.
type EvidenceTransformer interface {
	// Name identifies the transformer in logs and metrics.
	Name() string
	// Transform processes one evidence delivery. handled=false means the
	// evidence is not this transformer's shape.
	Transform(ctx context.Context, ev Evidence, content []byte) (handled bool, err error)
}
