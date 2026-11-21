package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// PgEntityStore is the Postgres adapter for domain.EntityStore (five-planes step 1;
// FIVE-PLANES-BUILD.md). Table comes from migration 0016; no DDL here.
//
// Minting is deliberately the cheapest operation in the substrate: one insert, no
// validation beyond the id's shape. Everything that could be WRONG about an entity —
// that it is the same as another, that it stands in some relation — is a link, and links
// are where refusal and review live. A store that made minting expensive would push
// producers into dropping rows they could not verify, which is how the identity plane
// would end up sparser than the data.
type PgEntityStore struct {
	pool  *pgxpool.Pool
	kinds domain.KindSource
}

// NewPgEntityStore wraps an existing pool. kinds is the live ontology or a fixed
// *domain.KindRegistry (nil means no declared kinds): a mint of an object of a
// table kind recomputes its object row (ADR-0149 D8), because the evidence
// that minted an entity is one of the fence classes the row carries.
func NewPgEntityStore(pool *pgxpool.Pool, kinds domain.KindSource) *PgEntityStore {
	if kinds == nil {
		kinds = (*domain.KindRegistry)(nil)
	}
	return &PgEntityStore{pool: pool, kinds: kinds}
}

var _ domain.EntityStore = (*PgEntityStore)(nil)

const entityColumns = `id, namespace_id, kind, first_seen_evidence::text, created_at, first_seen_classification`

// EnsureEntity mints the handle if absent, idempotent on the id. The kind is derived
// from the id's prefix stem when the caller left it empty — a producer holding
// "customer/C-1042" should not have to say "customer" twice — and validated for
// well-formedness only (amendment S3).
func (s *PgEntityStore) EnsureEntity(ctx context.Context, e domain.Entity) (bool, error) {
	m, err := prepareEntity(e)
	if err != nil {
		return false, err
	}
	// The mint is one of the object maintainer's write paths (ADR-0149 D8): the
	// object row's vis_classes carries the class of the evidence that minted the
	// entity, and producers mint AFTER they write the observations (the ingress
	// studio writes typed rows, then its link batch), so a row already exists
	// whose classes this insert changes. Recompute it in the same transaction.
	// Only a created row matters: first_seen_evidence is never updated.
	created := false
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, insertEntitySQL, m.args()...)
		if err != nil {
			return err
		}
		if created = tag.RowsAffected() == 1; !created {
			return nil
		}
		return objects.ApplyStateTx(ctx, tx, s.kinds, m.ns, m.id)
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

// insertEntitySQL is the one mint statement: EnsureEntity runs it for one
// handle, the chunk merge (mergeTypedRowsTx, ENG-2435) for each of a chunk's.
const insertEntitySQL = `
			INSERT INTO entities (id, namespace_id, kind, first_seen_evidence, first_seen_classification)
			VALUES ($1,$2,$3,$4::text::uuid,$5)
			ON CONFLICT (namespace_id, id) DO NOTHING`

// preparedEntity is a mint that passed EnsureEntity's checks.
type preparedEntity struct {
	id, ns, kind  string
	firstSeen     *string
	firstSeenTags []string
}

func (m preparedEntity) args() []any {
	return []any{m.id, m.ns, m.kind, m.firstSeen, rowClassificationArg(m.firstSeenTags)}
}

// prepareEntity is everything EnsureEntity decides before it writes: the id
// is required, the kind is derived from the id's prefix stem when the caller
// left it empty and validated for well-formedness only (amendment S3), and the
// minting row's classification (ADR-0158 D1, D4) is normalised — write-once
// with the row: a later mint of the same id by a differently classified row is
// a no-op. Shared with the chunk merge, so a bulk mint and a single one are
// judged by the one function.
func prepareEntity(e domain.Entity) (preparedEntity, error) {
	if e.ID == "" {
		return preparedEntity{}, fmt.Errorf("entity mint: an id is required: %w", domain.ErrLinkRefused)
	}
	kind := e.Kind
	if kind == "" {
		stem, ok := domain.EntityKindFromID(e.ID)
		if !ok {
			return preparedEntity{}, fmt.Errorf("entity id %q carries no kind prefix (want \"kind/local\") — an "+
				"unscoped id is the collision the scoping exists to prevent: %w", e.ID, domain.ErrLinkRefused)
		}
		kind = stem
	}
	if err := domain.ValidateEntityKind(kind); err != nil {
		return preparedEntity{}, err
	}
	firstSeenTags, err := domain.NormalizeRowClassification(e.FirstSeenClassification)
	if err != nil {
		return preparedEntity{}, fmt.Errorf("entity mint: %w", err)
	}
	m := preparedEntity{id: e.ID, ns: orDefaultNamespace(e.NamespaceID), kind: kind, firstSeenTags: firstSeenTags}
	// The minting evidence is stored as its uuid (ADR-0147 D17 step 3).
	if m.firstSeen, err = optionalEvidenceKey(e.FirstSeenEvidence); err != nil {
		return preparedEntity{}, fmt.Errorf("entity mint: first_seen_evidence: %w", err)
	}
	return m, nil
}

// GetEntity returns the handle; ok=false when it was never minted — an answer, not an
// error.
func (s *PgEntityStore) GetEntity(ctx context.Context, namespace, id string) (domain.Entity, bool, error) {
	return getEntity(ctx, s.pool, namespace, id)
}

// entityQuerier is what the entity reads need: the pool, or an open
// transaction that must see its own mints (the chunk merge, ENG-2435).
type entityQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func getEntity(ctx context.Context, q entityQuerier, namespace, id string) (domain.Entity, bool, error) {
	namespace = orDefaultNamespace(namespace)
	e, err := scanEntity(q.QueryRow(ctx,
		`SELECT `+entityColumns+` FROM entities WHERE namespace_id=$1 AND id=$2`,
		namespace, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Entity{}, false, nil
	}
	if err != nil {
		return domain.Entity{}, false, err
	}
	return e, true, nil
}

// ResolveEntityByLocal returns the handles whose id ends in "/"+local, across kinds
// (five-planes step 2 / build doc P2, D-W2-2) — the lookup a producer needs when it holds
// an id-shaped token out of prose and no kind to scope it with.
//
// TWO THINGS ABOUT THE SQL, both deliberate:
//
// The match is a right-anchored LIKE over a pattern escaped by the package's existing
// escapeLike, paired with the explicit ESCAPE '\'. Escaping matters more than
// it looks: source ids in the wild contain "_" and "%", and an unescaped "OPS_12" would
// wildcard-match "OPS-12" and "OPSX12" — turning a clean one-hit resolution into a
// spurious ambiguity, or worse, a confident link to the wrong entity.
//
// It is a SEQUENTIAL SCAN, and knowingly so. A trailing-suffix predicate cannot use the
// btree on id; making it indexable would mean a reverse(id) expression index, which is a
// migration this build doc does not own, on a table whose row count is bounded by the
// entities a deployment has actually met. The limit caps the work either way. If entity
// counts ever make this hot, the fix is that index — not a looser match.
func (s *PgEntityStore) ResolveEntityByLocal(ctx context.Context, namespace, local string, limit int) ([]domain.Entity, error) {
	return resolveEntityByLocal(ctx, s.pool, namespace, local, limit)
}

func resolveEntityByLocal(ctx context.Context, q entityQuerier, namespace, local string, limit int) ([]domain.Entity, error) {
	namespace = orDefaultNamespace(namespace)
	if local == "" {
		// Not an error: "nothing is called nothing" is the honest answer, and a
		// producer asking about an empty token gets zero hits and records the
		// ambiguity, exactly as it would for an unknown one.
		return nil, nil
	}
	if limit <= 0 {
		limit = defaultIdentityLimit
	}
	rows, err := q.Query(ctx, `
		SELECT `+entityColumns+` FROM entities
		WHERE namespace_id=$1 AND id LIKE $2 ESCAPE '\'
		ORDER BY id
		LIMIT $3`,
		namespace, "%/"+escapeLike(local), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Entity
	for rows.Next() {
		e, err := scanEntity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func scanEntity(row pgx.Row) (domain.Entity, error) {
	var e domain.Entity
	var firstSeen *string
	if err := row.Scan(&e.ID, &e.NamespaceID, &e.Kind, &firstSeen, &e.CreatedAt, &e.FirstSeenClassification); err != nil {
		return domain.Entity{}, err
	}
	e.FirstSeenClassification = rowClassificationRead(e.FirstSeenClassification)
	if firstSeen != nil {
		e.FirstSeenEvidence = domain.EvidenceIDFromKey(*firstSeen)
	}
	return e, nil
}
