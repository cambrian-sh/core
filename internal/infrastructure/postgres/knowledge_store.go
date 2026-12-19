package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// PgKnowledgeStore is the Postgres adapter for domain.KnowledgeStore
// (ADR-0106). Tables come from migrations 0012 and 0022; no DDL here.
//
// ADR-0136 A1 widened it for INPUT-TAKING authorities (domain.InputResolutionAuthority,
// the memory_fact kind's valid_time_supersession): their derivation reads the key's full
// items WITH their values and stated valid_to, the stored assessments citing them, the
// other side of cross-key verdicts, and the predicate's cardinality profile
// (knowledge_assessment_store.go). Kinds under latest_assertion derive exactly as before.
type PgKnowledgeStore struct {
	pool *pgxpool.Pool
	// kinds yields the kind registry in force for a namespace (ADR-0110; live
	// since ADR-0149 D2). A constructor argument, not a setter: a store that can
	// gain a source mid-flight can disagree with itself between two writes. A
	// write takes ONE registry from it and validates against that.
	kinds domain.KindSource
}

// NewPgKnowledgeStore wraps an existing pool. kinds is the live ontology or a
// fixed *domain.KindRegistry; nil means no declared kinds (every policy
// resolves to latest_assertion).
func NewPgKnowledgeStore(pool *pgxpool.Pool, kinds domain.KindSource) *PgKnowledgeStore {
	if kinds == nil {
		kinds = (*domain.KindRegistry)(nil)
	}
	return &PgKnowledgeStore{pool: pool, kinds: kinds}
}

// registry returns the kind registry in force for ns. The fields resolution
// reads (policy, resolution scope, the authority set) can only change through a
// BREAKING declarations change, which is refused (ADR-0149 D2), so two reads of
// it inside one write agree even across a live swap.
func (s *PgKnowledgeStore) registry(ns string) *domain.KindRegistry {
	return s.kinds.KindsFor(orDefaultNamespace(ns))
}

var _ domain.KnowledgeStore = (*PgKnowledgeStore)(nil)

// pgxQuerier is what both a pool and a transaction offer for reads.
type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// resolutionLockKey is the advisory-lock key of one resolution key. Every writer that
// re-derives a key takes it first (PutItem, PutAssessment, RederivePredicate,
// EraseItems), so two writers of one key serialize.
func resolutionLockKey(ns, kind, entity, actor string) int64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%s|%s|%s|%s", ns, kind, entity, actor)
	return int64(h.Sum64()) //nolint:gosec // deliberate wraparound: the lock key only needs stability
}

// PutItem appends one item and re-derives the resolution for its key from the
// FULL item set via the kind's authority — never by comparing against "the prior
// row", which is the arrival-order bug the memo forbids (§13).
func (s *PgKnowledgeStore) PutItem(ctx context.Context, item domain.KnowledgeItem) (domain.KnowledgeItemID, bool, error) {
	reg, err := s.checkItem(item)
	if err != nil {
		return "", false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after a successful commit
	gotID, inserted, err := s.putItemTx(ctx, tx, reg, item)
	if err != nil {
		return "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return gotID, inserted, nil
}

// checkItem refuses an item no write path may store and returns the registry
// it was validated against.
func (s *PgKnowledgeStore) checkItem(item domain.KnowledgeItem) (*domain.KindRegistry, error) {
	if item.Kind == "" || item.EntityID == "" {
		return nil, fmt.Errorf("knowledge put: kind and entity_id are required")
	}
	if item.AssertedAt.IsZero() {
		// The resolver orders by AssertedAt; a zero value would silently lose
		// to everything and make the "latest" word un-assertable.
		return nil, fmt.Errorf("knowledge put: asserted_at is required")
	}
	// ADR-0110 D2: a DECLARED kind's values must fit its declaration; the
	// refusal names the constraint and carries domain.ErrKindRefused so async
	// callers can tell permanent from transient.
	reg := s.registry(item.NamespaceID)
	if err := reg.ValidateItem(item); err != nil {
		return nil, err
	}
	if reg.EntityScoped(item.Kind) && item.AssertedBy == domain.ResolutionActorAll {
		// "*" is the entity row's actor column; an actor of that name would be
		// indistinguishable from the cross-actor belief.
		return nil, fmt.Errorf("knowledge put: kind %q: actor %q is reserved for the entity-scoped resolution: %w",
			item.Kind, domain.ResolutionActorAll, domain.ErrKindRefused)
	}
	return reg, nil
}

// putItemTx is PutItem's write on tx: the erasure fence, the resolution lock,
// the lifecycle check, the insert and the re-derivation. reg already
// validated item. The caller commits (PutItem one item, PutItems a batch).
func (s *PgKnowledgeStore) putItemTx(ctx context.Context, tx pgx.Tx, reg *domain.KindRegistry, item domain.KnowledgeItem) (domain.KnowledgeItemID, bool, error) {
	entityScoped := reg.EntityScoped(item.Kind)
	ns := orDefaultNamespace(item.NamespaceID)
	id := item.ID
	if id == "" {
		id = domain.KnowledgeItemID("ki_" + uuid.NewString())
	}
	var err error

	// ADR-0137 D5: an item derived from a document (a memory_fact names its source
	// document) is written under that document's no-resurrection fence, taken BEFORE the
	// resolution lock — the erase transaction takes the document lock first and the
	// resolution locks inside EraseItemsTx, so the order is the same and cannot deadlock.
	// A fact job that predates an erase of its document therefore writes nothing.
	if doc := itemSourceDocument(item); doc != "" {
		if err := erasureFenceTx(ctx, tx, doc, ""); err != nil {
			return "", false, err
		}
	}

	// One writer at a time per resolution key: the recompute below reads the
	// full item set and swaps the current version, so two concurrent writers
	// must serialize or the second could close a version it never read. An
	// advisory xact lock keyed on the resolution key is simpler and less
	// deadlock-prone than juggling row locks across two tables.
	//
	// An ENTITY-scoped kind locks the entity key instead: its cross-actor row
	// reads every actor's items, so every writer of the entity must serialize, and
	// the per-actor rows it also maintains are derived under the same lock.
	lockActor := item.AssertedBy
	if entityScoped {
		lockActor = domain.ResolutionActorAll
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, resolutionLockKey(ns, item.Kind, item.EntityID, lockActor)); err != nil {
		return "", false, err
	}

	// Lifecycle rules (KindSpec.Lifecycle) are checked against the key's CURRENT
	// resolution, read inside the lock so no concurrent writer can move the state
	// between the check and the write. Read before the insert, checked only for a
	// NEW item: a replay changes nothing, whatever the state has become since.
	var current *domain.KnowledgeItem
	if reg.HasLifecycle(item.Kind) {
		policy, _, perr := policyFor(reg, item.Kind)
		if perr != nil {
			return "", false, perr
		}
		current, err = currentResolvedItem(ctx, tx, ns, item.Kind, item.EntityID, lockActor, policy)
		if err != nil {
			return "", false, fmt.Errorf("knowledge put: read current state: %w", err)
		}
	}

	gotID, inserted, err := insertItemTx(ctx, tx, ns, id, item, reg.Version())
	if err != nil {
		return "", false, err
	}
	if !inserted {
		// Replay: the assertion is already recorded. Nothing changed, so the
		// resolution cannot have changed either — return the existing identity.
		return domain.KnowledgeItemID(gotID), false, nil
	}
	if err := reg.ValidateTransition(item.Kind, current, item); err != nil {
		return "", false, err // the deferred rollback discards the insert
	}
	if err := s.rederive(ctx, tx, ns, item.Kind, item.EntityID, item.AssertedBy); err != nil {
		return "", false, err
	}
	if entityScoped {
		if err := s.rederive(ctx, tx, ns, item.Kind, item.EntityID, domain.ResolutionActorAll); err != nil {
			return "", false, err
		}
	}
	if err := s.emitKnowledgeChange(ctx, tx, reg, ns, gotID, item); err != nil {
		return "", false, err
	}
	return domain.KnowledgeItemID(gotID), true, nil
}

// emitKnowledgeChange writes the ontology change event of a newly stored
// knowledge item, in its transaction (ADR-0168 D1). A proposal candidate is
// not knowledge yet (its commit is the change) and an entity id with no kind
// stem is no ontology object: neither emits.
func (s *PgKnowledgeStore) emitKnowledgeChange(ctx context.Context, tx pgx.Tx, reg *domain.KindRegistry, ns, itemID string, item domain.KnowledgeItem) error {
	if strings.HasPrefix(item.SourceRef, domain.KnowledgeProposalSourceRefPrefix) {
		return nil
	}
	kind, err := ontologyKindOf(s.kinds, ns, item.EntityID)
	if errors.Is(err, errNoKindStem) {
		return nil
	}
	props := make([]string, 0, len(item.Values))
	for _, v := range item.Values {
		props = append(props, v.Predicate)
	}
	return insertOntologyEvents(ctx, tx, []domain.OntologyChangeEvent{{
		Key:               domain.OntologyEventKey("knowledge", ns, itemID),
		NamespaceID:       ns,
		ObjectID:          item.EntityID,
		Kind:              kind,
		ChangedProperties: domain.SortedProperties(props),
		LogicalSource:     domain.OntologySourceKnowledge,
		Origin:            domain.OntologyOriginLive,
		EventTime:         item.AssertedAt,
		DeclVersion:       reg.Version(),
	}})
}

// currentResolvedItem loads the item the key's CURRENT resolution names under
// policy; nil when there is no current resolution or its latest word was a negation.
func currentResolvedItem(ctx context.Context, tx pgx.Tx, ns, kind, entity, actor, policy string) (*domain.KnowledgeItem, error) {
	var itemID *string
	err := tx.QueryRow(ctx, `
		SELECT item_id FROM resolutions
		WHERE namespace_id=$1 AND kind=$2 AND entity_id=$3 AND actor=$4 AND policy=$5
		  AND system_to IS NULL`,
		ns, kind, entity, actor, policy).Scan(&itemID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && itemID == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	items, err := loadItems(ctx, tx, `WHERE ki.id = $1`, *itemID)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return &items[0], nil
}

// insertItemTx inserts one item and its values on tx. inserted=false (and the existing
// id) when (namespace, kind, entity, source_ref) already exists. declVersion is
// the declarations version the item was validated against (0 = none, stored NULL).
func insertItemTx(ctx context.Context, tx pgx.Tx, ns string, id domain.KnowledgeItemID, item domain.KnowledgeItem, declVersion int64) (string, bool, error) {
	// The evidence id is stored as its uuid (ADR-0147 D17 step 3).
	evidenceID, err := optionalEvidenceKey(item.EvidenceID)
	if err != nil {
		return "", false, fmt.Errorf("knowledge item: %w", err)
	}
	tags := item.Classification
	if tags == nil {
		tags = []string{}
	}
	var gotID string
	err = tx.QueryRow(ctx, `
		INSERT INTO knowledge_items (id, namespace_id, kind, evidence_id, entity_id,
			asserted_by, asserted_at, source_ref, negation, classification,
			valid_from, valid_to, schema_version, decl_version, proposed_by)
		VALUES ($1,$2,$3,$4::text::uuid,$5,$6,$7,$8,$9,$10,$11,$12,1,$13,$14)
		ON CONFLICT (namespace_id, kind, entity_id, source_ref) WHERE source_ref <> ''
		DO NOTHING
		RETURNING id`,
		string(id), ns, item.Kind, evidenceID, item.EntityID,
		item.AssertedBy, item.AssertedAt.UTC(), item.SourceRef, item.Negation, tags,
		nullTime(item.ValidFrom), nullTime(item.ValidTo), declVersionOrNil(declVersion),
		item.ProposedBy,
	).Scan(&gotID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx, `
			SELECT id FROM knowledge_items
			WHERE namespace_id=$1 AND kind=$2 AND entity_id=$3 AND source_ref=$4`,
			ns, item.Kind, item.EntityID, item.SourceRef,
		).Scan(&gotID); err != nil {
			return "", false, fmt.Errorf("knowledge replay lookup: %w", err)
		}
		return gotID, false, nil
	}
	if err != nil {
		return "", false, err
	}
	for _, v := range item.Values {
		if err := insertValue(ctx, tx, gotID, v); err != nil {
			return "", false, err
		}
	}
	for i, c := range item.Citations {
		// ADR-0166 D2: every citation names an evidence row in the only
		// stored form (ev_<uuid>, ADR-0147 D17); a span is optional.
		key, err := optionalEvidenceKey(c.EvidenceID)
		if err != nil || key == nil {
			return "", false, fmt.Errorf("knowledge item citation %d: evidence id %q: %w", i, c.EvidenceID, errors.Join(err, domain.ErrKindRefused))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_item_citations (item_id, ord, evidence_id, span)
			VALUES ($1, $2, $3::text::uuid, $4)`, gotID, i, key, c.Span); err != nil {
			return "", false, fmt.Errorf("knowledge item citation %d: %w", i, err)
		}
	}
	return gotID, true, nil
}

func insertValue(ctx context.Context, tx pgx.Tx, itemID string, v domain.StatementValue) error {
	date, num, text, ent, dec, ok := typedValueColumns(v)
	if !ok {
		return fmt.Errorf("statement value %q: unknown type %q or malformed value", v.Predicate, v.Type)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO statement_values (item_id, predicate, value_type,
			value_date, value_number, value_text, value_entity_id, value_decimal)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8::numeric)`,
		itemID, v.Predicate, v.Type, date, num, text, ent, dec)
	return err
}

// policyFor returns the policy and authority of a kind under reg.
func policyFor(reg *domain.KindRegistry, kind string) (string, domain.ResolutionAuthority, error) {
	policy := domain.ResolutionPolicyLatestAssertion
	if spec, ok := reg.Spec(kind); ok {
		policy = spec.Policy
	}
	authority, ok := reg.Authority(policy)
	if !ok {
		// NewKindRegistry refuses undeclared policies at boot, so this is a
		// wiring bug, not a data condition — refuse rather than silently
		// deriving under a different policy than the kind declared.
		return "", nil, fmt.Errorf("kind %q: no authority registered for policy %q", kind, policy)
	}
	return policy, authority, nil
}

// rederive recomputes the key's resolution from ALL its items and versions the
// row when the answer changed: close the current version, insert the new one.
// The policy comes from the kind's declaration and the resolver from the
// authority registry (ADR-0110 D3) — an undeclared kind derives under
// latest_assertion, exactly as before the registry existed. An input-taking
// authority (ADR-0136 A1) derives from the widened read (deriveKeys).
//
// An ENTITY-scoped kind (KindSpec.ResolutionScope) has two row families: the
// cross-actor row (actor = domain.ResolutionActorAll) derived under the kind's
// policy from EVERY actor's items, and one row per actor under latest_assertion —
// each speaker's current word, so `current` and `contradictions` still show what
// everyone said. NewKindRegistry refuses entity scope for latest_assertion and for
// input-taking authorities, so the two families never share a policy.
//
// Every re-derivation is followed, in the same transaction, by the object row
// of the entity (ADR-0149 D3): a resolution is one of the inputs of an
// object's current state, so this is the one hook every knowledge write path
// that can change "current" passes through (PutItem, PutAssessment,
// RederivePredicate, EraseItemsTx).
func (s *PgKnowledgeStore) rederive(ctx context.Context, tx pgx.Tx, ns, kind, entity, actor string) error {
	if err := s.rederiveResolution(ctx, tx, ns, kind, entity, actor); err != nil {
		return err
	}
	return objects.ApplyStateTx(ctx, tx, s.kinds, orDefaultNamespace(ns), entity)
}

func (s *PgKnowledgeStore) rederiveResolution(ctx context.Context, tx pgx.Tx, ns, kind, entity, actor string) error {
	reg := s.registry(ns)
	policy, authority, err := policyFor(reg, kind)
	if err != nil {
		return err
	}
	spec, _ := reg.Spec(kind)
	allActors := false
	if spec.ResolutionScope == domain.ResolutionScopeEntity {
		if actor == domain.ResolutionActorAll {
			allActors = true
		} else {
			policy, authority = domain.ResolutionPolicyLatestAssertion, domain.LatestAssertionAuthority{}
		}
	}
	if ia, ok := authority.(domain.InputResolutionAuthority); ok {
		k := resolutionKey{entity: entity, actor: actor}
		derived, err := s.deriveKeys(ctx, tx, ia, ns, kind, []resolutionKey{k}, nil)
		if err != nil {
			return err
		}
		d, ok := derived[k]
		if !ok || len(d.items) == 0 {
			return closeResolution(ctx, tx, ns, kind, entity, actor, policy)
		}
		var winnerID *string
		var validFrom, validTo *time.Time
		if w := d.outcome.Winner; w != nil {
			id := string(w.ID)
			winnerID = &id
			for _, iv := range d.outcome.Chain {
				if iv.ItemID == w.ID {
					validFrom, validTo = iv.From, iv.To
				}
			}
		}
		return versionResolution(ctx, tx, ns, kind, entity, actor, policy, winnerID, d.outcome.Reason, validFrom, validTo)
	}

	rows, err := tx.Query(ctx, `
		SELECT id, asserted_by, asserted_at, source_ref, negation, valid_from
		FROM knowledge_items
		WHERE namespace_id=$1 AND kind=$2 AND entity_id=$3 AND ($5 OR asserted_by=$4)`,
		ns, kind, entity, actor, allActors)
	if err != nil {
		return err
	}
	var items []domain.KnowledgeItem
	for rows.Next() {
		var it domain.KnowledgeItem
		var itemID string
		var validFrom *time.Time
		if err := rows.Scan(&itemID, &it.AssertedBy, &it.AssertedAt, &it.SourceRef, &it.Negation, &validFrom); err != nil {
			rows.Close()
			return err
		}
		it.ID = domain.KnowledgeItemID(itemID)
		if validFrom != nil {
			it.ValidFrom = *validFrom
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// A key with no items left (erasure took them all) closes its current
	// version and gets NO replacement: an empty belief row would read as "we
	// currently believe nothing about this" when the truth is "there is no
	// longer anything to believe over".
	if len(items) == 0 {
		return closeResolution(ctx, tx, ns, kind, entity, actor, policy)
	}

	var winner *domain.KnowledgeItem
	var reason string
	if ka, ok := authority.(domain.KindAwareAuthority); ok {
		winner, reason = ka.ResolveKind(spec, items)
	} else {
		winner, reason = authority.Resolve(items)
	}
	if winner == nil && reason == domain.ReasonNoDesignated {
		// Nobody eligible has spoken: there is no belief, not a "nothing" belief.
		return closeResolution(ctx, tx, ns, kind, entity, actor, policy)
	}
	var winnerID *string
	var validFrom *time.Time
	if winner != nil {
		w := string(winner.ID)
		winnerID = &w
		if !winner.ValidFrom.IsZero() {
			v := winner.ValidFrom
			validFrom = &v
		}
	}
	return versionResolution(ctx, tx, ns, kind, entity, actor, policy, winnerID, reason, validFrom, nil)
}

func closeResolution(ctx context.Context, tx pgx.Tx, ns, kind, entity, actor, policy string) error {
	_, err := tx.Exec(ctx, `
		UPDATE resolutions SET system_to = now()
		WHERE namespace_id=$1 AND kind=$2 AND entity_id=$3 AND actor=$4 AND policy=$5
		  AND system_to IS NULL`,
		ns, kind, entity, actor, policy)
	return err
}

// versionResolution writes a new current version when the answer changed — the
// existing system-time discipline: a changed answer closes the old version and inserts
// a new one; an unchanged one writes nothing.
func versionResolution(ctx context.Context, tx pgx.Tx, ns, kind, entity, actor, policy string,
	winnerID *string, reason string, validFrom, validTo *time.Time) error {
	var curItem *string
	var curReason string
	var curTo *time.Time
	err := tx.QueryRow(ctx, `
		SELECT item_id, reason_code, valid_to FROM resolutions
		WHERE namespace_id=$1 AND kind=$2 AND entity_id=$3 AND actor=$4 AND policy=$5
		  AND system_to IS NULL`,
		ns, kind, entity, actor, policy,
	).Scan(&curItem, &curReason, &curTo)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// no current version
	case err != nil:
		return err
	default:
		if equalPtr(curItem, winnerID) && curReason == reason && equalTimePtr(curTo, validTo) {
			return nil // unchanged — no new version
		}
		if err := closeResolution(ctx, tx, ns, kind, entity, actor, policy); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO resolutions (namespace_id, kind, entity_id, actor, policy,
			item_id, reason_code, valid_from, valid_to)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		ns, kind, entity, actor, policy,
		winnerID, reason, utcTimePtr(validFrom), utcTimePtr(validTo))
	return err
}

// GetItem returns one item with its values.
func (s *PgKnowledgeStore) GetItem(ctx context.Context, id domain.KnowledgeItemID) (*domain.KnowledgeItem, error) {
	it, err := loadItems(ctx, s.pool, `WHERE ki.id = $1`, string(id))
	if err != nil {
		return nil, err
	}
	if len(it) != 1 {
		return nil, fmt.Errorf("knowledge get %s: not found", id)
	}
	return &it[0], nil
}

// CurrentResolutions lists current beliefs for a kind under a policy, hydrated
// with winning items. Negated keys (item_id NULL) are omitted.
func (s *PgKnowledgeStore) CurrentResolutions(ctx context.Context, namespace, kind, policy string) ([]domain.Resolution, error) {
	namespace = orDefaultNamespace(namespace)
	rows, err := s.pool.Query(ctx, `
		SELECT r.entity_id, r.actor, r.item_id, r.reason_code, r.system_from
		FROM resolutions r
		WHERE r.namespace_id=$1 AND r.kind=$2 AND r.policy=$3
		  AND r.system_to IS NULL AND r.item_id IS NOT NULL
		ORDER BY r.id`,
		namespace, kind, policy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Resolution
	var ids []string
	for rows.Next() {
		var r domain.Resolution
		var itemID string
		if err := rows.Scan(&r.EntityID, &r.Actor, &itemID, &r.ReasonCode, &r.SystemFrom); err != nil {
			return nil, err
		}
		r.NamespaceID, r.Kind, r.Policy = namespace, kind, policy
		r.Item = &domain.KnowledgeItem{ID: domain.KnowledgeItemID(itemID)}
		out = append(out, r)
		ids = append(ids, itemID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}

	items, err := loadItems(ctx, s.pool, `WHERE ki.id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[domain.KnowledgeItemID]domain.KnowledgeItem, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	for i := range out {
		if it, ok := byID[out[i].Item.ID]; ok {
			cp := it
			out[i].Item = &cp
		}
	}
	return out, nil
}

// loadItems loads items + values for an arbitrary WHERE clause on alias `ki`, on a pool
// or a transaction. Values come in ONE batched query, not one per item.
func loadItems(ctx context.Context, q pgxQuerier, where string, args ...any) ([]domain.KnowledgeItem, error) {
	rows, err := q.Query(ctx, `
		SELECT ki.id, ki.namespace_id, ki.kind, ki.evidence_id::text, ki.entity_id,
			ki.asserted_by, ki.asserted_at, ki.source_ref, ki.negation,
			ki.classification, ki.valid_from, ki.valid_to, ki.proposed_by
		FROM knowledge_items ki `+where, args...)
	if err != nil {
		return nil, err
	}
	var items []domain.KnowledgeItem
	for rows.Next() {
		var it domain.KnowledgeItem
		var itemID string
		var evidenceID *string
		var validFrom, validTo *time.Time
		if err := rows.Scan(&itemID, &it.NamespaceID, &it.Kind, &evidenceID, &it.EntityID,
			&it.AssertedBy, &it.AssertedAt, &it.SourceRef, &it.Negation,
			&it.Classification, &validFrom, &validTo, &it.ProposedBy); err != nil {
			rows.Close()
			return nil, err
		}
		it.ID = domain.KnowledgeItemID(itemID)
		it.AssertedAt = it.AssertedAt.UTC()
		if evidenceID != nil {
			it.EvidenceID = domain.EvidenceIDFromKey(*evidenceID)
		}
		if validFrom != nil {
			it.ValidFrom = validFrom.UTC()
		}
		if validTo != nil {
			it.ValidTo = validTo.UTC()
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return items, nil
	}
	ids := make([]string, len(items))
	pos := make(map[string]int, len(items))
	for i := range items {
		ids[i] = string(items[i].ID)
		pos[ids[i]] = i
	}
	vrows, err := q.Query(ctx, `
		SELECT item_id, predicate, value_type, value_date, value_number, value_text, value_entity_id, value_decimal::text
		FROM statement_values WHERE item_id = ANY($1) ORDER BY item_id, predicate`, ids)
	if err != nil {
		return nil, err
	}
	defer vrows.Close()
	for vrows.Next() {
		var itemID string
		var v domain.StatementValue
		var date *time.Time
		var num *float64
		var text, ent, dec *string
		if err := vrows.Scan(&itemID, &v.Predicate, &v.Type, &date, &num, &text, &ent, &dec); err != nil {
			return nil, err
		}
		switch {
		case dec != nil:
			v.Decimal = *dec
		case date != nil:
			v.Date = date.UTC()
		case num != nil:
			v.Number = *num
		case text != nil:
			setTextValue(&v, *text)
		case ent != nil:
			v.EntityRef = *ent
		}
		if i, ok := pos[itemID]; ok {
			items[i].Values = append(items[i].Values, v)
		}
	}
	vrows.Close()
	if err := vrows.Err(); err != nil {
		return nil, err
	}
	// The spans each item cites (ADR-0166 D2), in the item's order.
	crows, err := q.Query(ctx, `
		SELECT item_id, 'ev_' || evidence_id::text, span
		FROM knowledge_item_citations WHERE item_id = ANY($1) ORDER BY item_id, ord`, ids)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	for crows.Next() {
		var itemID, ev string
		var c domain.Citation
		if err := crows.Scan(&itemID, &ev, &c.Span); err != nil {
			return nil, err
		}
		c.EvidenceID = domain.EvidenceID(ev)
		if i, ok := pos[itemID]; ok {
			items[i].Citations = append(items[i].Citations, c)
		}
	}
	return items, crows.Err()
}

// EraseItems implements the compliance erasure (ADR-0106 addendum): delete the
// matching items, their values (FK cascade), their item embeddings (FK cascade), every
// resolution version that referenced them and every assessment that cited them, then
// re-derive the projection for keys that only lost SOME of their items — a surviving
// speaker's belief must not vanish because a different speaker's data was erased.
//
// ADR-0136 A1-Q4 / ADR-0137 Q5: for memory_fact, every surviving item an erased item had
// closed (in its own key or, through a contradictory assessment, in another) receives a
// content-free sentinel (domain.FactErasedSentinel), so it stays closed on re-derivation
// instead of becoming current again.
//
// The selector matches items ABOUT the named entities, items carrying an entity value
// equal to ValueEntityRef, items derived from the named evidence rows (EvidenceIDs,
// ADR-0137 S2) and items carrying a text value ValueTexts under ValuePredicate (ADR-0138
// D4: the document cascade's selector when evidence capture is off).
func (s *PgKnowledgeStore) EraseItems(ctx context.Context, namespace, kind string, sel domain.KnowledgeErasure) (int, error) {
	if kind == "" {
		return 0, fmt.Errorf("knowledge erase: kind is required")
	}
	if sel.IsEmpty() {
		return 0, nil // an empty selector matches nothing, by contract
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after a successful commit
	n, err := s.EraseItemsTx(ctx, tx, namespace, kind, sel)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return n, nil
}

// EraseItemsTx is EraseItems inside the CALLER's transaction (ADR-0137 D4 step 7, S2),
// so an erasure that also deletes chunks, triplets and documents (ADR-0138 D4) commits
// or rolls back as one unit. Same rules as EraseItems; the caller commits.
func (s *PgKnowledgeStore) EraseItemsTx(ctx context.Context, tx pgx.Tx, namespace, kind string, sel domain.KnowledgeErasure) (int, error) {
	if kind == "" {
		return 0, fmt.Errorf("knowledge erase: kind is required")
	}
	if sel.IsEmpty() {
		return 0, nil // an empty selector matches nothing, by contract
	}
	namespace = orDefaultNamespace(namespace)
	entities := sel.Entities
	if entities == nil {
		entities = []string{}
	}
	evidenceIDs := sel.EvidenceIDs
	if evidenceIDs == nil {
		evidenceIDs = []string{}
	}
	valueTexts := sel.ValueTexts
	if valueTexts == nil || sel.ValuePredicate == "" {
		valueTexts = []string{}
	}

	// The victims, and the (entity, actor) keys they belong to — collected
	// BEFORE deletion, because afterwards there is nothing left to ask.
	victims, err := loadItems(ctx, tx, `
		WHERE ki.id IN (SELECT DISTINCT k2.id FROM knowledge_items k2
			LEFT JOIN statement_values sv ON sv.item_id = k2.id AND sv.value_type = 'entity'
			WHERE k2.namespace_id = $1 AND k2.kind = $2
			  AND (k2.entity_id = ANY($3) OR ($4 <> '' AND sv.value_entity_id = $4)
			       OR k2.evidence_id = ANY(evidence_id_keys($5::text[]))
			       OR EXISTS (SELECT 1 FROM knowledge_item_citations kc
			                  WHERE kc.item_id = k2.id AND kc.evidence_id = ANY(evidence_id_keys($5::text[])))
			       OR EXISTS (SELECT 1 FROM statement_values st
			                  WHERE st.item_id = k2.id AND st.predicate = $6 AND st.value_text = ANY($7))))`,
		namespace, kind, entities, sel.ValueEntityRef, evidenceIDs, sel.ValuePredicate, valueTexts)
	if err != nil {
		return 0, err
	}
	if len(victims) == 0 {
		return 0, nil
	}
	var ids []string
	keys := map[resolutionKey]bool{}
	reg := s.registry(namespace)
	entityScoped := reg.EntityScoped(kind)
	for _, v := range victims {
		ids = append(ids, string(v.ID))
		keys[resolutionKey{v.EntityID, v.AssertedBy}] = true
		if entityScoped {
			// The cross-actor row read this item too.
			keys[resolutionKey{v.EntityID, domain.ResolutionActorAll}] = true
		}
	}
	// Assessments citing an erased item go too: they name it and carry the model's
	// verbatim answer about it. Keys of the OTHER items they cited lose an input, so
	// they are re-derived as well.
	crows, err := tx.Query(ctx, `
		SELECT DISTINCT ki.entity_id, ki.asserted_by FROM knowledge_assessments a
		JOIN knowledge_items ki ON ki.id = ANY(a.input_item_ids)
		WHERE a.input_item_ids && $1::text[] AND ki.kind = $2 AND ki.namespace_id = $3`, ids, kind, namespace)
	if err != nil {
		return 0, err
	}
	for crows.Next() {
		var e, a string
		if err := crows.Scan(&e, &a); err != nil {
			crows.Close()
			return 0, err
		}
		keys[resolutionKey{e, a}] = true
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return 0, err
	}
	sortedKeys := make([]resolutionKey, 0, len(keys))
	for k := range keys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Slice(sortedKeys, func(i, j int) bool { return sortedKeys[i].less(sortedKeys[j]) })
	for _, k := range sortedKeys {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, resolutionLockKey(namespace, kind, k.entity, k.actor)); err != nil {
			return 0, err
		}
	}

	// ADR-0136 A1-Q4 / ADR-0137 Q5: an authority that keeps chains closed across an
	// erasure gets, BEFORE anything is deleted, the derivation of every affected key; each
	// surviving item an erased one had closed receives a content-free sentinel at the
	// closing instant. Other kinds erase exactly as before.
	var sentinels []domain.KnowledgeItem
	if _, authority, err := policyFor(reg, kind); err == nil {
		sa, okS := authority.(domain.SentinelOnEraseAuthority)
		ia, okI := authority.(domain.InputResolutionAuthority)
		if okS && okI {
			victimByID := make(map[domain.KnowledgeItemID]domain.KnowledgeItem, len(victims))
			for _, v := range victims {
				victimByID[v.ID] = v
			}
			derived, err := s.deriveKeys(ctx, tx, ia, namespace, kind, sortedKeys, nil)
			if err != nil {
				return 0, fmt.Errorf("knowledge erase: derive before erase: %w", err)
			}
			for _, k := range sortedKeys {
				d, ok := derived[k]
				if !ok {
					continue
				}
				byID := map[domain.KnowledgeItemID]domain.KnowledgeItem{}
				for _, it := range d.items {
					byID[it.ID] = it
				}
				for _, iv := range d.outcome.Chain {
					erased, closedByVictim := victimByID[iv.SupersededBy]
					closed, survives := byID[iv.ItemID]
					if !closedByVictim || !survives || iv.To == nil {
						continue
					}
					if _, isVictim := victimByID[iv.ItemID]; isVictim {
						continue
					}
					if sent, ok := sa.ErasedSentinel(erased, closed, *iv.To); ok {
						sentinels = append(sentinels, sent)
					}
				}
			}
		}
	}

	// The keys' resolution states before anything is deleted: the change an
	// erasure makes is measured against them (rederiveEmitting below).
	before := make(map[resolutionKey]string, len(sortedKeys))
	for _, k := range sortedKeys {
		st, err := resolutionState(ctx, tx, namespace, kind, k.entity, k.actor)
		if err != nil {
			return 0, err
		}
		before[k] = st
	}
	if _, err := tx.Exec(ctx, `DELETE FROM knowledge_assessments WHERE input_item_ids && $1::text[]`, ids); err != nil {
		return 0, err
	}
	// Resolution history first (it references the items), then the items —
	// statement_values and knowledge_item_embeddings go with them via ON DELETE CASCADE.
	if _, err := tx.Exec(ctx, `DELETE FROM resolutions WHERE item_id = ANY($1)`, ids); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM knowledge_items WHERE id = ANY($1)`, ids)
	if err != nil {
		return 0, err
	}
	for _, sent := range sentinels {
		if _, _, err := insertItemTx(ctx, tx, namespace, sent.ID, sent, reg.Version()); err != nil {
			return 0, fmt.Errorf("knowledge erase: sentinel: %w", err)
		}
	}
	// ADR-0168 D1: every other entity whose resolution the erasure changed
	// gets its event; an erased subject does not (naming it in a signal
	// would outlive its erasure, ADR-0137).
	erasedSubject := map[string]bool{}
	for _, e := range sel.Entities {
		erasedSubject[e] = true
	}
	if sel.ValueEntityRef != "" {
		erasedSubject[sel.ValueEntityRef] = true
	}
	victimProps := map[string][]string{}
	for _, v := range victims {
		for _, val := range v.Values {
			victimProps[v.EntityID] = append(victimProps[v.EntityID], val.Predicate)
		}
	}
	for _, k := range sortedKeys {
		st := before[k]
		props := victimProps[k.entity] // nil (a key an erased assessment cited) = the kind's predicates
		if err := s.rederiveEmitting(ctx, tx, namespace, kind, k.entity, k.actor, ontologyKeyErase, props, !erasedSubject[k.entity], &st); err != nil {
			return 0, err
		}
	}
	return int(tag.RowsAffected()), nil
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func equalPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// itemSourceDocument is the source document an item's statement values name
// (domain.FactPredSourceDocument), or "".
func itemSourceDocument(item domain.KnowledgeItem) string {
	for _, v := range item.Values {
		if v.Predicate == domain.FactPredSourceDocument && v.Text != "" {
			return v.Text
		}
	}
	return ""
}

var _ domain.KnowledgeBatchStore = (*PgKnowledgeStore)(nil)

// PutItems writes items as PutItem would, in ONE transaction: every item or
// none (ADR-0166 D3: a reviewed knowledge set commits atomically). The
// resolution locks are taken in sorted key order, so two batches touching the
// same keys cannot deadlock; the ids come back in the order of items.
func (s *PgKnowledgeStore) PutItems(ctx context.Context, items []domain.KnowledgeItem) ([]domain.KnowledgeItemID, error) {
	regs := make([]*domain.KindRegistry, len(items))
	for i, it := range items {
		reg, err := s.checkItem(it)
		if err != nil {
			return nil, fmt.Errorf("knowledge batch item %d (%s %s): %w", i, it.Kind, it.EntityID, err)
		}
		regs[i] = reg
	}
	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	lockKey := func(i int) string {
		it := items[i]
		actor := it.AssertedBy
		if regs[i].EntityScoped(it.Kind) {
			actor = domain.ResolutionActorAll
		}
		return strings.Join([]string{orDefaultNamespace(it.NamespaceID), it.Kind, it.EntityID, actor}, "\x1f")
	}
	sort.SliceStable(order, func(a, b int) bool { return lockKey(order[a]) < lockKey(order[b]) })
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after a successful commit
	ids := make([]domain.KnowledgeItemID, len(items))
	for _, i := range order {
		id, _, err := s.putItemTx(ctx, tx, regs[i], items[i])
		if err != nil {
			return nil, fmt.Errorf("knowledge batch item %d (%s %s): %w", i, items[i].Kind, items[i].EntityID, err)
		}
		ids[i] = id
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return ids, nil
}

// OpenBatch records b as its set's pending review (migration 0086). The
// unique pending index decides between two concurrent reviews of one set: the
// loser writes nothing and is told which review is pending.
func (s *PgKnowledgeStore) OpenBatch(ctx context.Context, b domain.KnowledgeCommitBatch) error {
	decisions, err := json.Marshal(b.Decisions)
	if err != nil {
		return fmt.Errorf("knowledge batch %s: decisions: %w", b.ID, err)
	}
	floor := b.ClassificationFloor
	if floor == nil {
		floor = []string{}
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO knowledge_commit_batches
		(id, namespace_id, set_id, decisions, classification_floor, requested_by)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
		b.ID, orDefaultNamespace(b.NamespaceID), b.SetID, decisions, floor, b.RequestedBy)
	if err != nil {
		return fmt.Errorf("knowledge batch %s: %w", b.ID, err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	pending, err := scanBatch(s.pool.QueryRow(ctx, batchSelect+` WHERE namespace_id = $1 AND set_id = $2 AND state = 'pending'`,
		orDefaultNamespace(b.NamespaceID), b.SetID))
	if errors.Is(err, pgx.ErrNoRows) {
		// No pending review of the set: the id itself exists (the same batch,
		// ended). Report it as it stands.
		got, gerr := s.GetBatch(ctx, b.ID)
		if gerr != nil {
			return gerr
		}
		return &domain.KnowledgeBatchPendingError{Pending: *got}
	}
	if err != nil {
		return fmt.Errorf("knowledge batch %s: read the pending review: %w", b.ID, err)
	}
	return &domain.KnowledgeBatchPendingError{Pending: *pending}
}

// SetBatchApproval records the approval raised for a pending batch.
func (s *PgKnowledgeStore) SetBatchApproval(ctx context.Context, id, approvalID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE knowledge_commit_batches SET approval_id = $2, updated_at = now()
		WHERE id = $1 AND state = 'pending'`, id, approvalID)
	return err
}

// GetBatch returns one batch.
func (s *PgKnowledgeStore) GetBatch(ctx context.Context, id string) (*domain.KnowledgeCommitBatch, error) {
	b, err := scanBatch(s.pool.QueryRow(ctx, batchSelect+` WHERE id = $1`, id))
	if err != nil {
		return nil, fmt.Errorf("knowledge batch %s: %w", id, err)
	}
	return b, nil
}

// CloseBatch ends a pending batch; a batch already ended stays as it is.
func (s *PgKnowledgeStore) CloseBatch(ctx context.Context, id, state, detail string) error {
	if state != domain.KnowledgeBatchApplied && state != domain.KnowledgeBatchFailed {
		return fmt.Errorf("knowledge batch %s: cannot close as %q", id, state)
	}
	_, err := s.pool.Exec(ctx, `UPDATE knowledge_commit_batches SET state = $2, detail = $3, updated_at = now()
		WHERE id = $1 AND state = 'pending'`, id, state, detail)
	return err
}

// AppliedBatchFor returns the latest applied batch of the set whose decisions
// name candidate (jsonb containment over the decisions); nil when none.
func (s *PgKnowledgeStore) AppliedBatchFor(ctx context.Context, namespaceID, setID string, candidate domain.KnowledgeItemID) (*domain.KnowledgeCommitBatch, error) {
	b, err := scanBatch(s.pool.QueryRow(ctx, batchSelect+` WHERE namespace_id = $1 AND set_id = $2 AND state = 'applied'
		AND decisions @> jsonb_build_array(jsonb_build_object('candidate', $3::text))
		ORDER BY updated_at DESC LIMIT 1`, orDefaultNamespace(namespaceID), setID, string(candidate)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("knowledge batches of set %q: %w", setID, err)
	}
	return b, nil
}

const batchSelect = `SELECT id, namespace_id, set_id, decisions, classification_floor, requested_by, approval_id, state, detail
	FROM knowledge_commit_batches`

func scanBatch(row pgx.Row) (*domain.KnowledgeCommitBatch, error) {
	var b domain.KnowledgeCommitBatch
	var decisions []byte
	if err := row.Scan(&b.ID, &b.NamespaceID, &b.SetID, &decisions, &b.ClassificationFloor, &b.RequestedBy,
		&b.ApprovalID, &b.State, &b.Detail); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(decisions, &b.Decisions); err != nil {
		return nil, fmt.Errorf("knowledge batch %s: decisions: %w", b.ID, err)
	}
	return &b, nil
}
