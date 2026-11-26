package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// PgEventStore is the Postgres adapter for domain.EventStore (ADR-0108).
// Tables come from migration 0014; no DDL here. Every read is exact over
// stored rows — no vectors, no ranking, no model anywhere in this file.
type PgEventStore struct {
	pool  *pgxpool.Pool
	kinds domain.KindSource
	// repair are the plugins' "inputs repaired" participants, run inside a
	// superseded retirement's transaction (ADR-0161 D10; WithRepairParticipants).
	repair []domain.InputsRepairedParticipant
}

// EventStoreOption configures a PgEventStore at construction.
type EventStoreOption func(*PgEventStore)

// WithRepairParticipants adds plugin participants (app.Registry.
// AddInputsRepairedParticipant) that mark their own records built on rows a
// mapping repair replaces, in the retirement's transaction. nil ones are
// skipped.
func WithRepairParticipants(ps ...domain.InputsRepairedParticipant) EventStoreOption {
	return func(s *PgEventStore) {
		for _, p := range ps {
			if p != nil {
				s.repair = append(s.repair, p)
			}
		}
	}
}

// ObservationKind is the reserved registry kind observations about an entity of
// no declared kind validate under (ADR-0110 D2; domain.ObservationKind).
const ObservationKind = domain.ObservationKind

// NewPgEventStore wraps an existing pool. kinds is the live ontology or a fixed
// *domain.KindRegistry; nil means no declared kinds.
func NewPgEventStore(pool *pgxpool.Pool, kinds domain.KindSource, opts ...EventStoreOption) *PgEventStore {
	if kinds == nil {
		kinds = (*domain.KindRegistry)(nil)
	}
	s := &PgEventStore{pool: pool, kinds: kinds}
	for _, o := range opts {
		o(s)
	}
	return s
}

var _ domain.EventStore = (*PgEventStore)(nil)

// RecordEvent inserts the event and its roles in one transaction, idempotent
// on (namespace, identity): the parts of its source_ref (ADR-0147 D17).
func (s *PgEventStore) RecordEvent(ctx context.Context, ev domain.Event) (id domain.EventID, inserted bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		id, inserted, err = s.recordEventTx(ctx, tx, ev)
		if err != nil || !inserted {
			return err
		}
		// ADR-0168 D1: a standalone write emits its own ontology change
		// events in its transaction (a typed-row transaction's writer names
		// its changes itself, RecordOntologyChanges).
		e := ev
		e.ID = id
		return recordObjectChangesTx(ctx, tx, s.kinds, ontologyKeyTypedRow, standaloneRowChanges(ctx, orDefaultNamespace(ev.NamespaceID), nil, &e), nil)
	})
	if err != nil {
		return "", false, err
	}
	return id, inserted, nil
}

// recordEventTx is RecordEvent inside tx (its own, or a TypedRowTx savepoint).
func (s *PgEventStore) recordEventTx(ctx context.Context, tx pgx.Tx, ev domain.Event) (domain.EventID, bool, error) {
	pe, err := s.checkEvent(ev)
	if err != nil {
		return "", false, err
	}
	ns, rowTags, declVersion := pe.ns, pe.rowTags, pe.declVersion
	id := ev.ID
	if id == "" {
		id = domain.EventID("evt_" + uuid.NewString())
	}
	// ADR-0147 D17 step 3: the evidence id is stored as its uuid.
	evidenceID, err := optionalEvidenceKey(ev.EvidenceID)
	if err != nil {
		return "", false, fmt.Errorf("event record: %w", err)
	}

	// The identity is stored as its parts (ADR-0147 D17): the mapping and
	// source revision columns come from the ref, never from a second input
	// (checkEvent refused clocks that disagree with it).
	ident := identityArgsOf(ev.SourceRef)
	var gotID string
	err = tx.QueryRow(ctx, `
		INSERT INTO events (id, namespace_id, event_type, occurred_at, evidence_id, base_ref, source_revision_key, time_basis, decl_version, classification,
			mapping_revision, source_revision, source_recorded_at, learned_at, logical_source)
		VALUES ($1,$2,$3,$4,$5::text::uuid,$6,$7,$8,$9,$10,$11,$12,$13,`+learnedAtExpr("$5::text::uuid")+`,`+logicalSourceExpr("$5::text::uuid")+`)
		ON CONFLICT `+objects.IdentityConflictTarget(false)+` DO NOTHING
		RETURNING id`,
		string(id), ns, ev.Type, ev.OccurredAt.UTC(), evidenceID, ident.base, ident.key, ev.TimeBasis,
		declVersionOrNil(declVersion), rowClassificationArg(rowTags),
		ident.rev, ident.text, timeOrNil(ev.SourceRecordedAt),
	).Scan(&gotID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx,
			`SELECT id FROM events WHERE namespace_id=$1 AND `+identityEquals("", 2),
			ns, ident.base, ident.revKey(), ident.keyKey(), ident.textKey()).Scan(&gotID); err != nil {
			return "", false, fmt.Errorf("event replay lookup: %w", err)
		}
		return domain.EventID(gotID), false, nil
	}
	if err != nil {
		return "", false, err
	}
	for _, r := range ev.Roles { // checkEvent refused an incomplete role
		if _, err := tx.Exec(ctx,
			`INSERT INTO event_roles (event_id, role, entity_id) VALUES ($1,$2,$3)`,
			gotID, r.Role, r.EntityID); err != nil {
			return "", false, err
		}
	}
	return domain.EventID(gotID), true, nil
}

// RecordObservation appends one observation, idempotent on (namespace,
// identity, occurred_at): the identity is the parts of its source_ref
// (ADR-0147 D17).
func (s *PgEventStore) RecordObservation(ctx context.Context, ob domain.Observation) (inserted bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		inserted, err = s.recordObservationTx(ctx, tx, ob, nil)
		if err != nil || !inserted {
			return err
		}
		// ADR-0168 D1: as RecordEvent.
		return recordObjectChangesTx(ctx, tx, s.kinds, ontologyKeyTypedRow, standaloneRowChanges(ctx, orDefaultNamespace(ob.NamespaceID), &ob, nil), nil)
	})
	if err != nil {
		return false, err
	}
	return inserted, nil
}

// recordObservationTx is RecordObservation inside tx (its own, or a TypedRowTx
// savepoint). pending is nil when the object row is recomputed here, after the
// insert; a TypedRowTx passes its own set instead and recomputes every touched
// object row once, before it commits (pgTypedRowTx.flushObjects, ENG-2461).
func (s *PgEventStore) recordObservationTx(ctx context.Context, tx pgx.Tx, ob domain.Observation, pending *objectRowsPending) (bool, error) {
	po, err := s.checkObservation(ctx, tx, ob)
	if err != nil {
		return false, err
	}
	ns, rowTags, declVersion := po.ns, po.rowTags, po.declVersion
	date, num, text, ent, dec, measurement := po.date, po.num, po.text, po.ent, po.dec, po.measurement
	conf := ob.Confidence
	if conf == 0 {
		conf = 1.0
	}
	// ADR-0147 D17 step 3: the evidence id is stored as its uuid.
	evidenceID, err := optionalEvidenceKey(ob.EvidenceID)
	if err != nil {
		return false, fmt.Errorf("observation record: %w", err)
	}
	// One transaction: the history row and the object row it may change commit
	// together (ADR-0149 D3). The entity's object lock is taken INSIDE the
	// insert (objects.LockedInsertCTE, ENG-1103): BEGIN → INSERT+lock →
	// [object row] → COMMIT, one round trip less than a separate lock
	// statement. The insert reads FROM l, so the lock is never skipped — also
	// for an entity no table kind declares today, because a live ontology
	// Apply may make it one (the rebuild then waits for this writer, or this
	// writer sees the new declarations after its lock).
	ident := identityArgsOf(ob.SourceRef) // ADR-0147 D17: the identity's parts
	tag, err := tx.Exec(ctx, objects.LockedInsertCTE("$17")+`
		INSERT INTO observations (namespace_id, entity_id, predicate, value_type,
			value_date, value_number, value_text, value_entity_id,
			location, occurred_at, confidence, evidence_id, base_ref, time_basis, decl_version, classification,
			mapping_revision, source_revision, unit, source_recorded_at, learned_at, measurement, value_decimal, source_revision_key, logical_source)
		SELECT $1::text, $2::text, $3::text, $4::text, $5::timestamptz, $6::double precision, $7::text, $8::text,
			$9::text, $10::timestamptz, $11::double precision, $12::text::uuid, $13::text, $14::text, $15::bigint, $16::text[],
			$18::integer, $19::text, $20::text, $21::timestamptz, `+learnedAtExpr("$12::text::uuid")+`, $22::jsonb, $23::numeric, $24::bytea,
			`+logicalSourceExpr("$12::text::uuid")+`
		FROM l
		WHERE $4::text <> '`+domain.ValueTypeCleared+`' OR `+objects.ClearAdmissible("$1::text", "$2::text", "$3::text", "$12::text::uuid")+`
		ON CONFLICT `+objects.IdentityConflictTarget(true)+` DO NOTHING`,
		ns, ob.EntityID, ob.Predicate, ob.Value.Type,
		date, num, text, ent,
		ob.Location, ob.OccurredAt.UTC(), conf, evidenceID, ident.base, ob.TimeBasis,
		declVersionOrNil(declVersion), rowClassificationArg(rowTags),
		objects.EntityLockKey(ns, ob.EntityID),
		ident.rev, ident.text, ob.Unit, timeOrNil(ob.SourceRecordedAt), measurement, dec, ident.key)
	if err != nil {
		return false, err
	}
	inserted := tag.RowsAffected() == 1
	if !inserted && ob.Value.Type == domain.ValueTypeCleared {
		// Not written: a retry of a stored clear (already stored, as any
		// conflict), or nothing to clear (ADR-0161 D5) — not an output.
		stored := false
		if ident.base != "" {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM observations WHERE namespace_id = $1 AND `+
				identityEquals("", 2)+` AND occurred_at = $6)`, ns, ident.base, ident.revKey(), ident.keyKey(), ident.textKey(),
				ob.OccurredAt.UTC()).Scan(&stored); err != nil {
				return false, err
			}
		}
		if !stored {
			return false, domain.ErrNothingToClear
		}
	}
	if inserted {
		if pending != nil {
			// The lock the insert took is held until the typed-row
			// transaction ends, so the deferred recompute runs under it.
			pending.add(ns, ob.EntityID)
			return true, nil
		}
		// The registry check happens here, after the lock (ApplyLockedStateTx).
		if err := objects.ApplyLockedStateTx(ctx, tx, s.kinds, ns, ob.EntityID); err != nil {
			return false, err
		}
	}
	return inserted, nil
}

// observationColumns is the observation row as scanObservation reads it. The
// identity is read as its parts (base_ref, source_revision_key, and the
// revision columns) and rendered to source_ref in Go (ADR-0147 D17).
const observationColumns = `namespace_id, entity_id, predicate, value_type,
	value_date, value_number, value_text, value_entity_id, value_decimal::text,
	location, occurred_at, confidence, evidence_id::text AS evidence_id, base_ref, source_revision_key, time_basis, classification,
	mapping_revision, source_revision, unit, source_recorded_at, learned_at, created_at, measurement, logical_source`

// learnedAtExpr is the learned_at a typed-row insert writes (ADR-0161 D5): the
// cited evidence row's receipt time (evidence.ingested_at, "when WE received
// it", migration 0011), or the insert's own time when the row cites no evidence
// row the store can find: then the write IS when Cambrian learned the value —
// an upper bound, never a guess at an earlier time. Computed inside the insert
// statement rather than passed by producers, so every producer path writes it
// and no crash can leave a row without it (ADR-0161 X1). evidenceParam is the
// statement's evidence-id parameter.
func learnedAtExpr(evidenceParam string) string {
	return `COALESCE((SELECT lev.ingested_at FROM evidence lev WHERE lev.id = ` + evidenceParam + `), now())`
}

// logicalSourceExpr is a typed row's logical_source at insert (ENG-2651,
// migration 0092): the evidence's source_id, read in the same statement, so the
// row records the connected source it came from whatever the writer says.
// NULL without evidence (an unknown source to every reader).
func logicalSourceExpr(evidenceParam string) string {
	return `(SELECT lsev.source_id FROM evidence lsev WHERE lsev.id = ` + evidenceParam + `)`
}

// measurementArg validates an observation's measurement context (ADR-0161
// D4) and renders it for the JSONB column; nil stores NULL (not stated).
func measurementArg(m *domain.MeasurementContext) ([]byte, error) {
	if m == nil {
		return nil, nil
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(m)
}

// measurementRead decodes the stored measurement context; NULL = nil.
func measurementRead(raw []byte) (*domain.MeasurementContext, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m domain.MeasurementContext
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("observation measurement: %w", err)
	}
	return &m, nil
}

// timeOrNil stores a zero time as NULL (unknown), never as year 1.
func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// scanClocks fills the typed-row clocks from their nullable columns; NULL
// (none or unknown) reads as the zero value. The mapping and source revisions
// are the identity's (ADR-0147 D17): id is the row's identity as read.
func scanClocks(c *domain.TypedRowClocks, id domain.TypedRowIdentity, recorded, learned *time.Time, applied time.Time) {
	c.MappingRevision = id.MappingRevision
	if id.MappingRevision > 0 {
		c.SourceRevision = id.SourceRevision()
	}
	if recorded != nil {
		c.SourceRecordedAt = *recorded
	}
	if learned != nil {
		c.LearnedAt = *learned
	}
	c.AppliedAt = applied
}

// notRetired is the predicate every counted read of a typed row carries
// (ADR-0147 D6): the row's identity has no live retirement. alias is the
// table alias, or the table name when the query has none. A row with an empty
// identity can never be retired, so it always passes.
func notRetired(alias string) string { return objects.NotRetired(alias) }

// latestRevision keeps only the LATEST revision of an edited occurrence (owner
// decision 2026-11-14, ENG-1026; ADR-0147 D4/D7): an edited source record arrives as
// a NEW evidence row whose revises_id names the previous one, and its event is a new
// row — so the latest revision is the event whose evidence no later evidence row
// revises. Event LISTS and COUNTS (events, the catalog's event listing and counts,
// related-event co-occurrence and df) apply it beside notRetired; history views do
// not, they keep every revision. No identity parsing: the evidence chain is the
// identity of an edit. Served by idx_evidence_revises_id (migration 0050).
func latestRevision(alias string) string {
	return ` AND NOT EXISTS (SELECT 1 FROM evidence nv WHERE nv.revises_id = ` + alias + `.evidence_id)`
}

// rowClassificationArg is a normalized row classification as the NOT NULL
// TEXT[] column takes it: nil (empty, ADR-0158 D1) becomes '{}', never SQL NULL.
func rowClassificationArg(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}

// rowClassificationRead maps a stored row classification back to the domain's
// form: an empty array reads as nil, so an unclassified row compares equal to one
// built without the field.
func rowClassificationRead(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	return tags
}

// checkTimeBasis refuses a time basis the domain does not name, so a typo in a
// writer cannot mint a third clock nobody reads.
func checkTimeBasis(b string) error {
	switch b {
	case "", domain.TimeBasisEvent, domain.TimeBasisReceived:
		return nil
	}
	return fmt.Errorf("unknown time basis %q (want %q or %q)", b, domain.TimeBasisEvent, domain.TimeBasisReceived)
}

func scanObservation(row pgx.Row) (*domain.Observation, error) {
	var ob domain.Observation
	var date *time.Time
	var num *float64
	var text, ent, dec, evidenceID, srcRev, unit *string
	var rev *int32
	var base string
	var key []byte
	var recorded, learned *time.Time
	var applied time.Time
	var measurement []byte
	var logicalSource *string
	if err := row.Scan(&ob.NamespaceID, &ob.EntityID, &ob.Predicate, &ob.Value.Type,
		&date, &num, &text, &ent, &dec,
		&ob.Location, &ob.OccurredAt, &ob.Confidence, &evidenceID, &base, &key, &ob.TimeBasis,
		&ob.Classification, &rev, &srcRev, &unit, &recorded, &learned, &applied, &measurement, &logicalSource); err != nil {
		return nil, err
	}
	id := domain.TypedRowIdentityOf(base, rev, key, srcRev)
	ob.SourceRef = id.SourceRef()
	m, err := measurementRead(measurement)
	if err != nil {
		return nil, err
	}
	ob.Measurement = m
	scanClocks(&ob.TypedRowClocks, id, recorded, learned, applied)
	if logicalSource != nil {
		ob.LogicalSource = *logicalSource
	}
	if unit != nil {
		ob.Unit = *unit
	}
	ob.Classification = rowClassificationRead(ob.Classification)
	switch {
	case dec != nil:
		ob.Value.Decimal = *dec
	case date != nil:
		ob.Value.Date = *date
	case num != nil:
		ob.Value.Number = *num
	case text != nil:
		setTextValue(&ob.Value, *text)
	case ent != nil:
		ob.Value.EntityRef = *ent
	}
	if evidenceID != nil {
		ob.EvidenceID = domain.EvidenceIDFromKey(*evidenceID)
	}
	return &ob, nil
}

// PointLookup: the latest STORED value of the property; nil when none — an
// answer, not an error. A source whose latest row is a clear holds no value
// (ADR-0161 D6, latestValueSQL), so a cleared property answers nil.
func (s *PgEventStore) PointLookup(ctx context.Context, namespace, entityID, predicate string) (*domain.Observation, error) {
	namespace = orDefaultNamespace(namespace)
	ob, err := scanObservation(s.pool.QueryRow(ctx, latestValueSQL(notRetired("observations")),
		namespace, entityID, predicate))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return ob, err
}

// latestValueSQL is the point read of one entity's property under the
// typed-absence rule (ADR-0161 revision 5, D6; ENG-2574): each source's
// latest row by event time (then id) — a source is the cited evidence's
// source_id, as objects.Current takes it — stands for that source; a source
// whose latest row is a `cleared` row holds no value; the answer is the latest
// of the remaining sources' rows, or none. filter narrows the rows first
// (retirement, the caller's fence, an instrument): a row the caller may not
// read takes no part, so a hidden clear removes nothing, exactly as a hidden
// value adds nothing. Parameters $1..$3 are namespace, entity, predicate;
// filter conditions name the table `observations`.
func latestValueSQL(filter string) string {
	return `WITH c AS (
		SELECT observations.*, row_number() OVER (PARTITION BY COALESCE(e.source_id, '')
			ORDER BY ` + objects.LatestRowOrder("observations") + `) AS source_rank
		FROM observations LEFT JOIN evidence e ON e.id = observations.evidence_id
		WHERE observations.namespace_id=$1 AND observations.entity_id=$2 AND observations.predicate=$3` + filter + `)
		SELECT ` + observationColumns + ` FROM c
		WHERE source_rank = 1 AND value_type <> '` + domain.ValueTypeCleared + `'
		ORDER BY occurred_at DESC, id DESC LIMIT 1`
}

// History: exact range scan, oldest first.
func (s *PgEventStore) History(ctx context.Context, namespace, entityID, predicate string, from, to time.Time) ([]domain.Observation, error) {
	namespace = orDefaultNamespace(namespace)
	rows, err := s.pool.Query(ctx, `
		SELECT `+observationColumns+` FROM observations
		WHERE namespace_id=$1 AND entity_id=$2 AND predicate=$3
		  AND occurred_at >= $4 AND occurred_at < $5`+notRetired("observations")+`
		ORDER BY occurred_at, id`,
		namespace, entityID, predicate, from.UTC(), to.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Observation
	for rows.Next() {
		ob, err := scanObservation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ob)
	}
	return out, rows.Err()
}

// EventsForEntity: every event the entity participated in, roles hydrated.
// It is EventsForEntities with one id, so the two never disagree.
func (s *PgEventStore) EventsForEntity(ctx context.Context, namespace, entityID string, from, to time.Time) ([]domain.Event, error) {
	byEntity, err := s.EventsForEntities(ctx, namespace, []string{entityID}, from, to)
	if err != nil {
		return nil, err
	}
	return byEntity[entityID], nil
}

// EventsForEntities is EventsForEntity over a set of entities in two round
// trips whatever the set's size: one statement for the events (each entity's
// own [from, to) range, oldest first, retired rows excluded — ADR-0147 D6 via
// notRetired) and one for every returned event's roles. The query plane's
// traverse reads a whole frontier through it (T-20261112-traverse-still-reads-
// events-once-per-frontier); before it, a hop cost one statement per frontier
// entity plus one per event.
//
// An event several requested entities took part in is returned under each of
// them, sharing one Roles slice — callers must not mutate it.
func (s *PgEventStore) EventsForEntities(ctx context.Context, namespace string, entityIDs []string, from, to time.Time) (map[string][]domain.Event, error) {
	namespace = orDefaultNamespace(namespace)
	out := map[string][]domain.Event{}
	if len(entityIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.entity_id, `+eventColumnsOn("e")+`
		FROM (SELECT DISTINCT event_id, entity_id FROM event_roles WHERE entity_id = ANY($4::text[])) r
		JOIN events e ON e.id = r.event_id
		WHERE e.namespace_id=$1 AND e.occurred_at >= $2 AND e.occurred_at < $3`+notRetired("e")+`
		ORDER BY r.entity_id, e.occurred_at, e.id`,
		namespace, from.UTC(), to.UTC(), entityIDs)
	if err != nil {
		return nil, err
	}
	type keyed struct {
		entity string
		ev     domain.Event
	}
	var all []keyed
	var ids []string
	seen := map[string]bool{}
	for rows.Next() {
		var k keyed
		ev, err := scanTypedEvent(rows, &k.entity)
		if err != nil {
			rows.Close()
			return nil, err
		}
		k.ev = ev
		all = append(all, k)
		if id := string(ev.ID); !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	roles, err := eventRoles(ctx, s.pool, ids)
	if err != nil {
		return nil, err
	}
	for _, k := range all {
		k.ev.Roles = roles[string(k.ev.ID)]
		out[k.entity] = append(out[k.entity], k.ev)
	}
	return out, nil
}

// eventColumnsOn is the event row as scanTypedEvent reads it, over the events table
// aliased alias. Shared with the query plane's fenced events read, so the two
// never scan different columns.
func eventColumnsOn(alias string) string {
	return alias + ".id, " + alias + ".namespace_id, " + alias + ".event_type, " + alias + ".occurred_at, " +
		alias + ".evidence_id::text, " + alias + ".base_ref, " + alias + ".source_revision_key, " + alias + ".time_basis, " + alias + ".classification, " +
		alias + ".mapping_revision, " + alias + ".source_revision, " + alias + ".source_recorded_at, " +
		alias + ".learned_at, " + alias + ".created_at, " + alias + ".logical_source"
}

// scanTypedEvent scans eventColumnsOn, after any leading columns the caller selected
// first (lead), into an Event without roles.
func scanTypedEvent(rows pgx.Rows, lead ...any) (domain.Event, error) {
	var ev domain.Event
	var id string
	var evidenceID, srcRev *string
	var rev *int32
	var base string
	var key []byte
	var recorded, learned *time.Time
	var applied time.Time
	var logicalSource *string
	dest := append(lead, &id, &ev.NamespaceID, &ev.Type, &ev.OccurredAt, &evidenceID, &base, &key, &ev.TimeBasis,
		&ev.Classification, &rev, &srcRev, &recorded, &learned, &applied, &logicalSource)
	if err := rows.Scan(dest...); err != nil {
		return domain.Event{}, err
	}
	ident := domain.TypedRowIdentityOf(base, rev, key, srcRev)
	ev.SourceRef = ident.SourceRef()
	scanClocks(&ev.TypedRowClocks, ident, recorded, learned, applied)
	if logicalSource != nil {
		ev.LogicalSource = *logicalSource
	}
	ev.Classification = rowClassificationRead(ev.Classification)
	ev.ID = domain.EventID(id)
	if evidenceID != nil {
		ev.EvidenceID = domain.EvidenceIDFromKey(*evidenceID)
	}
	return ev, nil
}

// eventRoles loads the roles of a set of events in ONE statement, each event's
// roles ordered by role then entity — the order EventsForEntity always returned.
func eventRoles(ctx context.Context, q pgxQuerier, eventIDs []string) (map[string][]domain.EventRole, error) {
	out := map[string][]domain.EventRole{}
	if len(eventIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx,
		`SELECT event_id, role, entity_id FROM event_roles WHERE event_id = ANY($1::text[])
		ORDER BY event_id, role, entity_id`, eventIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var r domain.EventRole
		if err := rows.Scan(&id, &r.Role, &r.EntityID); err != nil {
			return nil, err
		}
		out[id] = append(out[id], r)
	}
	return out, rows.Err()
}

// RetireRows records that the rows written under sourceRefs no longer count
// (ADR-0147 D6, D11). One statement, so a batch is retired whole or not at all.
// A ref that is already retired keeps its live retirement; one that was
// reinstated is retired again with this call's reason. Every retirement that
// takes effect is appended to typed_row_retirement_log in the same statement
// (ADR-0161 D5): typed_row_retirements is the current state derived from that
// log, kept beside it so the counted-read predicate (objects.NotRetired) stays
// one indexed lookup.
func (s *PgEventStore) RetireRows(ctx context.Context, namespace string, sourceRefs []string, reason, retiredBy string) (n int, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		n, err = s.retireRowsTx(ctx, tx, namespace, sourceRefs, reason, retiredBy, nil)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (s *PgEventStore) retireRowsTx(ctx context.Context, tx pgx.Tx, namespace string, sourceRefs []string, reason, retiredBy string, seen emittedSet) (int, error) {
	switch reason {
	case domain.RetireSuperseded, domain.RetireSourceDeleted:
	default:
		return 0, fmt.Errorf("retire rows: unknown reason %q (want %q or %q)",
			reason, domain.RetireSuperseded, domain.RetireSourceDeleted)
	}
	refs := nonEmpty(sourceRefs) // fact_backfill_lister.go; an empty ref cannot be retired
	if len(refs) == 0 {
		return 0, nil
	}
	namespace = orDefaultNamespace(namespace)
	// Keyed on the identity's parts (ADR-0147 D17), as the typed rows are.
	k := identityKeysOf(refs)
	n, err := s.retirementTx(ctx, tx, namespace, k, ontologyKeyRetire, reason, retiredBy, seen, `
		WITH changed AS (
			INSERT INTO typed_row_retirements (namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text, reason, retired_by)
			SELECT $1, i.base, i.rev, i.key, i.txt, $6, $7
			FROM unnest($2::text[], $3::int[], $4::bytea[], $5::text[]) AS i(base, rev, key, txt)
			ON CONFLICT (namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text) DO UPDATE SET
				reason = EXCLUDED.reason, retired_by = EXCLUDED.retired_by,
				retired_at = now(), reinstated_at = NULL
			WHERE typed_row_retirements.reinstated_at IS NOT NULL
			RETURNING namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text, reason, retired_by, retired_at)
		INSERT INTO typed_row_retirement_log (namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text, kind, reason, retired_by, at)
		SELECT namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text, 'retire', reason, retired_by, retired_at FROM changed
		RETURNING base_ref, mapping_revision, source_revision_key, source_revision_text, at`,
		namespace, k.bases, k.revs, k.keys, k.texts, reason, retiredBy)
	if err != nil {
		return 0, fmt.Errorf("retire rows: %w", err)
	}
	// ADR-0161 D10: a superseded retirement is a mapping repair replacing
	// these rows; the run-ledger entries that cited their revisions are marked
	// "inputs repaired" in this transaction, so no repair path can retire
	// without marking. A source-side deletion is not a repair.
	if n > 0 && reason == domain.RetireSuperseded {
		if _, err := markInputsRepairedTx(ctx, tx, namespace, k, retiredBy, s.repair); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// retirementTx runs one retirement statement (it changes the current state and
// appends the log entries, returning each appended entry's identity and time;
// its count is the entries appended) and, in the same transaction, re-derives
// the object rows of the entities whose observations the identities name
// (ADR-0149 D3): a retired observation no longer counts toward "current". The
// objects whose rows the statement changed get their ontology change events
// in the same transaction (ADR-0168 D1; op is retire or reinstate).
func (s *PgEventStore) retirementTx(ctx context.Context, tx pgx.Tx, namespace string, k identityKeys, op, reason, retiredBy string, seen emittedSet, stmt string, args ...any) (int, error) {
	logRows, err := tx.Query(ctx, stmt, args...)
	if err != nil {
		return 0, err
	}
	changed, err := pgx.CollectRows(logRows, func(r pgx.CollectableRow) (retirementChange, error) {
		var c retirementChange
		err := r.Scan(&c.base, &c.rev, &c.key, &c.txt, &c.at)
		return c, err
	})
	if err != nil {
		return 0, err
	}
	affected := len(changed)
	if affected == 0 {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT o.entity_id
		FROM unnest($2::text[], $3::int[], $4::bytea[], $5::text[]) AS i(base, rev, key, txt)
		JOIN observations o ON o.namespace_id = $1 AND `+identityMatchesKeys("o", "i"),
		namespace, k.bases, k.revs, k.keys, k.texts)
	if err != nil {
		return 0, err
	}
	entities, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	if err := objects.ApplyStateTx(ctx, tx, s.kinds, namespace, entities...); err != nil {
		return 0, err
	}
	if err := s.emitRetirementChanges(ctx, tx, namespace, op, reason, retiredBy, changed, seen); err != nil {
		return 0, err
	}
	return affected, nil
}

// ReinstateRows lifts the live retirement of each ref, keeping the record that
// it was once retired, and appends a reinstate entry to the retirement log
// (ADR-0161 D5): the row counts again from now.
func (s *PgEventStore) ReinstateRows(ctx context.Context, namespace string, sourceRefs []string) (n int, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		n, err = s.reinstateRowsTx(ctx, tx, namespace, sourceRefs, nil)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (s *PgEventStore) reinstateRowsTx(ctx context.Context, tx pgx.Tx, namespace string, sourceRefs []string, seen emittedSet) (int, error) {
	refs := nonEmpty(sourceRefs) // fact_backfill_lister.go; an empty ref cannot be retired
	if len(refs) == 0 {
		return 0, nil
	}
	namespace = orDefaultNamespace(namespace)
	// The reinstate entry carries the reason and retired_by of the retirement
	// it ends, so the log alone tells which interval closed (ReinstateRows
	// names no actor of its own).
	k := identityKeysOf(refs)
	n, err := s.retirementTx(ctx, tx, namespace, k, ontologyKeyReinstate, "", "", seen, `
		WITH changed AS (
			UPDATE typed_row_retirements rt SET reinstated_at = now()
			FROM unnest($2::text[], $3::int[], $4::bytea[], $5::text[]) AS i(base, rev, key, txt)
			WHERE rt.namespace_id = $1 AND rt.base_ref = i.base AND rt.mapping_revision = i.rev
			  AND rt.source_revision_key = i.key AND rt.source_revision_text = i.txt AND rt.reinstated_at IS NULL
			RETURNING rt.namespace_id, rt.base_ref, rt.mapping_revision, rt.source_revision_key, rt.source_revision_text,
				rt.reason, rt.retired_by, rt.reinstated_at)
		INSERT INTO typed_row_retirement_log (namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text, kind, reason, retired_by, at)
		SELECT namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text, 'reinstate', reason, retired_by, reinstated_at FROM changed
		RETURNING base_ref, mapping_revision, source_revision_key, source_revision_text, at`,
		namespace, k.bases, k.revs, k.keys, k.texts)
	if err != nil {
		return 0, fmt.Errorf("reinstate rows: %w", err)
	}
	return n, nil
}

// preparedEvent is an event that passed checkEvent, with what its insert
// needs. preparedObservation likewise. Both paths — one row at a time
// (recordEventTx, recordObservationTx) and a chunk merge (MergeTypedRows) —
// validate through these, so the two cannot accept different rows.
type preparedEvent struct {
	ns          string
	rowTags     []string
	declVersion int64
}

type preparedObservation struct {
	ns          string
	rowTags     []string
	declVersion int64
	date        *time.Time
	num         *float64
	text, ent   *string
	dec         *string // canonical decimal text, bound to NUMERIC
	measurement []byte  // JSONB, nil = not stated (ADR-0161 D4)
}

// checkEvent validates one event row exactly as its insert requires.
func (s *PgEventStore) checkEvent(ev domain.Event) (preparedEvent, error) {
	if ev.Type == "" || ev.OccurredAt.IsZero() {
		return preparedEvent{}, fmt.Errorf("event record: type and occurred_at are required")
	}
	if err := checkTimeBasis(ev.TimeBasis); err != nil {
		return preparedEvent{}, fmt.Errorf("event record: %w", err)
	}
	rowTags, err := domain.NormalizeRowClassification(ev.Classification)
	if err != nil {
		return preparedEvent{}, fmt.Errorf("event record: %w", err)
	}
	if err := domain.CheckTypedRowIdentity(ev.SourceRef, ev.TypedRowClocks); err != nil {
		return preparedEvent{}, fmt.Errorf("event record: %w", err)
	}
	for _, r := range ev.Roles {
		if r.Role == "" || r.EntityID == "" {
			return preparedEvent{}, fmt.Errorf("event record: a role needs both role and entity_id")
		}
	}
	// A DECLARED event type (KindSpec.EventTypes) must carry its declared roles;
	// an undeclared type passes (ADR-0110 D2 monotonic adoption). The refusal
	// names the constraint and wraps domain.ErrKindRefused.
	ns := orDefaultNamespace(ev.NamespaceID)
	reg := s.kinds.KindsFor(ns)
	if err := reg.ValidateEvent(ev); err != nil {
		return preparedEvent{}, err
	}
	return preparedEvent{ns: ns, rowTags: rowTags, declVersion: reg.Version()}, nil
}

// checkObservation validates one observation row exactly as its insert
// requires; q reads the evidence source of a derived property.
func (s *PgEventStore) checkObservation(ctx context.Context, q rowQuerier, ob domain.Observation) (preparedObservation, error) {
	if ob.EntityID == "" || ob.Predicate == "" || ob.OccurredAt.IsZero() {
		return preparedObservation{}, fmt.Errorf("observation record: entity_id, predicate and occurred_at are required")
	}
	if err := checkTimeBasis(ob.TimeBasis); err != nil {
		return preparedObservation{}, fmt.Errorf("observation record: %w", err)
	}
	rowTags, err := domain.NormalizeRowClassification(ob.Classification)
	if err != nil {
		return preparedObservation{}, fmt.Errorf("observation record: %w", err)
	}
	if err := domain.CheckTypedRowIdentity(ob.SourceRef, ob.TypedRowClocks); err != nil {
		return preparedObservation{}, fmt.Errorf("observation record: %w", err)
	}
	measurement, err := measurementArg(ob.Measurement)
	if err != nil {
		return preparedObservation{}, fmt.Errorf("observation record: %w", err)
	}
	// An observation about an object of a declared kind (its entity's id stem
	// is the kind's prefix) validates against that kind (ADR-0149 D3): strict
	// refuses an undeclared predicate, open keeps it. Any other observation
	// validates under the reserved "observation" kind (ADR-0110 D2) —
	// per-PREDICATE opt-in: a declared predicate is constrained, an undeclared
	// one passes, so declaring temperature_c cannot break an unrelated stream
	// (monotonic adoption at observation granularity).
	ns := orDefaultNamespace(ob.NamespaceID)
	reg := s.kinds.KindsFor(ns)
	if ob.Value.Type == domain.ValueTypeCleared {
		// A typed absence (ADR-0161 D5): no value columns, refused on a series
		// or an undeclared property of a strict kind; whether it lands at all
		// is decided by the insert (objects.ClearAdmissible).
		if obj, ok := reg.ObjectKind(ob.EntityID); ok {
			vs, declared := obj.Predicates[ob.Predicate]
			if err := domain.CheckClearedObservation(obj.Kind, ob.Predicate, vs, declared, obj.Open); err != nil {
				return preparedObservation{}, fmt.Errorf("observation about a %q object: %w", obj.Kind, err)
			}
		} else if spec, ok := reg.Spec(ObservationKind); ok {
			if vs, declared := spec.Predicates[ob.Predicate]; declared {
				if err := domain.CheckClearedObservation(ObservationKind, ob.Predicate, vs, true, true); err != nil {
					return preparedObservation{}, err
				}
			}
		}
		return preparedObservation{ns: ns, rowTags: rowTags, declVersion: reg.Version(), measurement: measurement}, nil
	}
	if obj, ok := reg.ObjectKind(ob.EntityID); ok {
		v := ob.Value
		v.Predicate = ob.Predicate
		if err := reg.ValidateValues(obj.Kind, []domain.StatementValue{v}); err != nil {
			return preparedObservation{}, fmt.Errorf("observation about a %q object: %w", obj.Kind, err)
		}
		if err := s.refuseSourceValueOfDerived(ctx, q, obj, ob); err != nil {
			return preparedObservation{}, err
		}
	} else if spec, ok := reg.Spec(ObservationKind); ok {
		if _, declared := spec.Predicates[ob.Predicate]; declared {
			v := ob.Value
			v.Predicate = ob.Predicate
			if err := reg.ValidateValues(ObservationKind, []domain.StatementValue{v}); err != nil {
				return preparedObservation{}, err
			}
		}
	}
	// The row's unit against the property's storage unit (ADR-0161 D2): the
	// mapping converts, this refuses a row that was not converted.
	if spec, declared := reg.PropertySpec(ob.EntityID, ob.Predicate); declared {
		if err := domain.CheckObservationUnit(spec, ob.Unit); err != nil {
			return preparedObservation{}, fmt.Errorf("observation record %s/%s: %w", ob.EntityID, ob.Predicate, err)
		}
	}
	date, num, text, ent, dec, ok := typedValueColumns(ob.Value)
	if !ok {
		return preparedObservation{}, fmt.Errorf("observation record: unknown value type %q or malformed value", ob.Value.Type)
	}
	return preparedObservation{ns: ns, rowTags: rowTags, declVersion: reg.Version(),
		date: date, num: num, text: text, ent: ent, dec: dec, measurement: measurement}, nil
}

// refuseSourceValueOfDerived refuses an observation of a derived property
// (ADR-0161 D1) unless it comes from the property's own function: its
// evidence's source is domain.DerivedSource(function). A mapping can never
// target a derived property — the refusal is ErrKindRefused, which the ingress
// projection reports per row like any declaration refusal — so a source value
// never sits beside the derived one (internal/objects.Current ignores it too).
func (s *PgEventStore) refuseSourceValueOfDerived(ctx context.Context, q rowQuerier, obj domain.KindSpec, ob domain.Observation) error {
	vs := obj.Predicates[ob.Predicate]
	if !vs.Origin.IsDerived() {
		return nil
	}
	want := domain.DerivedSource(vs.Origin.Derived.Function)
	var source string
	if ob.EvidenceID != "" {
		err := q.QueryRow(ctx, `SELECT source_id FROM evidence WHERE id = evidence_id_key($1)`, string(ob.EvidenceID)).Scan(&source)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("observation record: reading the evidence source of a derived property: %w", err)
		}
	}
	if source != want {
		return fmt.Errorf("%w: %s.%s is derived by %s; only that function writes it, a source value (from %q) cannot",
			domain.ErrKindRefused, obj.Kind, ob.Predicate, vs.Origin.Derived.Function, source)
	}
	return nil
}
