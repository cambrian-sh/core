-- 0071_observation_measurement.sql — measurement context on observations (ADR-0161 D4;
-- ENG-2325, M1-T7).
-- cambrian:not-destructive: adds a nullable column; no row is changed or dropped.
-- ADDITIVE (catalog-only: a nullable column without a default rewrites nothing).
-- Rollback: ALTER TABLE observations DROP COLUMN measurement;
--
-- How an observed value was measured: instrument and its calibration / MSA status by
-- reference, method, sample, repeat, aggregation window and statistic, n, spread,
-- uncertainty with its kind, detection limits (domain.MeasurementContext, validated by the
-- store before the insert). NULL = not stated, which is every row written before this
-- migration and every row whose mapping declares no measurement. JSONB rather than one
-- column per field: the fields are optional and read together with the value. The
-- instrument filter ("all by gauge G7") runs inside an entity's history read, which the
-- (namespace, entity, predicate) indexes already bound, so no index is added here: a
-- plain CREATE INDEX on the partitioned observations table would block writes while it
-- scans, and CONCURRENTLY is not available on a partitioned table.

ALTER TABLE observations ADD COLUMN IF NOT EXISTS measurement JSONB;

