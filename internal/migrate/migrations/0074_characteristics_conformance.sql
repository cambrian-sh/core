-- 0074_characteristics_conformance.sql — characteristics and conformance evaluations
-- (ADR-0161 D3, D12; ENG-2327, M1-T8).
-- cambrian:not-destructive: two new tables; nothing existing is changed or dropped.
-- ADDITIVE: older binaries never read or write them.
--
-- characteristics: append-only specification versions on a (kind, property) — target,
-- LSL, USL (NUMERIC, so limits compare exactly with decimal values, D2), type, validity
-- dates, applicability selectors and level (the specificity order is data). A correction
-- is a new version of the same id; no row is ever updated.
--
-- conformance_evaluations: append-only judgements of stored observations. Each names
-- the characteristic version and the applicability inputs it used; re-judging (an
-- applicability input arrived later) appends a row that supersedes the previous one,
-- which stays. Erased with the judged observation's evidence (ADR-0137 cascade, D12) —
-- deleted explicitly by the erasure store, hence no foreign key.
--
-- IDEMPOTENT (IF NOT EXISTS). Rollback: DROP TABLE IF EXISTS conformance_evaluations;
-- DROP TABLE IF EXISTS characteristics;

CREATE TABLE IF NOT EXISTS characteristics (
    id            TEXT NOT NULL,
    version       INTEGER NOT NULL,
    namespace_id  TEXT NOT NULL,
    kind          TEXT NOT NULL,
    property      TEXT NOT NULL,
    name          TEXT NOT NULL DEFAULT '',
    level         TEXT NOT NULL,
    selectors     JSONB NOT NULL DEFAULT '[]'::jsonb,
    type          TEXT NOT NULL,
    target        NUMERIC,
    lsl           NUMERIC,
    usl           NUMERIC,
    valid_from    TIMESTAMPTZ,
    valid_to      TIMESTAMPTZ,
    recorded_at   TIMESTAMPTZ NOT NULL,
    recorded_by   TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (id, version)
);

CREATE INDEX IF NOT EXISTS idx_characteristics_scope
    ON characteristics (namespace_id, kind, property);

CREATE TABLE IF NOT EXISTS conformance_evaluations (
    id                      TEXT PRIMARY KEY,
    seq                     BIGSERIAL NOT NULL,
    namespace_id            TEXT NOT NULL,
    entity_id               TEXT NOT NULL,
    kind                    TEXT NOT NULL DEFAULT '',
    property                TEXT NOT NULL,
    observation_ref         TEXT NOT NULL,
    evidence_id             TEXT NOT NULL DEFAULT '',
    value                   NUMERIC NOT NULL,
    observed_at             TIMESTAMPTZ NOT NULL,
    verdict                 TEXT NOT NULL,
    characteristic_id       TEXT NOT NULL DEFAULT '',
    characteristic_version  INTEGER NOT NULL DEFAULT 0,
    characteristic_label    TEXT NOT NULL DEFAULT '',
    candidates              JSONB NOT NULL DEFAULT '[]'::jsonb,
    inputs                  JSONB NOT NULL DEFAULT '{}'::jsonb,
    supersedes              TEXT NOT NULL DEFAULT '',
    evaluated_at            TIMESTAMPTZ NOT NULL
);

-- The object page's read (the current value's latest evaluation) and the evaluator's
-- re-judging read (each observation's latest evaluation of an entity).
CREATE INDEX IF NOT EXISTS idx_conformance_evaluations_entity
    ON conformance_evaluations (namespace_id, entity_id, property, evidence_id, observed_at, seq);
CREATE INDEX IF NOT EXISTS idx_conformance_evaluations_observation
    ON conformance_evaluations (namespace_id, observation_ref, seq);
-- The ADR-0137 erasure cascade deletes by evidence.
CREATE INDEX IF NOT EXISTS idx_conformance_evaluations_evidence
    ON conformance_evaluations (evidence_id);
