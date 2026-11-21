package postgres

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// The writes that change objects outside the projector's typed-row
// transaction (ADR-0168 D1, ENG-2607). Each emits through
// recordObjectChangesTx, in the transaction of its own write, so every
// object-changing write reaches the one outbox the same way:
//
//   - a standalone typed-row write (PgEventStore.RecordObservation /
//     RecordEvent in their own transaction: the legacy substrate transformer,
//     chat capture) — one event per object a fresh row changed;
//   - a retirement or reinstatement (RetireRows / ReinstateRows, standalone or
//     in a typed-row transaction: superseded revisions, repair-only
//     retirements, deletion reconciliation and restores) — one event per
//     object whose rows the statement actually retired or reinstated;
//   - a knowledge re-derivation outside an item write (an assessment, a fact
//     reclassification, a predicate re-derivation) and a knowledge erasure;
//   - an erasure of typed rows (ADR-0137 evidence cascade).
//
// The writer that knows how the change came to happen sets the origin with
// domain.WithOntologyOrigin; each emitter has a default for a caller that
// does not (a retirement superseding a revision is a repair, everything else
// live).

// standaloneRowChanges are the object changes of one freshly written typed
// row: the observation's entity and predicate, or every role entity of the
// event as "event:<type>". The write key is the row's identity (its source
// ref), so a retried write maps onto the same events.
func standaloneRowChanges(ctx context.Context, ns string, ob *domain.Observation, ev *domain.Event) []domain.ObjectChange {
	origin := domain.OntologyOriginFrom(ctx, domain.OntologyOriginLive)
	switch {
	case ob != nil && ob.EvidenceID != "":
		key := ob.SourceRef
		if key == "" {
			key = ob.EntityID + "|" + ob.Predicate + "|" + ob.OccurredAt.UTC().Format(time.RFC3339Nano)
		}
		return []domain.ObjectChange{{NamespaceID: ns, ObjectID: ob.EntityID, Properties: []string{ob.Predicate},
			EvidenceID: ob.EvidenceID, WriteKey: key, Origin: origin, EventTime: ob.OccurredAt}}
	case ev != nil && ev.EvidenceID != "":
		key := ev.SourceRef
		if key == "" {
			key = string(ev.ID)
		}
		var out []domain.ObjectChange
		seen := map[string]bool{}
		for _, r := range ev.Roles {
			if seen[r.EntityID] {
				continue
			}
			seen[r.EntityID] = true
			out = append(out, domain.ObjectChange{NamespaceID: ns, ObjectID: r.EntityID, Properties: []string{"event:" + ev.Type},
				EvidenceID: ev.EvidenceID, WriteKey: key, Origin: origin, EventTime: ev.OccurredAt})
		}
		return out
	}
	return nil
}

// retirementChange is one changed identity a retirement statement returned.
type retirementChange struct {
	base string
	rev  int32
	key  []byte
	txt  string
	at   time.Time
}

// emitRetirementChanges writes the events of a retirement or reinstatement:
// per object whose rows the statement changed, the properties of those rows
// (observation predicates, "event:<type>" for event roles), dated at the
// statement's time. The logical source is the retired rows' evidence source.
func (s *PgEventStore) emitRetirementChanges(ctx context.Context, tx pgx.Tx, ns, op, reason, retiredBy string, changed []retirementChange, seen emittedSet) error {
	if len(changed) == 0 {
		return nil
	}
	var k identityKeys
	at := changed[0].at
	refs := make([]string, 0, len(changed))
	for _, c := range changed {
		k.bases, k.revs, k.keys, k.texts = append(k.bases, c.base), append(k.revs, c.rev), append(k.keys, c.key), append(k.texts, c.txt)
		refs = append(refs, retirementIdentity(c.base, c.rev, c.key, c.txt))
		if c.at.After(at) {
			at = c.at
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT o.entity_id, o.predicate, 'ev_' || o.evidence_id::text
		FROM unnest($2::text[], $3::int[], $4::bytea[], $5::text[]) AS i(base, rev, key, txt)
		JOIN observations o ON o.namespace_id = $1 AND `+identityMatchesKeys("o", "i")+`
		UNION ALL
		SELECT r.entity_id, 'event:' || e.event_type, 'ev_' || e.evidence_id::text
		FROM unnest($2::text[], $3::int[], $4::bytea[], $5::text[]) AS i(base, rev, key, txt)
		JOIN events e ON e.namespace_id = $1 AND `+identityMatchesKeys("e", "i")+`
		JOIN event_roles r ON r.event_id = e.id`,
		ns, k.bases, k.revs, k.keys, k.texts)
	if err != nil {
		return fmt.Errorf("ontology change: rows of a %s: %w", op, err)
	}
	type objAcc struct {
		props    []string
		evidence domain.EvidenceID
	}
	by := map[string]*objAcc{}
	var order []string
	for rows.Next() {
		var entity, prop string
		var ev *string
		if err := rows.Scan(&entity, &prop, &ev); err != nil {
			rows.Close()
			return fmt.Errorf("ontology change: rows of a %s: %w", op, err)
		}
		a, ok := by[entity]
		if !ok {
			a = &objAcc{}
			by[entity] = a
			order = append(order, entity)
		}
		a.props = append(a.props, prop)
		if a.evidence == "" && ev != nil {
			a.evidence = domain.EvidenceID(*ev)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("ontology change: rows of a %s: %w", op, err)
	}
	sort.Strings(order)
	sort.Strings(refs)
	def := domain.OntologyOriginLive
	if op == ontologyKeyRetire && reason == domain.RetireSuperseded {
		def = domain.OntologyOriginRepair
	}
	origin := domain.OntologyOriginFrom(ctx, def)
	// The write key is the statement's content (what it did to which rows and
	// why), never its clock (AGENTS.md §2.6).
	writeKey := domain.OntologyEventKey(append([]string{reason, retiredBy}, refs...)...)
	changes := make([]domain.ObjectChange, 0, len(order))
	for _, e := range order {
		a := by[e]
		changes = append(changes, domain.ObjectChange{NamespaceID: ns, ObjectID: e, Properties: a.props, EvidenceID: a.evidence,
			WriteKey: writeKey, Origin: origin, EventTime: at, LearnedAt: at})
	}
	return recordObjectChangesTx(ctx, tx, s.kinds, op, changes, seen)
}

// knowledgeChange is one (entity) whose knowledge resolution a write
// re-derived, with the properties of the items involved.
type knowledgeChange struct {
	entity string
	props  []string
}

// emitKnowledgeRederived writes the events of a knowledge write that
// re-derived resolutions without storing a new item (an assessment, a
// reclassification, a predicate re-derivation, an erasure): one per entity,
// logical source "knowledge", dated now. writeKey is the writer's natural key
// for the write.
func emitKnowledgeRederived(ctx context.Context, tx pgx.Tx, kinds domain.KindSource, ns, keyKind, writeKey string, changes []knowledgeChange) error {
	if len(changes) == 0 {
		return nil
	}
	now := time.Now().UTC()
	origin := domain.OntologyOriginFrom(ctx, domain.OntologyOriginLive)
	out := make([]domain.ObjectChange, 0, len(changes))
	for _, c := range changes {
		out = append(out, domain.ObjectChange{NamespaceID: ns, ObjectID: c.entity, Properties: c.props, WriteKey: writeKey,
			LogicalSource: domain.OntologySourceKnowledge, Origin: origin, EventTime: now, LearnedAt: now})
	}
	return recordObjectChangesTx(ctx, tx, kinds, keyKind, out, nil)
}

// kindPredicates are the declared predicate names of kind in ns, sorted (the
// properties a re-derived resolution covers when the writer cannot say which
// changed).
func kindPredicates(kinds domain.KindSource, ns, kind string) []string {
	if kinds == nil {
		return nil
	}
	spec, ok := kinds.KindsFor(ns).Spec(kind)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(spec.Predicates))
	for p := range spec.Predicates {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// joinKey renders a write key from parts in a fixed order.
func joinKey(parts ...string) string { return strings.Join(parts, "\x1f") }

// resolutionState renders a key's current resolution rows (every policy) as
// one comparable string; "" when none is current.
func resolutionState(ctx context.Context, tx pgx.Tx, ns, kind, entity, actor string) (string, error) {
	var st string
	err := tx.QueryRow(ctx, `SELECT COALESCE(string_agg(policy || '=' || COALESCE(item_id, '-') || '/' || reason_code || '/' ||
			COALESCE(valid_to::text, ''), ';' ORDER BY policy), '')
		FROM resolutions WHERE namespace_id=$1 AND kind=$2 AND entity_id=$3 AND actor=$4 AND system_to IS NULL`,
		ns, kind, entity, actor).Scan(&st)
	if err != nil {
		return "", fmt.Errorf("ontology change: read resolution: %w", err)
	}
	return st, nil
}

// rederiveEmitting is rederive for the knowledge writes that store no new
// item (an assessment, a fact reclassification, a predicate re-derivation,
// an erasure; a stored item emits its own event, emitKnowledgeChange): when
// the key's current resolution changed, the entity's ontology change event is
// written in the same transaction (ADR-0168 D1). props nil = the kind's
// declared predicates. emit false re-derives silently (an erased subject:
// naming it in a signal would outlive its erasure). before is the key's
// resolution state read before the write touched it; nil reads it here (an
// erasure deletes the resolution rows first, so it reads before that).
func (s *PgKnowledgeStore) rederiveEmitting(ctx context.Context, tx pgx.Tx, ns, kind, entity, actor, keyKind string, props []string, emit bool, before *string) error {
	ns = orDefaultNamespace(ns)
	if before == nil {
		st, err := resolutionState(ctx, tx, ns, kind, entity, actor)
		if err != nil {
			return err
		}
		before = &st
	}
	if err := s.rederive(ctx, tx, ns, kind, entity, actor); err != nil {
		return err
	}
	if !emit {
		return nil
	}
	after, err := resolutionState(ctx, tx, ns, kind, entity, actor)
	if err != nil || after == *before {
		return err
	}
	if props == nil {
		props = kindPredicates(s.kinds, ns, kind)
	}
	// The write key is the new state of the key, never a clock.
	return emitKnowledgeRederived(ctx, tx, s.kinds, ns, keyKind, joinKey(kind, entity, actor, after),
		[]knowledgeChange{{entity: entity, props: props}})
}
