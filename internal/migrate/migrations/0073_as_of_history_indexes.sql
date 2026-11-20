-- 0073_as_of_history_indexes.sql — history indexes for the as-of object reads and the
-- pre-retraction state of a link (ADR-0161 D6; ENG-2328, M1-T9).
-- cambrian:not-destructive: adds indexes and one nullable column; no row is changed or dropped.
-- ADDITIVE. Rollback: DROP INDEX idx_observations_entity_applied, idx_observations_learned,
--   idx_observations_ns_time, idx_links_from_relation_recorded;
--   ALTER TABLE links DROP COLUMN prior_state;
--
-- As-of reads (GetObject / ListObjects as of T, series reads, the batched point-in-time read)
-- are computed from the typed rows; owner decision 2026-11-20: no history table and no second
-- store. The indexes ADR-0161 D6 names make them resolve through history:
--   observations (namespace, entity_id, predicate, applied_at)  — applied_at is created_at
--   observations (learned_at)
--   retirement log (source_ref, at)                             — 0070 already has it
--   links (from, relation, recorded_at)
-- plus observations (namespace, occurred_at), the event-time-window bound of an as-of list
-- ("objects with a value whose event time falls in the window"), which no existing index
-- serves (idx_observations_entity_time leads with entity_id).
--
-- links.prior_state: a retraction overwrote links.state with 'retracted', so whether a
-- retracted link had been CONFIRMED before — what an as-of read at a time before the
-- retraction must know — was lost. The retraction statements now keep it here
-- (PgLinkStore.RetractLink / RetractByProducer). Rows retracted before this migration keep
-- NULL: unknown, and an as-of read does not count them as confirmed (fail-closed), never
-- guessed from the mechanism.

CREATE INDEX IF NOT EXISTS idx_observations_entity_applied
	ON observations (namespace_id, entity_id, predicate, created_at);
CREATE INDEX IF NOT EXISTS idx_observations_learned
	ON observations (learned_at);
CREATE INDEX IF NOT EXISTS idx_observations_ns_time
	ON observations (namespace_id, occurred_at);
CREATE INDEX IF NOT EXISTS idx_links_from_relation_recorded
	ON links (namespace_id, from_ref, relation, recorded_at);

ALTER TABLE links ADD COLUMN IF NOT EXISTS prior_state TEXT;
