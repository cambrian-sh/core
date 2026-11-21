-- 0080_typed_row_identity_switch.sql — typed-row identity as typed columns, step 2b
-- (ADR-0147 D17 option (a), owner decision 2026-11-21; ENG-2475).
-- cambrian:destructive
-- DESTRUCTIVE: drops source_ref from observations, events, typed_row_retirements and
-- typed_row_retirement_log, and the 0078 progress column and table. The runner snapshots a
-- database with history first (AGENTS.md §2.8, migrate/destructive.go).
--
-- 0079 made and verified every row's identity parts. This file moves the identity onto them:
--
--   - the unique identity indexes become observations_identity_uniq (namespace_id, base_ref,
--     revision, key, text, occurred_at) and events_identity_uniq (the same without
--     occurred_at), over the parts' non-NULL forms. The expressions are exactly
--     objects.IdentityRevision / IdentityKey / IdentityRevisionText, the ON CONFLICT target
--     the store writes (objects.IdentityConflictTarget;
--     TestMigration0080_IndexesMatchTheConflictTargets pins the text). The text expression
--     reads source_revision only when there is no key: a row written before D17 keeps its
--     digest's hex in source_revision beside the key, a row written after keeps only the key
--     (the writers store a digest once), and both have the same identity. Built in this
--     transaction (CREATE INDEX CONCURRENTLY cannot run inside one, and the old unique index
--     must not be dropped before the new one exists): it blocks typed-row writes for the
--     build, at boot, before the kernel serves.
--   - the retirement tables are keyed on the same parts (0079 filled them): primary key
--     (namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text),
--     the log's history index likewise.
--   - source_ref goes from all four tables; the 0078 trigger, its split function, its
--     progress column and table, and 0079's split function go with it. Every external form
--     of the identity is rendered from the parts (domain.TypedRowIdentity.SourceRef).
--
-- Dropping a column frees no space by itself (Postgres marks it dropped): the bytes of
-- source_ref, and the redundant digest hex of pre-D17 rows, are reclaimed only when a row is
-- rewritten (VACUUM FULL or pg_repack, an operator's choice). The indexes are rebuilt here,
-- so their saving is immediate.
--
-- Rollback (after a snapshot restore is not wanted): re-add source_ref TEXT NOT NULL DEFAULT ''
-- to the four tables, fill it with the rendering of the parts (objects.SourceRefSQL on the
-- typed rows; base_ref || CASE WHEN mapping_revision > 0 THEN '@r' || mapping_revision ||
-- COALESCE('#' || COALESCE(NULLIF(encode(source_revision_key, 'hex'), ''),
-- NULLIF(source_revision_text, '')), '') ELSE '' END on the retirement tables) — lossless by
-- 0079's verification — and recreate the 0014 / 0037 / 0070 indexes and keys.

DROP TRIGGER IF EXISTS typed_row_identity_split ON observations;
DROP TRIGGER IF EXISTS typed_row_identity_split ON events;
DROP FUNCTION IF EXISTS typed_row_identity_split();

ALTER TABLE observations ALTER COLUMN base_ref SET DEFAULT '';
ALTER TABLE observations ALTER COLUMN base_ref SET NOT NULL;
ALTER TABLE events ALTER COLUMN base_ref SET DEFAULT '';
ALTER TABLE events ALTER COLUMN base_ref SET NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS observations_identity_uniq
	ON observations (namespace_id, base_ref, (COALESCE(mapping_revision, 0)), (COALESCE(source_revision_key, ''::bytea)), (CASE WHEN source_revision_key IS NULL THEN COALESCE(source_revision, '') ELSE '' END), occurred_at)
	WHERE base_ref <> '';
CREATE UNIQUE INDEX IF NOT EXISTS events_identity_uniq
	ON events (namespace_id, base_ref, (COALESCE(mapping_revision, 0)), (COALESCE(source_revision_key, ''::bytea)), (CASE WHEN source_revision_key IS NULL THEN COALESCE(source_revision, '') ELSE '' END))
	WHERE base_ref <> '';

DROP INDEX IF EXISTS observations_source_ref_uniq;
DROP INDEX IF EXISTS events_source_ref_uniq;
ALTER TABLE observations DROP COLUMN IF EXISTS source_ref;
ALTER TABLE observations DROP COLUMN IF EXISTS identity_backfill_pending;
ALTER TABLE events DROP COLUMN IF EXISTS source_ref;
ALTER TABLE events DROP COLUMN IF EXISTS identity_backfill_pending;
DROP TABLE IF EXISTS typed_row_identity_backfill;

ALTER TABLE typed_row_retirements ALTER COLUMN base_ref SET NOT NULL;
ALTER TABLE typed_row_retirements ADD CONSTRAINT typed_row_retirements_base_ref_check CHECK (base_ref <> '');
ALTER TABLE typed_row_retirements DROP CONSTRAINT IF EXISTS typed_row_retirements_pkey;
ALTER TABLE typed_row_retirements ADD CONSTRAINT typed_row_retirements_pkey
	PRIMARY KEY (namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text);
ALTER TABLE typed_row_retirements DROP COLUMN IF EXISTS source_ref;

DROP INDEX IF EXISTS typed_row_retirement_log_ref_at;
ALTER TABLE typed_row_retirement_log ALTER COLUMN base_ref SET NOT NULL;
ALTER TABLE typed_row_retirement_log ADD CONSTRAINT typed_row_retirement_log_base_ref_check CHECK (base_ref <> '');
ALTER TABLE typed_row_retirement_log DROP COLUMN IF EXISTS source_ref;
-- The history index ADR-0161 D6 names, on the identity's parts.
CREATE INDEX IF NOT EXISTS typed_row_retirement_log_identity_at
	ON typed_row_retirement_log (namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text, at, id);

DROP FUNCTION IF EXISTS typed_row_identity_parts(text);
