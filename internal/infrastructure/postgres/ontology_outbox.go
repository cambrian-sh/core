package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// The ontology change outbox (ADR-0168 D1, ENG-2513; migration 0087).
//
// insertOntologyEvents is the ONE statement that writes the outbox. Each
// evidence-backed writer calls it inside the transaction of its own write —
// the typed-row transaction (RecordOntologyChanges, called by the premium
// projector), the knowledge item write (putItemTx), the approval resolution
// (ResolveApproval) and the action record store (Record, Advance) — so the
// event commits with the write or not at all. A writer emits only when its
// write changed something: a replay that inserted nothing writes no event,
// and the deterministic event key absorbs a retried write.

// insertOntologyEvents validates evs and inserts them in one statement in
// tx, skipping a key already pending.
func insertOntologyEvents(ctx context.Context, tx pgx.Tx, evs []domain.OntologyChangeEvent) error {
	if len(evs) == 0 {
		return nil
	}
	n := len(evs)
	keys, nss, objs, kinds, props, srcs, origins := make([]string, n), make([]string, n), make([]string, n),
		make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	evTimes, learned := make([]time.Time, n), make([]time.Time, n)
	decls := make([]int64, n)
	for i, e := range evs {
		if err := e.Validate(); err != nil {
			return err
		}
		if e.LearnedAt.IsZero() {
			e.LearnedAt = time.Now().UTC()
		}
		keys[i], nss[i], objs[i], kinds[i] = e.Key, orDefaultNamespace(e.NamespaceID), e.ObjectID, e.Kind
		props[i] = encodeTextArray(domain.SortedProperties(e.ChangedProperties))
		srcs[i], origins[i] = e.LogicalSource, string(e.Origin)
		evTimes[i], learned[i], decls[i] = e.EventTime.UTC(), e.LearnedAt.UTC(), e.DeclVersion
	}
	// changed_properties travel as one text[] literal per row (unnest cannot
	// take a ragged text[][]).
	if _, err := tx.Exec(ctx, `
		INSERT INTO ontology_change_outbox (event_key, namespace_id, object_id, kind, changed_properties,
			logical_source, origin, event_time, learned_at, decl_version)
		SELECT k, ns, o, kd, p::text[], s, og, et, la, dv
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[],
			$8::timestamptz[], $9::timestamptz[], $10::bigint[]) WITH ORDINALITY
			AS u(k, ns, o, kd, p, s, og, et, la, dv, ord)
		ORDER BY ord
		ON CONFLICT (event_key) DO NOTHING`,
		keys, nss, objs, kinds, props, srcs, origins, evTimes, learned, decls); err != nil {
		return fmt.Errorf("ontology change outbox: insert %d events: %w", n, err)
	}
	return nil
}

// encodeTextArray renders xs as a Postgres text[] literal.
func encodeTextArray(xs []string) string {
	out := make([]byte, 0, 2+len(xs)*8)
	out = append(out, '{')
	for i, x := range xs {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, '"')
		for j := 0; j < len(x); j++ {
			if x[j] == '"' || x[j] == '\\' {
				out = append(out, '\\')
			}
			out = append(out, x[j])
		}
		out = append(out, '"')
	}
	return string(append(out, '}'))
}

// PgOntologyOutbox is the outbox's read side for the relay.
type PgOntologyOutbox struct {
	pool *pgxpool.Pool
}

// NewPgOntologyOutbox wraps pool.
func NewPgOntologyOutbox(pool *pgxpool.Pool) *PgOntologyOutbox {
	return &PgOntologyOutbox{pool: pool}
}

var _ domain.OntologyChangeOutbox = (*PgOntologyOutbox)(nil)

// DeliverPending implements domain.OntologyChangeOutbox. The batch is locked
// FOR UPDATE SKIP LOCKED in one transaction, so two relays (two kernels on
// one database) never deliver the same row twice at once; a delivered row is
// deleted in that transaction, and a crash after delivery and before the
// commit redelivers it — at-least-once, which the engine's idempotency key
// (stream, payload, learned time) turns into one run.
func (o *PgOntologyOutbox) DeliverPending(ctx context.Context, limit int, deliver func(domain.OntologyChangeItem) error) (int, error) {
	if limit <= 0 {
		limit = 100
	}
	delivered := 0
	var stop error
	err := pgx.BeginFunc(ctx, o.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, event_key, namespace_id, object_id, kind, changed_properties,
				logical_source, origin, event_time, learned_at, decl_version
			FROM ontology_change_outbox ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return fmt.Errorf("ontology change outbox: read pending: %w", err)
		}
		items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.OntologyChangeItem, error) {
			var it domain.OntologyChangeItem
			var origin string
			e := &it.Event
			err := r.Scan(&it.ID, &e.Key, &e.NamespaceID, &e.ObjectID, &e.Kind, &e.ChangedProperties,
				&e.LogicalSource, &origin, &e.EventTime, &e.LearnedAt, &e.DeclVersion)
			e.Origin = domain.OntologyOrigin(origin)
			return it, err
		})
		if err != nil {
			return fmt.Errorf("ontology change outbox: scan pending: %w", err)
		}
		var done []int64
		for _, it := range items {
			if err := deliver(it); err != nil {
				stop = err
				break
			}
			done = append(done, it.ID)
		}
		if len(done) > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM ontology_change_outbox WHERE id = ANY($1::bigint[])`, done); err != nil {
				return fmt.Errorf("ontology change outbox: remove delivered: %w", err)
			}
		}
		delivered = len(done)
		return nil
	})
	if err != nil {
		return 0, err
	}
	if stop != nil {
		return delivered, fmt.Errorf("ontology change outbox: delivery stopped after %d: %w", delivered, stop)
	}
	return delivered, nil
}

// errNoKindStem marks an object id that names no kind: not an ontology object.
var errNoKindStem = errors.New("object id has no kind stem")

// ontologyKindOf is the object kind of entity in ns: the declared kind of
// its id's stem, else the stem itself.
func ontologyKindOf(kinds domain.KindSource, ns, entity string) (string, error) {
	if kinds != nil {
		if spec, ok := kinds.KindsFor(ns).ObjectKind(entity); ok {
			return spec.Kind, nil
		}
	}
	stem, ok := domain.EntityKindFromID(entity)
	if !ok {
		return "", errNoKindStem
	}
	return stem, nil
}

// declVersionOf is the declarations version of ns (0 = none declared).
func declVersionOf(kinds domain.KindSource, ns string) int64 {
	if kinds == nil {
		return 0
	}
	return kinds.KindsFor(ns).Version()
}

// RecordOntologyChanges implements domain.OntologyChangeRecorder on the
// typed-row transaction: the projector names the objects its rows changed,
// and the kernel fills in what it knows better — the object kind from the
// declarations, the logical source and learned time from the evidence row,
// the declarations version.
func (t *pgTypedRowTx) RecordOntologyChanges(ctx context.Context, changes []domain.ObjectChange) error {
	if t.emitted == nil {
		t.emitted = emittedSet{}
	}
	return recordObjectChangesTx(ctx, t.tx, t.s.kinds, ontologyKeyTypedRow, changes, t.emitted)
}

// emittedSet maps "<namespace>|<object>" to the key of the event a typed-row
// transaction already wrote for that object: a later emitter in the same
// transaction (a retirement or reinstatement of the delivery's other rows)
// adds its properties to that event instead of writing a second one — one
// event per changed object per write (ADR-0168 D1).
type emittedSet map[string]string

// Key families of the object-change events (the first part of the event key).
const (
	ontologyKeyTypedRow  = "typed_row"
	ontologyKeyRetire    = "retire"
	ontologyKeyReinstate = "reinstate"
	ontologyKeyRederive  = "knowledge_rederive"
	ontologyKeyErase     = "erase"
)

// recordObjectChangesTx is the one function every writer that names the
// objects it changed goes through (ADR-0168 D1): the projector's typed-row
// transaction, a standalone typed-row write, a retirement or reinstatement,
// a knowledge re-derivation and an erasure. It fills what the writer cannot
// know — the object kind from the declarations, the logical source and
// learned time from the evidence row, the declarations version — and writes
// the events with insertOntologyEvents in tx. keyKind keeps the families'
// keys apart.
//
// seen (nil outside a typed-row transaction) holds the objects this
// transaction already has an event for; their new properties are merged into
// that event, and every object written is added.
func recordObjectChangesTx(ctx context.Context, tx pgx.Tx, kinds domain.KindSource, keyKind string, changes []domain.ObjectChange, seen emittedSet) error {
	if len(changes) == 0 {
		return nil
	}
	type evInfo struct {
		source  string
		learned time.Time
	}
	need := map[domain.EvidenceID]bool{}
	for _, c := range changes {
		if c.EvidenceID != "" && (c.LogicalSource == "" || c.LearnedAt.IsZero()) {
			need[c.EvidenceID] = true
		}
	}
	info := map[domain.EvidenceID]evInfo{}
	if len(need) > 0 {
		keys := make([]string, 0, len(need))
		for id := range need {
			k, err := domain.EvidenceStorageKey(id)
			if err != nil {
				return fmt.Errorf("ontology change: %w", err)
			}
			keys = append(keys, k)
		}
		rows, err := tx.Query(ctx, `SELECT 'ev_' || id::text, source_id, ingested_at FROM evidence WHERE id = ANY($1::uuid[])`, keys)
		if err != nil {
			return fmt.Errorf("ontology change: read evidence: %w", err)
		}
		for rows.Next() {
			var id string
			var in evInfo
			if err := rows.Scan(&id, &in.source, &in.learned); err != nil {
				rows.Close()
				return fmt.Errorf("ontology change: read evidence: %w", err)
			}
			info[domain.EvidenceID(id)] = in
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("ontology change: read evidence: %w", err)
		}
	}
	evs := make([]domain.OntologyChangeEvent, 0, len(changes))
	for _, c := range changes {
		ns := orDefaultNamespace(c.NamespaceID)
		if key, ok := seen[ns+"|"+c.ObjectID]; ok {
			if _, err := tx.Exec(ctx, `UPDATE ontology_change_outbox SET changed_properties =
					ARRAY(SELECT DISTINCT p FROM unnest(changed_properties || $2::text[]) AS p ORDER BY p)
				WHERE event_key = $1`, key, domain.SortedProperties(c.Properties)); err != nil {
				return fmt.Errorf("ontology change: merge into %s: %w", key, err)
			}
			continue
		}
		kind := c.Kind
		if kind == "" {
			k, err := ontologyKindOf(kinds, ns, c.ObjectID)
			if errors.Is(err, errNoKindStem) {
				continue // not an ontology object: no event
			}
			kind = k
		}
		in := info[c.EvidenceID]
		src, learned := c.LogicalSource, c.LearnedAt
		if src == "" {
			src = in.source
		}
		if src == "" {
			continue // no evidence behind it: not an evidence-backed write (ADR-0168 D1)
		}
		if learned.IsZero() {
			learned = in.learned
		}
		decl := c.DeclVersion
		if decl == 0 {
			decl = declVersionOf(kinds, ns)
		}
		evs = append(evs, domain.OntologyChangeEvent{
			Key:               domain.OntologyEventKey(keyKind, ns, c.WriteKey, c.ObjectID),
			NamespaceID:       ns,
			ObjectID:          c.ObjectID,
			Kind:              kind,
			ChangedProperties: domain.SortedProperties(c.Properties),
			LogicalSource:     src,
			Origin:            c.Origin,
			EventTime:         c.EventTime,
			LearnedAt:         learned,
			DeclVersion:       decl,
		})
	}
	if err := insertOntologyEvents(ctx, tx, evs); err != nil {
		return err
	}
	if seen != nil {
		for _, e := range evs {
			seen[e.NamespaceID+"|"+e.ObjectID] = e.Key
		}
	}
	return nil
}
