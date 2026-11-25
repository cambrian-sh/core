-- 0094_object_table_rebuilds.sql — object-table rebuilds run as a resumable background job
-- (ENG-1114, owner decision 2026-11-24: option b, an in-place background job with a
-- persisted cursor that resumes on boot).
-- cambrian:not-destructive: creates one new, empty table; no stored row is changed or dropped.
-- ADDITIVE: an older binary neither reads nor writes it (it rebuilds inline, as before).
--
-- An ontology change that makes an object table stale (ADR-0149 D3: its declarations
-- fingerprint differs from object_table_builds) records one row here in the declarations
-- transaction, and the rebuild walks the table's objects in the background:
--
--   table_name          the stale objects_<kind> table (one job per table)
--   target_hash         the Table.Hash the walk builds towards; a later change of the same
--                       table writes its own hash and resets the cursor (the last change wins)
--   changed_properties  the properties whose stored values may be stale until the walk ends;
--                       '*' = every property and the row's existence (a new table, a row-format
--                       bump, a kind-level change, or a boot that cannot tell)
--   cursor_ns,          the last (namespace, entity) the walk committed, in byte order; the
--   cursor_entity       walk resumes after it (an object up to it is rebuilt)
--   done, total         objects walked and objects to walk, for progress
--   last_error          the walk's last failure, '' while it is healthy
--
-- Reads of a changed property of a table with a row here are refused ("rebuilding, n of m");
-- the row is deleted, with object_table_builds recording target_hash, when the walk ends.
--
-- Rollback: DROP TABLE object_table_rebuilds;

CREATE TABLE IF NOT EXISTS object_table_rebuilds (
	table_name         TEXT PRIMARY KEY,
	target_hash        TEXT NOT NULL,
	changed_properties TEXT[] NOT NULL DEFAULT '{}',
	cursor_ns          TEXT NOT NULL DEFAULT '',
	cursor_entity      TEXT NOT NULL DEFAULT '',
	done               BIGINT NOT NULL DEFAULT 0,
	total              BIGINT NOT NULL DEFAULT 0,
	last_error         TEXT NOT NULL DEFAULT '',
	started_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
