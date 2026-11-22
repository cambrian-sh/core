package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// PgActionTypeStore is the durable domain.ActionTypeStore over the
// 0091_action_types table (ADR-0169 D1; owner decision 2026-11-22 on
// ENG-2609). Schema comes from the migration runner; this adapter never
// creates tables. A declaration is validated, then inserted with ON CONFLICT
// DO NOTHING on (namespace, id, version); when the version was already there
// its stored body hash decides: the same body is a no-op, a different one is
// domain.ErrActionTypeVersionChanged. The table is append-only (its trigger),
// so a declared version can never be rewritten, whatever the caller.
type PgActionTypeStore struct {
	pool *pgxpool.Pool
}

var _ domain.ActionTypeStore = (*PgActionTypeStore)(nil)

// NewPgActionTypeStore wraps the shared pool.
func NewPgActionTypeStore(pool *pgxpool.Pool) *PgActionTypeStore {
	return &PgActionTypeStore{pool: pool}
}

// Ready reports whether the 0091 table exists.
func (s *PgActionTypeStore) Ready(ctx context.Context) bool {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('action_types') IS NOT NULL`).Scan(&ok)
	return err == nil && ok
}

const actionTypeCols = `namespace_id, body, author, pack, declared_at`

func scanActionType(row pgx.Row) (domain.ActionTypeDeclaration, error) {
	var d domain.ActionTypeDeclaration
	var body []byte
	var pack *string
	if err := row.Scan(&d.Namespace, &body, &d.Author, &pack, &d.DeclaredAt); err != nil {
		return d, err
	}
	if err := json.Unmarshal(body, &d.Type); err != nil {
		return d, fmt.Errorf("action type: decode stored body: %w", err)
	}
	if pack != nil && *pack != "" {
		p, err := domain.ParsePackRef(*pack)
		if err != nil {
			return d, fmt.Errorf("action type %s: stored pack: %w", d.Type.Key(), err)
		}
		d.Pack = p
	}
	d.DeclaredAt = d.DeclaredAt.UTC()
	return d, nil
}

// DeclareActionType implements domain.ActionTypeStore.
func (s *PgActionTypeStore) DeclareActionType(ctx context.Context, namespace string, t domain.ActionType, author string, pack domain.PackRef) (domain.ActionTypeDeclaration, bool, error) {
	if strings.TrimSpace(namespace) == "" {
		return domain.ActionTypeDeclaration{}, false, fmt.Errorf("%w: namespace is required", domain.ErrActionTypeInvalid)
	}
	if strings.TrimSpace(author) == "" {
		return domain.ActionTypeDeclaration{}, false, fmt.Errorf("%w: author is required", domain.ErrActionTypeInvalid)
	}
	if err := t.Validate(); err != nil {
		return domain.ActionTypeDeclaration{}, false, err
	}
	var packCol *string
	if !pack.IsZero() {
		if err := pack.Validate(); err != nil {
			return domain.ActionTypeDeclaration{}, false, err
		}
		ps := pack.String()
		packCol = &ps
	}
	body, err := t.CanonicalJSON()
	if err != nil {
		return domain.ActionTypeDeclaration{}, false, err
	}
	hash, err := t.BodyHash()
	if err != nil {
		return domain.ActionTypeDeclaration{}, false, err
	}
	var at time.Time
	err = s.pool.QueryRow(ctx, `INSERT INTO action_types (namespace_id, type_id, version, body, body_sha256, author, pack)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (namespace_id, type_id, version) DO NOTHING
		RETURNING declared_at`, namespace, t.ID, t.Version, body, hash, author, packCol).Scan(&at)
	if err == nil {
		return domain.ActionTypeDeclaration{Namespace: namespace, Type: t, Author: author, Pack: pack, DeclaredAt: at.UTC()}, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.ActionTypeDeclaration{}, false, fmt.Errorf("action type %s: declare: %w", t.Key(), err)
	}
	// Already declared: the stored hash decides.
	var stored string
	if err := s.pool.QueryRow(ctx, `SELECT body_sha256 FROM action_types WHERE namespace_id = $1 AND type_id = $2 AND version = $3`,
		namespace, t.ID, t.Version).Scan(&stored); err != nil {
		return domain.ActionTypeDeclaration{}, false, fmt.Errorf("action type %s: read the declared version: %w", t.Key(), err)
	}
	if stored != hash {
		return domain.ActionTypeDeclaration{}, false, fmt.Errorf("%w: %s in namespace %s (declare a new version instead)",
			domain.ErrActionTypeVersionChanged, t.Key(), namespace)
	}
	d, err := s.get(ctx, namespace, t.ID, t.Version)
	return d, false, err
}

func (s *PgActionTypeStore) get(ctx context.Context, namespace, id string, version int) (domain.ActionTypeDeclaration, error) {
	d, err := scanActionType(s.pool.QueryRow(ctx, `SELECT `+actionTypeCols+` FROM action_types
		WHERE namespace_id = $1 AND type_id = $2 AND version = $3`, namespace, id, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return d, fmt.Errorf("%w: %s@%d in namespace %s", domain.ErrActionTypeNotDeclared, id, version, namespace)
	}
	if err != nil {
		return d, fmt.Errorf("action type %s@%d: %w", id, version, err)
	}
	return d, nil
}

// LoadActionType implements domain.ActionTypeStore.
func (s *PgActionTypeStore) LoadActionType(ctx context.Context, namespace, key string) (domain.ActionType, error) {
	id, version, err := domain.ParseActionTypeKey(key)
	if err != nil {
		return domain.ActionType{}, err
	}
	d, err := s.get(ctx, namespace, id, version)
	return d.Type, err
}

// ListActionTypes implements domain.ActionTypeStore.
func (s *PgActionTypeStore) ListActionTypes(ctx context.Context, namespace string) ([]domain.ActionTypeDeclaration, error) {
	return s.list(ctx, `SELECT `+actionTypeCols+` FROM action_types WHERE namespace_id = $1 ORDER BY type_id, version`, namespace)
}

// PackageActionTypes implements domain.ActionTypeStore.
func (s *PgActionTypeStore) PackageActionTypes(ctx context.Context, packageID string) ([]domain.ActionTypeDeclaration, error) {
	return s.list(ctx, `SELECT `+actionTypeCols+` FROM action_types WHERE pack LIKE $1 ORDER BY namespace_id, type_id, version`,
		likeEscape(packageID)+"@%")
}

func (s *PgActionTypeStore) list(ctx context.Context, q string, arg any) ([]domain.ActionTypeDeclaration, error) {
	rows, err := s.pool.Query(ctx, q, arg)
	if err != nil {
		return nil, fmt.Errorf("action types: list: %w", err)
	}
	defer rows.Close()
	var out []domain.ActionTypeDeclaration
	for rows.Next() {
		d, err := scanActionType(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// likeEscape escapes LIKE's wildcards (a package id may contain '_').
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
