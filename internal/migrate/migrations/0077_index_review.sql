-- 0077_index_review.sql — index review of the evidence and typed-row tables (ENG-2446).
-- cambrian:not-destructive: drops one redundant index and adds two; no row is changed or dropped.
-- Rollback: CREATE INDEX idx_evidence_source ON evidence (namespace_id, source_id, source_key);
--   DROP INDEX idx_observations_evidence, idx_events_evidence;
--
-- idx_evidence_source (namespace_id, source_id, source_key) is the exact leading prefix of
-- the unique evidence_source_revision_unique (namespace_id, source_id, source_key,
-- source_revision), which serves every statement the narrower one did
-- (LatestBySourceKey: equality on the three columns, newest first). Dropped.
--
-- observations.evidence_id and events.evidence_id had no index, so erasure's cascade
-- (erasure_typed_rows.go: `WHERE evidence_id = ANY($1)` on both tables, ADR-0137) and
-- every per-delivery read scanned the whole table. Added. Not partial: the statements
-- match an array parameter, which cannot prove an `evidence_id <> ''` predicate.
--
-- Not changed here: idx_observations_learned (learned_at) — ADR-0161 D6 names it for the
-- as-of reads; dropping it needs that ADR amended first.

DROP INDEX IF EXISTS idx_evidence_source;
CREATE INDEX IF NOT EXISTS idx_observations_evidence ON observations (evidence_id);
CREATE INDEX IF NOT EXISTS idx_events_evidence ON events (evidence_id);
