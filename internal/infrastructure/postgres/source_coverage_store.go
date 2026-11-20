package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// PgSourceCoverageStore is the source history coverage store (ADR-0161 D7;
// table source_history_coverage, migration 0069; ENG-2326). Premium drafts
// rows through it; a person confirms them through it; Arm reads them.
type PgSourceCoverageStore struct{ pool *pgxpool.Pool }

// NewPgSourceCoverageStore returns the store over pool.
func NewPgSourceCoverageStore(pool *pgxpool.Pool) *PgSourceCoverageStore {
	return &PgSourceCoverageStore{pool: pool}
}

var _ domain.SourceCoverageStore = (*PgSourceCoverageStore)(nil)

// coverageUnchanged is true in an upsert when the re-draft says what the
// stored row says (the SET expressions read the OLD row).
const coverageUnchanged = `(source_history_coverage.coverage = EXCLUDED.coverage
        AND source_history_coverage.connected_at = EXCLUDED.connected_at
        AND source_history_coverage.known_gaps = EXCLUDED.known_gaps)`

// DraftCoverage upserts drafted rows. The confirmation survives only when the
// drafted value, the connection date and the known gaps are unchanged: a
// confirmed "overwritten" must not silently become a confirmed "kept".
func (s *PgSourceCoverageStore) DraftCoverage(ctx context.Context, rows []domain.SourceCoverage) error {
	if len(rows) == 0 {
		return nil
	}
	for _, r := range rows {
		if err := r.Validate(); err != nil {
			return err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("source coverage: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit
	for _, r := range rows {
		drafted := r.DraftedAt
		if drafted.IsZero() {
			drafted = time.Now().UTC()
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO source_history_coverage
       (source_id, kind, property, coverage, connected_at, known_gaps, drafted_by, drafted_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (source_id, kind, property) DO UPDATE SET
       coverage     = EXCLUDED.coverage,
       connected_at = EXCLUDED.connected_at,
       known_gaps   = EXCLUDED.known_gaps,
       drafted_by   = EXCLUDED.drafted_by,
       drafted_at   = EXCLUDED.drafted_at,
       confirmed_by = CASE WHEN `+coverageUnchanged+` THEN source_history_coverage.confirmed_by ELSE '' END,
       confirmed_by_kind = CASE WHEN `+coverageUnchanged+` THEN source_history_coverage.confirmed_by_kind ELSE '' END,
       confirmed_at = CASE WHEN `+coverageUnchanged+` THEN source_history_coverage.confirmed_at ELSE NULL END`,
			r.SourceID, r.Kind, r.Property, string(r.Coverage), r.ConnectedAt.UTC(), r.KnownGaps, r.DraftedBy, drafted.UTC(),
		); err != nil {
			return fmt.Errorf("source coverage: draft %s %s: %w", r.SourceID, r.Key(), err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("source coverage: commit draft: %w", err)
	}
	return nil
}

// ConfirmCoverage applies c's corrections to drafted rows and confirms every
// row of the source as c.By, in one transaction.
func (s *PgSourceCoverageStore) ConfirmCoverage(ctx context.Context, c domain.CoverageConfirmation) ([]domain.SourceCoverage, error) {
	if err := domain.CanConfirmCoverage(c.By); err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.SourceID) == "" {
		return nil, fmt.Errorf("source coverage: confirm: source id is required")
	}
	at := c.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("source coverage: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit
	for _, fix := range c.Corrections {
		if !fix.Coverage.Valid() {
			return nil, fmt.Errorf("source coverage %s %s: %q is not in the ADR-0161 D7 vocabulary", c.SourceID, fix.Key(), fix.Coverage)
		}
		tag, err := tx.Exec(ctx, `
UPDATE source_history_coverage
   SET coverage = $4,
       connected_at = COALESCE($5, connected_at),
       known_gaps = $6
 WHERE source_id = $1 AND kind = $2 AND property = $3`,
			c.SourceID, fix.Kind, fix.Property, string(fix.Coverage), nullTime(fix.ConnectedAt), fix.KnownGaps)
		if err != nil {
			return nil, fmt.Errorf("source coverage: correct %s %s: %w", c.SourceID, fix.Key(), err)
		}
		if tag.RowsAffected() == 0 {
			return nil, fmt.Errorf("source coverage: %s has no drafted coverage for %s to correct", c.SourceID, fix.Key())
		}
	}
	tag, err := tx.Exec(ctx, `
UPDATE source_history_coverage
   SET confirmed_by = $2, confirmed_by_kind = $3, confirmed_at = $4
 WHERE source_id = $1`, c.SourceID, c.By.ID, string(c.By.Kind), at.UTC())
	if err != nil {
		return nil, fmt.Errorf("source coverage: confirm %s: %w", c.SourceID, err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fmt.Errorf("source coverage: %s has no drafted coverage to confirm", c.SourceID)
	}
	rows, err := listCoverage(ctx, tx, c.SourceID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("source coverage: commit confirm: %w", err)
	}
	return rows, nil
}

// ListCoverage returns the source's rows ordered by kind, property.
func (s *PgSourceCoverageStore) ListCoverage(ctx context.Context, sourceID string) ([]domain.SourceCoverage, error) {
	return listCoverage(ctx, s.pool, sourceID)
}

type coverageQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func listCoverage(ctx context.Context, q coverageQuerier, sourceID string) ([]domain.SourceCoverage, error) {
	rows, err := q.Query(ctx, `
SELECT source_id, kind, property, coverage, connected_at, known_gaps, drafted_by, drafted_at,
       confirmed_by, confirmed_by_kind, confirmed_at
  FROM source_history_coverage
 WHERE source_id = $1
 ORDER BY kind, property`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("source coverage: list %s: %w", sourceID, err)
	}
	defer rows.Close()
	var out []domain.SourceCoverage
	for rows.Next() {
		var (
			r                domain.SourceCoverage
			cov, byID, byKnd string
			confirmedAt      *time.Time
		)
		if err := rows.Scan(&r.SourceID, &r.Kind, &r.Property, &cov, &r.ConnectedAt, &r.KnownGaps,
			&r.DraftedBy, &r.DraftedAt, &byID, &byKnd, &confirmedAt); err != nil {
			return nil, fmt.Errorf("source coverage: scan %s: %w", sourceID, err)
		}
		r.Coverage = domain.HistoryCoverage(cov)
		if byID != "" {
			r.ConfirmedBy = domain.PrincipalRef{ID: byID, Kind: domain.PrincipalKind(byKnd)}
		}
		if confirmedAt != nil {
			r.ConfirmedAt = confirmedAt.UTC()
		}
		r.ConnectedAt, r.DraftedAt = r.ConnectedAt.UTC(), r.DraftedAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("source coverage: list %s: %w", sourceID, err)
	}
	return out, nil
}
