-- 0085_index_review_tables.sql — index review of the typed-row, identity and link tables (ENG-2468).
-- cambrian:not-destructive: drops one redundant index and replaces another; no row is changed or dropped.
-- Rollback: CREATE INDEX idx_entities_id ON entities (id);
--   DROP INDEX idx_links_evidence;
--   DROP INDEX idx_links_supporting_evidence;
--   CREATE INDEX idx_links_supporting_evidence ON links USING gin (supporting_evidence)
--     WHERE supporting_evidence <> '{}'::uuid[];
--
-- idx_entities_id (id) was kept by 0048 for "id-only lookups (identity scans, lineage joins)".
-- Every statement that reads entities now filters namespace_id too (entity_store.go,
-- identity_scan_source.go, query_plane_listing.go, objects/get.go, objects/history.go,
-- objects/state.go, ontology/violations.go), so the primary key (namespace_id, id) serves
-- them. Dropped.
--
-- idx_links_supporting_evidence was partial: WHERE supporting_evidence <> '{}'. Its one
-- reader is erasure's link delete (erasure_store.go: `evidence_id = ANY(...) OR
-- supporting_evidence && ...`). The planner cannot prove that `a && x` implies `a <> '{}'`,
-- so the partial index never served it, and links.evidence_id had no index at all. The
-- delete scanned the whole links table for every erasure (EXPLAIN with enable_seqscan=off
-- still chose a seq scan). The GIN index is now whole-table, which an empty array adds
-- almost nothing to, and links.evidence_id gets a btree. The delete becomes a BitmapOr of
-- the two.
--
-- Reviewed and kept, each with its readers:
--   idx_observations_entity_time / _entity_applied (ADR-0161 D6), _ns_time (the as-of
--     list's event-window bound, objects/asof_list.go), _evidence (erasure), _learned
--     (owner decision 2026-11-21: kept for ADR-0161 D6 until a "received since" reader exists).
--   events: idx_events_type_time (catalog listing by type), idx_events_evidence (erasure).
--   event_roles: the primary key (by event) and idx_event_roles_entity (by entity).
--   entities: idx_entities_kind (identity scans and violations by kind).
--   links: idx_links_from_relation_recorded (as-of reads), the confirmed and candidate
--     partial indexes on from/to, _review, _producer (retract by producer),
--     _confirmations and _answers (the review inbox), _row_classified and _supported
--     (the objects reader's fence probes). idx_links_from overlaps the leading columns of
--     idx_links_from_relation_recorded but holds only live confirmed links, the rows its
--     readers ask for; kept.
--   typed_row_retirement_log_identity_at: NotRetiredAt and the erasure delete.

DROP INDEX IF EXISTS idx_entities_id;
DROP INDEX IF EXISTS idx_links_supporting_evidence;
CREATE INDEX IF NOT EXISTS idx_links_supporting_evidence ON links USING gin (supporting_evidence);
CREATE INDEX IF NOT EXISTS idx_links_evidence ON links (evidence_id);
