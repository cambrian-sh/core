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
func (t *pgTypedRowTx) MergeTypedRows(ctx context.Context, rows []domain.TypedRow) ([]bool, error) {
	m, err := t.MergeChunk(ctx, rows, nil)
	if err != nil {
		return nil, err
	}
	return m.Inserted, nil
}

// MergeChunk writes a checked chunk and its mints in a savepoint of this
// transaction (ENG-2435).
func (t *pgTypedRowTx) MergeChunk(ctx context.Context, rows []domain.TypedRow, mints []domain.Entity) (out domain.ChunkMerge, err error) {
	err = t.savepoint(ctx, func(sp pgx.Tx) error {
		out, err = t.s.mergeTypedRowsTx(ctx, sp, rows, mints)
		return err
	})
	if err != nil {
		return domain.ChunkMerge{}, err
	}
	return out, nil
}

var errTypedRowShape = errors.New("typed row: exactly one of event and observation must be set")

// stagedObservationColumns / stagedEventColumns are the staging tables'
// columns, in COPY order. ord is the row's index in the chunk. The identity is
// staged as its parts (base_ref, source_revision_key, mapping_revision,
// source_revision; ADR-0147 D17), split once by identityArgsOf as the per-row
// path splits it.
var (
	stagedObservationColumns = []string{"ord", "namespace_id", "entity_id", "predicate", "value_type",
		"value_date", "value_number", "value_text", "value_entity_id", "location", "occurred_at", "confidence",
		"evidence_id", "base_ref", "source_revision_key", "time_basis", "decl_version", "classification", "mapping_revision",
		"source_revision", "unit", "source_recorded_at", "measurement", "value_decimal"}
	stagedEventColumns = []string{"ord", "id", "namespace_id", "event_type", "occurred_at", "evidence_id",
		"base_ref", "source_revision_key", "time_basis", "decl_version", "classification", "mapping_revision", "source_revision",
		"source_recorded_at"}
	stagedRoleColumns = []string{"event_id", "role", "entity_id"}
)

const createStaging = `
CREATE TEMP TABLE IF NOT EXISTS cambrian_bulk_observations (
	ord integer, namespace_id text, entity_id text, predicate text, value_type text,
	value_date timestamptz, value_number double precision, value_text text, value_entity_id text,
	location text, occurred_at timestamptz, confidence double precision, evidence_id text, -- the uuid text (ADR-0147 D17 step 3), cast on merge
	base_ref text, source_revision_key bytea, time_basis text, decl_version bigint, classification text[],
	mapping_revision integer, source_revision text, unit text, source_recorded_at timestamptz,
	measurement jsonb, value_decimal text
) ON COMMIT DROP;
CREATE TEMP TABLE IF NOT EXISTS cambrian_bulk_events (
	ord integer, id text, namespace_id text, event_type text, occurred_at timestamptz, evidence_id text,
	base_ref text, source_revision_key bytea, time_basis text, decl_version bigint, classification text[],
	mapping_revision integer, source_revision text, source_recorded_at timestamptz
) ON COMMIT DROP;
CREATE TEMP TABLE IF NOT EXISTS cambrian_bulk_event_roles (event_id text, role text, entity_id text) ON COMMIT DROP;
TRUNCATE cambrian_bulk_observations, cambrian_bulk_events, cambrian_bulk_event_roles;`

// obsKey identifies an observation's value identity (the unique index).
type obsKey struct {
	ns, ref string
	at      time.Time
}

func (s *PgEventStore) mergeTypedRowsTx(ctx context.Context, tx pgx.Tx, rows []domain.TypedRow, mints []domain.Entity) (domain.ChunkMerge, error) {
	inserted := make([]bool, len(rows))
	out := domain.ChunkMerge{Inserted: inserted, Skipped: make([]bool, len(rows)), Minted: make([]bool, len(mints)), MintErrs: make([]error, len(mints))}
	if len(rows) == 0 && len(mints) == 0 {
		return out, nil
	}
	var obsRows, evRows, roleRows [][]any
	entities := map[string][]string{} // namespace → entity ids, for the locks
	eventOrd := map[string]int{}      // staged event id → row index
	obsOrd := map[obsKey]int{}        // first row index per value identity
	var blankRefObs []int             // observations without a source_ref: never conflict
	var staged []stagedObs            // every observation, for the clear admission
	obsAt := map[int]int{}            // row index → its obsRows position
	for i, r := range rows {
		switch {
		case (r.Event == nil) == (r.Observation == nil):
			return domain.ChunkMerge{}, fmt.Errorf("typed row %d: %w", i, errTypedRowShape)
		case r.Event != nil:
			ev := *r.Event
			pe, err := s.checkEvent(ev)
			if err != nil {
				return domain.ChunkMerge{}, fmt.Errorf("typed row %d was not checked: %w", i, err)
			}
			id := string(ev.ID)
			if id == "" {
				id = "evt_" + uuid.NewString()
			}
			eventOrd[id] = i
			ident := identityArgsOf(ev.SourceRef)
			evKey, err := optionalEvidenceKey(ev.EvidenceID)
			if err != nil {
				return domain.ChunkMerge{}, fmt.Errorf("typed row %d: %w", i, err)
			}
			evRows = append(evRows, []any{i, id, pe.ns, ev.Type, ev.OccurredAt.UTC(), evKey,
				ident.base, ident.key, ev.TimeBasis, declVersionOrNil(pe.declVersion), rowClassificationArg(pe.rowTags),
				ident.rev, ident.text, timeOrNil(ev.SourceRecordedAt)})
			for _, role := range ev.Roles {
				roleRows = append(roleRows, []any{id, role.Role, role.EntityID})
			}
		default:
			ob := *r.Observation
			po, err := s.checkObservation(ctx, tx, ob)
			if err != nil {
				return domain.ChunkMerge{}, fmt.Errorf("typed row %d was not checked: %w", i, err)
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
			ident := identityArgsOf(ob.SourceRef)
			evKey, err := optionalEvidenceKey(ob.EvidenceID)
			if err != nil {
				return domain.ChunkMerge{}, fmt.Errorf("typed row %d: %w", i, err)
			}
			staged = append(staged, stagedObs{row: i, ns: po.ns, entity: ob.EntityID, predicate: ob.Predicate,
				evidence: string(ob.EvidenceID), occurredAt: ob.OccurredAt, sourceRef: ob.SourceRef,
				clear: ob.Value.Type == domain.ValueTypeCleared})
			obsAt[i] = len(obsRows)
			obsRows = append(obsRows, []any{i, po.ns, ob.EntityID, ob.Predicate, ob.Value.Type,
				po.date, po.num, po.text, po.ent, ob.Location, ob.OccurredAt.UTC(), conf, evKey,
				ident.base, ident.key, ob.TimeBasis, declVersionOrNil(po.declVersion), rowClassificationArg(po.rowTags),
				ident.rev, ident.text, ob.Unit, timeOrNil(ob.SourceRecordedAt), po.measurement, po.dec})
		}
	}

	// The chunk's mints, before any object lock (ENG-2435): EnsureEntity
	// inserts the handle and only then locks its object, so a chunk that took
	// an object lock first and then waited on a live mint's uncommitted row
	// would deadlock with it. Inserted in sorted order, so two chunks minting
	// the same handles wait on each other in one order.
	created, err := insertMintsTx(ctx, tx, mints, out)
	if err != nil {
		return domain.ChunkMerge{}, err
	}
	for ns, ids := range created {
		entities[ns] = append(entities[ns], ids...)
	}

	// Locks first, in sorted order, before any history row is written — the
	// per-row path takes the same locks inside its insert (LockedInsertCTE).
	// The newly minted handles are in the same pass: a mint recomputes its
	// object row (EnsureEntity's ApplyStateTx), which needs its lock.
	namespaces := make([]string, 0, len(entities))
	for ns := range entities {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	for _, ns := range namespaces {
		if err := objects.LockEntitiesTx(ctx, tx, ns, entities[ns]); err != nil {
			return domain.ChunkMerge{}, err
		}
	}

	// Typed absences (ADR-0161 D5): which clears land, decided under the
	// locks exactly as row by row; the others are not staged at all.
	skipped, err := admitClears(ctx, tx, staged)
	if err != nil {
		return domain.ChunkMerge{}, err
	}
	if len(skipped) > 0 {
		kept := obsRows[:0:0]
		var keptBlank []int
		for _, i := range blankRefObs {
			if !skipped[i] {
				keptBlank = append(keptBlank, i)
			}
		}
		blankRefObs = keptBlank
		for _, o := range staged {
			if skipped[o.row] {
				out.Skipped[o.row] = true
				delete(obsOrd, obsKey{o.ns, o.sourceRef, o.occurredAt.UTC()})
				continue
			}
			kept = append(kept, obsRows[obsAt[o.row]])
		}
		obsRows = kept
	}

	if _, err := tx.Exec(ctx, createStaging); err != nil {
		return domain.ChunkMerge{}, fmt.Errorf("bulk merge: staging tables: %w", err)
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
		return domain.ChunkMerge{}, err
	}
	if err := copyRows("cambrian_bulk_event_roles", stagedRoleColumns, roleRows); err != nil {
		return domain.ChunkMerge{}, err
	}
	if err := copyRows("cambrian_bulk_observations", stagedObservationColumns, obsRows); err != nil {
		return domain.ChunkMerge{}, err
	}

	if len(evRows) > 0 {
		var newIDs []string
		evRowsOut, err := tx.Query(ctx, `
			INSERT INTO events (id, namespace_id, event_type, occurred_at, evidence_id, base_ref, source_revision_key, time_basis, decl_version, classification,
				mapping_revision, source_revision, source_recorded_at, learned_at, logical_source)
			SELECT b.id, b.namespace_id, b.event_type, b.occurred_at, b.evidence_id::uuid, b.base_ref, b.source_revision_key, b.time_basis, b.decl_version, b.classification,
				b.mapping_revision, b.source_revision, b.source_recorded_at, `+learnedAtExpr("b.evidence_id::uuid")+`, `+logicalSourceExpr("b.evidence_id::uuid")+`
			FROM cambrian_bulk_events b ORDER BY b.ord
			ON CONFLICT `+objects.IdentityConflictTarget(false)+` DO NOTHING
			RETURNING id`)
		if err != nil {
			return domain.ChunkMerge{}, fmt.Errorf("bulk merge: insert events: %w", err)
		}
		for evRowsOut.Next() {
			var id string
			if err := evRowsOut.Scan(&id); err != nil {
				evRowsOut.Close()
				return domain.ChunkMerge{}, err
			}
			newIDs = append(newIDs, id)
			inserted[eventOrd[id]] = true
		}
		evRowsOut.Close()
		if err := evRowsOut.Err(); err != nil {
			return domain.ChunkMerge{}, fmt.Errorf("bulk merge: insert events: %w", err)
		}
		if len(newIDs) > 0 && len(roleRows) > 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO event_roles (event_id, role, entity_id)
				SELECT r.event_id, r.role, r.entity_id FROM cambrian_bulk_event_roles r
				WHERE r.event_id = ANY($1::text[])`, newIDs); err != nil {
				return domain.ChunkMerge{}, fmt.Errorf("bulk merge: insert event roles: %w", err)
			}
		}
	}

	touched := map[string]map[string]bool{}
	if len(obsRows) > 0 {
		obsOut, err := tx.Query(ctx, `
			INSERT INTO observations (namespace_id, entity_id, predicate, value_type,
				value_date, value_number, value_text, value_entity_id,
				location, occurred_at, confidence, evidence_id, base_ref, source_revision_key, time_basis, decl_version, classification,
				mapping_revision, source_revision, unit, source_recorded_at, learned_at, measurement, value_decimal, logical_source)
			SELECT b.namespace_id, b.entity_id, b.predicate, b.value_type,
				b.value_date, b.value_number, b.value_text, b.value_entity_id,
				b.location, b.occurred_at, b.confidence, b.evidence_id::uuid, b.base_ref, b.source_revision_key, b.time_basis, b.decl_version, b.classification,
				b.mapping_revision, b.source_revision, b.unit, b.source_recorded_at, `+learnedAtExpr("b.evidence_id::uuid")+`, b.measurement,
				b.value_decimal::numeric, `+logicalSourceExpr("b.evidence_id::uuid")+`
			FROM cambrian_bulk_observations b ORDER BY b.ord
			ON CONFLICT `+objects.IdentityConflictTarget(true)+` DO NOTHING
			RETURNING namespace_id, entity_id, base_ref, mapping_revision, source_revision_key, source_revision, occurred_at`)
		if err != nil {
			return domain.ChunkMerge{}, fmt.Errorf("bulk merge: insert observations: %w", err)
		}
		for obsOut.Next() {
			var ns, entity, base string
			var rev *int32
			var key []byte
			var text *string
			var at time.Time
			if err := obsOut.Scan(&ns, &entity, &base, &rev, &key, &text, &at); err != nil {
				obsOut.Close()
				return domain.ChunkMerge{}, err
			}
			// The stored parts render back to exactly the ref that was staged.
			if ref := domain.TypedRowIdentityOf(base, rev, key, text).SourceRef(); ref != "" {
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
			return domain.ChunkMerge{}, fmt.Errorf("bulk merge: insert observations: %w", err)
		}
		for _, i := range blankRefObs { // no identity, so never a conflict
			inserted[i] = true
		}
	}

	for ns, ids := range created {
		if touched[ns] == nil {
			touched[ns] = map[string]bool{}
		}
		for _, e := range ids {
			touched[ns][e] = true
		}
	}

	// Each touched or minted entity's object row, once, from its whole
	// history — the same recompute the per-row path runs after every insert
	// and EnsureEntity after a mint, pipelined over the chunk's entities
	// (ApplyLockedStatesTx, ENG-2462: entity by entity, five or six round
	// trips each, it was most of a chunk's merge time).
	for _, ns := range namespaces {
		ids := make([]string, 0, len(touched[ns]))
		for e := range touched[ns] {
			ids = append(ids, e)
		}
		if err := objects.ApplyLockedStatesTx(ctx, tx, s.kinds, ns, ids); err != nil {
			return domain.ChunkMerge{}, err
		}
	}
	return out, nil
}

// insertMintsTx inserts a chunk's mints, each judged by prepareEntity (a
// refusal is recorded in out.MintErrs and skipped), deduplicated on (namespace,
// id) — the first mint of a handle wins, as the first EnsureEntity would —
// and inserted in sorted order. It returns the handles it created, per
// namespace, and marks the creating mint in out.Minted.
func insertMintsTx(ctx context.Context, tx pgx.Tx, mints []domain.Entity, out domain.ChunkMerge) (map[string][]string, error) {
	if len(mints) == 0 {
		return nil, nil
	}
	type key struct{ ns, id string }
	first := map[key]preparedEntity{}
	at := map[key][]int{}
	for i, e := range mints {
		m, err := prepareEntity(e)
		if err != nil {
			out.MintErrs[i] = err
			continue
		}
		k := key{m.ns, m.id}
		if _, ok := first[k]; !ok {
			first[k] = m
		}
		at[k] = append(at[k], i)
	}
	keys := make([]key, 0, len(first))
	for k := range first {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ns != keys[j].ns {
			return keys[i].ns < keys[j].ns
		}
		return keys[i].id < keys[j].id
	})
	b := &pgx.Batch{}
	for _, k := range keys {
		b.Queue(insertEntitySQL, first[k].args()...)
	}
	res := tx.SendBatch(ctx, b)
	created := map[string][]string{}
	for _, k := range keys {
		tag, err := res.Exec()
		if err != nil {
			_ = res.Close() // the statement's error is the one to report
			return nil, fmt.Errorf("bulk merge: mint %q: %w", k.id, err)
		}
		if tag.RowsAffected() == 1 {
			created[k.ns] = append(created[k.ns], k.id)
			out.Minted[at[k][0]] = true // the first mint created it; a repeat is a replay
		}
	}
	if err := res.Close(); err != nil {
		return nil, fmt.Errorf("bulk merge: mints: %w", err)
	}
	return created, nil
}

func hasKey(m map[obsKey]int, k obsKey) bool { _, ok := m[k]; return ok }
