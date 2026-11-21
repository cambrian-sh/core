package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
)

// PgConformanceStore is the conformance storage port (ADR-0161 D3, D13;
// tables characteristics and conformance_evaluations, migration 0074;
// ENG-2327). Both tables are append-only: nothing here updates or deletes a
// row (the erasure store deletes evaluations by evidence, D12).
type PgConformanceStore struct{ pool *pgxpool.Pool }

// NewPgConformanceStore returns the store over pool.
func NewPgConformanceStore(pool *pgxpool.Pool) *PgConformanceStore {
	return &PgConformanceStore{pool: pool}
}

var _ domain.ConformanceStore = (*PgConformanceStore)(nil)

// RecordCharacteristic appends c as the next version of its id. The version
// is taken under a transaction-scoped advisory lock on the id, so two writers
// of the same characteristic cannot both take version n.
func (s *PgConformanceStore) RecordCharacteristic(ctx context.Context, c domain.Characteristic) (domain.Characteristic, error) {
	c.Namespace = orDefaultNamespace(c.Namespace)
	if err := c.Normalize(); err != nil {
		return domain.Characteristic{}, err
	}
	if c.RecordedAt.IsZero() {
		c.RecordedAt = time.Now().UTC()
	}
	c.RecordedAt = c.RecordedAt.UTC().Truncate(time.Microsecond)
	sel, err := json.Marshal(c.Selectors)
	if err != nil {
		return domain.Characteristic{}, fmt.Errorf("characteristic: selectors: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Characteristic{}, fmt.Errorf("characteristic: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('characteristic:' || $1))`, c.ID); err != nil {
		return domain.Characteristic{}, fmt.Errorf("characteristic: lock %s: %w", c.ID, err)
	}
	latest, err := scanCharacteristics(ctx, tx, characteristicSelect+` WHERE id = $1 ORDER BY version DESC LIMIT 1`, c.ID)
	if err != nil {
		return domain.Characteristic{}, err
	}
	if len(latest) == 1 {
		if latest[0].SameSpec(c) {
			return latest[0], nil // an unchanged re-record appends nothing
		}
		c.Version = latest[0].Version + 1
	} else {
		c.Version = 1
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO characteristics (id, version, namespace_id, kind, property, name, level, selectors, type,
       target, lsl, usl, valid_from, valid_to, recorded_at, recorded_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::numeric, $11::numeric, $12::numeric, $13, $14, $15, $16)`,
		c.ID, c.Version, c.Namespace, c.Kind, c.Property, c.Name, string(c.Level), sel, string(c.Type),
		nullDecimal(c.Target), nullDecimal(c.LSL), nullDecimal(c.USL), utcPtr(c.ValidFrom), utcPtr(c.ValidTo),
		c.RecordedAt, c.RecordedBy); err != nil {
		return domain.Characteristic{}, fmt.Errorf("characteristic: insert %s v%d: %w", c.ID, c.Version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Characteristic{}, fmt.Errorf("characteristic: commit: %w", err)
	}
	return c, nil
}

// Characteristics returns every version on (kind, property) by id, version.
func (s *PgConformanceStore) Characteristics(ctx context.Context, namespace, kind, property string) ([]domain.Characteristic, error) {
	return scanCharacteristics(ctx, s.pool, characteristicSelect+`
 WHERE namespace_id = $1 AND ($2 = '' OR kind = $2) AND ($3 = '' OR property = $3)
 ORDER BY kind, property, id, version`, orDefaultNamespace(namespace), kind, property)
}

const characteristicSelect = `
SELECT id, version, namespace_id, kind, property, name, level, selectors, type,
       COALESCE(target::text, ''), COALESCE(lsl::text, ''), COALESCE(usl::text, ''),
       valid_from, valid_to, recorded_at, recorded_by
  FROM characteristics`

type conformanceQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func scanCharacteristics(ctx context.Context, q conformanceQuerier, sql string, args ...any) ([]domain.Characteristic, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("characteristics: read: %w", err)
	}
	defer rows.Close()
	var out []domain.Characteristic
	for rows.Next() {
		var (
			c           domain.Characteristic
			level, typ  string
			sel         []byte
			from, until *time.Time
		)
		if err := rows.Scan(&c.ID, &c.Version, &c.Namespace, &c.Kind, &c.Property, &c.Name, &level, &sel, &typ,
			&c.Target, &c.LSL, &c.USL, &from, &until, &c.RecordedAt, &c.RecordedBy); err != nil {
			return nil, fmt.Errorf("characteristics: scan: %w", err)
		}
		c.Level, c.Type = domain.CharacteristicLevel(level), domain.CharacteristicType(typ)
		if err := json.Unmarshal(sel, &c.Selectors); err != nil {
			return nil, fmt.Errorf("characteristic %s v%d: selectors: %w", c.ID, c.Version, err)
		}
		if len(c.Selectors) == 0 {
			c.Selectors = nil
		}
		c.ValidFrom, c.ValidTo = utcPtr(from), utcPtr(until)
		c.RecordedAt = c.RecordedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

// RecordEvaluation appends e, idempotent on its deterministic id.
func (s *PgConformanceStore) RecordEvaluation(ctx context.Context, e domain.ConformanceEvaluation) (bool, error) {
	e.Namespace = orDefaultNamespace(e.Namespace)
	if e.ObservationRef == "" || e.EntityID == "" || e.Property == "" {
		return false, fmt.Errorf("conformance evaluation: entity, property and observation are required")
	}
	switch e.Verdict {
	case domain.VerdictInSpec, domain.VerdictOutOfSpec, domain.VerdictAmbiguous, domain.VerdictNotApplicable:
	default:
		return false, fmt.Errorf("conformance evaluation: verdict %q is not known", e.Verdict)
	}
	value, err := domain.ParseDecimal(e.Value)
	if err != nil {
		return false, fmt.Errorf("conformance evaluation: value: %w", err)
	}
	if e.ID == "" {
		e.ID = domain.ConformanceEvaluationID(e)
	}
	// An unset EvaluatedAt is stamped by the database clock, the clock every
	// as-of read compares against (ADR-0161 D6, ENG-2582): a host clock ahead
	// of or behind it would let an as-of read at a database boundary show an
	// evaluation recorded after it, or hide one recorded before.
	var evaluatedAt any
	if !e.EvaluatedAt.IsZero() {
		evaluatedAt = e.EvaluatedAt.UTC()
	}
	cands := e.Candidates
	if cands == nil {
		cands = []domain.CharacteristicRef{}
	}
	candJSON, err := json.Marshal(cands)
	if err != nil {
		return false, err
	}
	inputs := e.Inputs
	if inputs == nil {
		inputs = map[string]string{}
	}
	inJSON, err := json.Marshal(inputs)
	if err != nil {
		return false, err
	}
	tag, err := s.pool.Exec(ctx, `
INSERT INTO conformance_evaluations (id, namespace_id, entity_id, kind, property, observation_ref, evidence_id,
       value, observed_at, verdict, characteristic_id, characteristic_version, characteristic_label,
       candidates, inputs, supersedes, evaluated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::numeric, $9, $10, $11, $12, $13, $14, $15, $16,
        COALESCE($17::timestamptz, clock_timestamp()))
ON CONFLICT (id) DO NOTHING`,
		e.ID, e.Namespace, e.EntityID, e.Kind, e.Property, e.ObservationRef, string(e.EvidenceID),
		value, e.ObservedAt.UTC().Truncate(time.Microsecond), string(e.Verdict), e.Characteristic.ID,
		e.Characteristic.Version, e.Characteristic.Label, candJSON, inJSON, e.Supersedes, evaluatedAt)
	if err != nil {
		return false, fmt.Errorf("conformance evaluation %s: %w", e.ObservationRef, err)
	}
	return tag.RowsAffected() == 1, nil
}

// evaluationColumns is the column list scanConformanceEvaluation reads, in
// order, over conformance_evaluations aliased ce.
const evaluationColumns = `ce.id, ce.namespace_id, ce.entity_id, ce.kind, ce.property, ce.observation_ref, ce.evidence_id,
       ce.value::text, ce.observed_at, ce.verdict, ce.characteristic_id, ce.characteristic_version,
       ce.characteristic_label, ce.candidates, ce.inputs, ce.supersedes, ce.evaluated_at`

// LatestEvaluations returns each judged observation's latest evaluation.
func (s *PgConformanceStore) LatestEvaluations(ctx context.Context, namespace, entityID string) ([]domain.ConformanceEvaluation, error) {
	return s.evaluations(ctx, `SELECT DISTINCT ON (ce.property, ce.observation_ref) `+evaluationColumns+`
  FROM conformance_evaluations ce
 WHERE ce.namespace_id = $1 AND ce.entity_id = $2
 ORDER BY ce.property, ce.observation_ref, ce.seq DESC`, orDefaultNamespace(namespace), entityID)
}

// Evaluations returns one observation's evaluations, oldest first.
func (s *PgConformanceStore) Evaluations(ctx context.Context, namespace, observationRef string) ([]domain.ConformanceEvaluation, error) {
	return s.evaluations(ctx, `SELECT `+evaluationColumns+`
  FROM conformance_evaluations ce
 WHERE ce.namespace_id = $1 AND ce.observation_ref = $2
 ORDER BY ce.seq`, orDefaultNamespace(namespace), observationRef)
}

func (s *PgConformanceStore) evaluations(ctx context.Context, sql string, args ...any) ([]domain.ConformanceEvaluation, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("conformance evaluations: read: %w", err)
	}
	defer rows.Close()
	var out []domain.ConformanceEvaluation
	for rows.Next() {
		e, err := scanConformanceEvaluation(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// scanConformanceEvaluation decodes one row of evaluationColumns.
func scanConformanceEvaluation(scan func(dest ...any) error) (domain.ConformanceEvaluation, error) {
	var (
		e                domain.ConformanceEvaluation
		evidence, verd   string
		cands, inputs    []byte
		observed, judged time.Time
	)
	if err := scan(&e.ID, &e.Namespace, &e.EntityID, &e.Kind, &e.Property, &e.ObservationRef, &evidence,
		&e.Value, &observed, &verd, &e.Characteristic.ID, &e.Characteristic.Version, &e.Characteristic.Label,
		&cands, &inputs, &e.Supersedes, &judged); err != nil {
		return e, fmt.Errorf("conformance evaluation: scan: %w", err)
	}
	e.EvidenceID, e.Verdict = domain.EvidenceID(evidence), domain.ConformanceVerdict(verd)
	e.ObservedAt, e.EvaluatedAt = observed.UTC(), judged.UTC()
	if err := json.Unmarshal(cands, &e.Candidates); err != nil {
		return e, fmt.Errorf("conformance evaluation %s: candidates: %w", e.ID, err)
	}
	if len(e.Candidates) == 0 {
		e.Candidates = nil
	}
	if err := json.Unmarshal(inputs, &e.Inputs); err != nil {
		return e, fmt.Errorf("conformance evaluation %s: inputs: %w", e.ID, err)
	}
	if len(e.Inputs) == 0 {
		e.Inputs = nil
	}
	return e, nil
}

func nullDecimal(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
