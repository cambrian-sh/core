package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// The chunk merge of the bulk history path (ADR-0162 D1/D2).
//
// A history load maps a chunk of records in parallel and hands the rows here
// in one transaction: the entities' object locks are taken up front in sorted
// order, the rows are COPY'd into temporary staging tables, inserted with the
// same columns, expressions and value-identity keys as recordEventTx and
// recordObservationTx (a repeated chunk inserts nothing), and every touched
// entity's object row is recomputed once instead of once per observation.
//
// The staging tables are TEMPORARY, ON COMMIT DROP: session-local, never
// written to the write-ahead log, gone at commit or with the connection. A
// crash therefore discards them, which is what ADR-0162 D1 asks of staging —
// it is never the record; the preserved evidence is, and a re-run chunk is
// staged again from it.

// CheckTypedRows validates rows as their single-row inserts would.
func (t *pgTypedRowTx) CheckTypedRows(ctx context.Context, rows []domain.TypedRow) []error {
	out := make([]error, len(rows))
	for i, r := range rows {
		switch {
		case (r.Event == nil) == (r.Observation == nil):
			out[i] = errTypedRowShape
		case r.Event != nil:
			_, out[i] = t.s.checkEvent(*r.Event)
		default:
			_, out[i] = t.s.checkObservation(ctx, t.tx, *r.Observation)
		}
	}
	return out
}

// MergeTypedRows writes a checked chunk in a savepoint of this transaction.
func (t *pgTypedRowTx) MergeTypedRows(ctx context.Context, rows []domain.TypedRow) (inserted []bool, err error) {
	err = t.savepoint(ctx, func(sp pgx.Tx) error {
		inserted, err = t.s.mergeTypedRowsTx(ctx, sp, rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return inserted, nil
}

var errTypedRowShape = errors.New("typed row: exactly one of event and observation must be set")

// stagedObservationColumns / stagedEventColumns are the staging tables'
// columns, in COPY order. ord is the row's index in the chunk.
var (
	stagedObservationColumns = []string{"ord", "namespace_id", "entity_id", "predicate", "value_type",
		"value_date", "value_number", "value_text", "value_entity_id", "location", "occurred_at", "confidence",
		"evidence_id", "source_ref", "time_basis", "decl_version", "classification", "mapping_revision",
		"source_revision", "unit", "source_recorded_at", "measurement", "value_decimal"}
	stagedEventColumns = []string{"ord", "id", "namespace_id", "event_type", "occurred_at", "evidence_id",
		"source_ref", "time_basis", "decl_version", "classification", "mapping_revision", "source_revision",
		"source_recorded_at"}
	stagedRoleColumns = []string{"event_id", "role", "entity_id"}
)

const createStaging = `
CREATE TEMP TABLE IF NOT EXISTS cambrian_bulk_observations (
	ord integer, namespace_id text, entity_id text, predicate text, value_type text,
	value_date timestamptz, value_number double precision, value_text text, value_entity_id text,
	location text, occurred_at timestamptz, confidence double precision, evidence_id text,
	source_ref text, time_basis text, decl_version bigint, classification text[],
	mapping_revision integer, source_revision text, unit text, source_recorded_at timestamptz,
	measurement jsonb, value_decimal text
) ON COMMIT DROP;
CREATE TEMP TABLE IF NOT EXISTS cambrian_bulk_events (
	ord integer, id text, namespace_id text, event_type text, occurred_at timestamptz, evidence_id text,
	source_ref text, time_basis text, decl_version bigint, classification text[],
	mapping_revision integer, source_revision text, source_recorded_at timestamptz
) ON COMMIT DROP;
CREATE TEMP TABLE IF NOT EXISTS cambrian_bulk_event_roles (event_id text, role text, entity_id text) ON COMMIT DROP;
TRUNCATE cambrian_bulk_observations, cambrian_bulk_events, cambrian_bulk_event_roles;`

// obsKey identifies an observation's value identity (the unique index).
type obsKey struct {
	ns, ref string
	at      time.Time
}

func (s *PgEventStore) mergeTypedRowsTx(ctx context.Context, tx pgx.Tx, rows []domain.TypedRow) ([]bool, error) {
	inserted := make([]bool, len(rows))
	if len(rows) == 0 {
		return inserted, nil
	}
	var obsRows, evRows, roleRows [][]any
	entities := map[string][]string{} // namespace → entity ids, for the locks
	eventOrd := map[string]int{}      // staged event id → row index
	obsOrd := map[obsKey]int{}        // first row index per value identity
	var blankRefObs []int             // observations without a source_ref: never conflict
	for i, r := range rows {
		switch {
		case (r.Event == nil) == (r.Observation == nil):
			return nil, fmt.Errorf("typed row %d: %w", i, errTypedRowShape)
		case r.Event != nil:
			ev := *r.Event
			pe, err := s.checkEvent(ev)
			if err != nil {
				return nil, fmt.Errorf("typed row %d was not checked: %w", i, err)
			}
			id := string(ev.ID)
			if id == "" {
				id = "evt_" + uuid.NewString()
			}
			eventOrd[id] = i
			evRows = append(evRows, []any{i, id, pe.ns, ev.Type, ev.OccurredAt.UTC(), evidenceArg(ev.EvidenceID),
				ev.SourceRef, ev.TimeBasis, declVersionOrNil(pe.declVersion), rowClassificationArg(pe.rowTags),
				mappingRevisionArg(ev.MappingRevision), ev.SourceRevision, timeOrNil(ev.SourceRecordedAt)})
			for _, role := range ev.Roles {
				roleRows = append(roleRows, []any{id, role.Role, role.EntityID})
			}
		default:
			ob := *r.Observation
			po, err := s.checkObservation(ctx, tx, ob)
			if err != nil {
				return nil, fmt.Errorf("typed row %d was not checked: %w", i, err)
			}
			conf := ob.Confidence
			if conf == 0 {
				conf = 1.0
			}
			if ob.SourceRef == "" {
				blankRefObs = append(blankRefObs, i)
			} else if k := (obsKey{po.ns, ob.SourceRef, ob.OccurredAt.UTC()}); !hasKey(obsOrd, k) {
				obsOrd[k] = i // the first row of an identity wins, as row by row
			}
			entities[po.ns] = append(entities[po.ns], ob.EntityID)
			obsRows = append(obsRows, []any{i, po.ns, ob.EntityID, ob.Predicate, ob.Value.Type,
				po.date, po.num, po.text, po.ent, ob.Location, ob.OccurredAt.UTC(), conf, evidenceArg(ob.EvidenceID),
				ob.SourceRef, ob.TimeBasis, declVersionOrNil(po.declVersion), rowClassificationArg(po.rowTags),
				mappingRevisionArg(ob.MappingRevision), ob.SourceRevision, ob.Unit, timeOrNil(ob.SourceRecordedAt), po.measurement, po.dec})
		}
	}

	// Locks first, in sorted order, before any history row is written — the
	// per-row path takes the same locks inside its insert (LockedInsertCTE).
	namespaces := make([]string, 0, len(entities))
	for ns := range entities {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	for _, ns := range namespaces {
		if err := objects.LockEntitiesTx(ctx, tx, ns, entities[ns]); err != nil {
			return nil, err
		}
	}

	if _, err := tx.Exec(ctx, createStaging); err != nil {
		return nil, fmt.Errorf("bulk merge: staging tables: %w", err)
	}
	copyRows := func(table string, cols []string, data [][]any) error {
		if len(data) == 0 {
			return nil
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{table}, cols, pgx.CopyFromRows(data)); err != nil {
			return fmt.Errorf("bulk merge: copy into %s: %w", table, err)
		}
		return nil
	}
	if err := copyRows("cambrian_bulk_events", stagedEventColumns, evRows); err != nil {
		return nil, err
	}
	if err := copyRows("cambrian_bulk_event_roles", stagedRoleColumns, roleRows); err != nil {
		return nil, err
	}
	if err := copyRows("cambrian_bulk_observations", stagedObservationColumns, obsRows); err != nil {
		return nil, err
	}

	if len(evRows) > 0 {
		var newIDs []string
		evRowsOut, err := tx.Query(ctx, `
			INSERT INTO events (id, namespace_id, event_type, occurred_at, evidence_id, source_ref, time_basis, decl_version, classification,
				mapping_revision, source_revision, source_recorded_at, learned_at)
			SELECT b.id, b.namespace_id, b.event_type, b.occurred_at, b.evidence_id, b.source_ref, b.time_basis, b.decl_version, b.classification,
				b.mapping_revision, NULLIF(b.source_revision, ''), b.source_recorded_at, `+learnedAtExpr("b.evidence_id")+`
			FROM cambrian_bulk_events b ORDER BY b.ord
			ON CONFLICT (namespace_id, source_ref) WHERE source_ref <> '' DO NOTHING
			RETURNING id`)
		if err != nil {
			return nil, fmt.Errorf("bulk merge: insert events: %w", err)
		}
		for evRowsOut.Next() {
			var id string
			if err := evRowsOut.Scan(&id); err != nil {
				evRowsOut.Close()
				return nil, err
			}
			newIDs = append(newIDs, id)
			inserted[eventOrd[id]] = true
		}
		evRowsOut.Close()
		if err := evRowsOut.Err(); err != nil {
			return nil, fmt.Errorf("bulk merge: insert events: %w", err)
		}
		if len(newIDs) > 0 && len(roleRows) > 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO event_roles (event_id, role, entity_id)
				SELECT r.event_id, r.role, r.entity_id FROM cambrian_bulk_event_roles r
				WHERE r.event_id = ANY($1::text[])`, newIDs); err != nil {
				return nil, fmt.Errorf("bulk merge: insert event roles: %w", err)
			}
		}
	}

	touched := map[string]map[string]bool{}
	if len(obsRows) > 0 {
		obsOut, err := tx.Query(ctx, `
			INSERT INTO observations (namespace_id, entity_id, predicate, value_type,
				value_date, value_number, value_text, value_entity_id,
				location, occurred_at, confidence, evidence_id, source_ref, time_basis, decl_version, classification,
				mapping_revision, source_revision, unit, source_recorded_at, learned_at, measurement, value_decimal)
			SELECT b.namespace_id, b.entity_id, b.predicate, b.value_type,
				b.value_date, b.value_number, b.value_text, b.value_entity_id,
				b.location, b.occurred_at, b.confidence, b.evidence_id, b.source_ref, b.time_basis, b.decl_version, b.classification,
				b.mapping_revision, NULLIF(b.source_revision, ''), b.unit, b.source_recorded_at, `+learnedAtExpr("b.evidence_id")+`, b.measurement,
				b.value_decimal::numeric
			FROM cambrian_bulk_observations b ORDER BY b.ord
			ON CONFLICT (namespace_id, source_ref, occurred_at) WHERE source_ref <> '' DO NOTHING
			RETURNING namespace_id, entity_id, source_ref, occurred_at`)
		if err != nil {
			return nil, fmt.Errorf("bulk merge: insert observations: %w", err)
		}
		for obsOut.Next() {
			var ns, entity, ref string
			var at time.Time
			if err := obsOut.Scan(&ns, &entity, &ref, &at); err != nil {
				obsOut.Close()
				return nil, err
			}
			if ref != "" {
				if i, ok := obsOrd[obsKey{ns, ref, at.UTC()}]; ok {
					inserted[i] = true
				}
			}
			if touched[ns] == nil {
				touched[ns] = map[string]bool{}
			}
			touched[ns][entity] = true
		}
		obsOut.Close()
		if err := obsOut.Err(); err != nil {
			return nil, fmt.Errorf("bulk merge: insert observations: %w", err)
		}
		for _, i := range blankRefObs { // no identity, so never a conflict
			inserted[i] = true
		}
	}

	// Each touched entity's object row, once, from its whole history — the
	// same recompute the per-row path runs after every insert.
	for _, ns := range namespaces {
		ids := make([]string, 0, len(touched[ns]))
		for e := range touched[ns] {
			ids = append(ids, e)
		}
		sort.Strings(ids)
		for _, e := range ids {
			if err := objects.ApplyLockedStateTx(ctx, tx, s.kinds, ns, e); err != nil {
				return nil, err
			}
		}
	}
	return inserted, nil
}

func hasKey(m map[obsKey]int, k obsKey) bool { _, ok := m[k]; return ok }

// evidenceArg stores "no evidence row" as NULL, as the single-row inserts do.
func evidenceArg(id domain.EvidenceID) *string {
	if id == "" {
		return nil
	}
	e := string(id)
	return &e
}
