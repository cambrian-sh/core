-- 0078_typed_row_identity_columns.sql — typed-row identity as typed columns, step 1 of 2
-- (ADR-0147 D17 option (a), owner decision 2026-11-21; ENG-2472).
-- cambrian:not-destructive: adds nullable columns, a progress table and an insert trigger; no existing row is changed.
-- ADDITIVE: an older binary neither writes nor reads the new columns; the trigger fills them
-- on every insert whatever the writer.
--
-- A typed row's identity is packed into one string, source_ref = `<base>@r<mapping
-- revision>#<source revision>` (ADR-0147 D2), ~136 B per row in the storage baseline
-- (R-20261121T012816Z-storage-baseline), stored in the row and again in its unique index,
-- while mapping_revision and source_revision (0068) already store two of its parts. D17
-- stores the identity as typed columns and renders the string at the edge with
-- domain.QualifySourceRef. This migration is the additive, resumable half:
--
--   base_ref             the revision-independent part (the whole ref for a ref that is
--                        not revision-qualified)
--   source_revision_key  the source revision as 32 bytes when it is a 64-hex SHA-256
--                        (every evidence digest); NULL otherwise — a change-log id or a
--                        legacy value stays in the existing source_revision text column
--   identity_backfill_pending  true on every row that existed before this migration
--                        (a catalog-only default, then switched to false), cleared when
--                        the row is filled. Migration 0079 (ENG-2475) fills and verifies
--                        every pending row in one pass before 0080 drops source_ref, so
--                        typed_row_identity_backfill (a cursor table for a batched walker)
--                        is never written; 0080 drops it and this column.
--
-- Rows written from now on get the columns from a BEFORE INSERT trigger computing them from
-- source_ref with the same rule as domain.ParseRevisionQualifiedRef (the 0068 backfill's
-- pattern), so the per-row writer, the chunk merge and any older binary all fill them.
-- The trigger is transitional: step 2 (0079, which fills and verifies every row and refuses
-- while any row's parts differ from its source_ref; then 0080, destructive) moves the unique
-- identity indexes and the retirement key onto the typed columns, has the writers set them
-- directly, drops the trigger and drops source_ref.
--
-- Rollback: DROP TRIGGER typed_row_identity_split ON observations;
--   DROP TRIGGER typed_row_identity_split ON events; DROP FUNCTION typed_row_identity_split();
--   DROP TABLE typed_row_identity_backfill;
--   ALTER TABLE observations DROP COLUMN base_ref, DROP COLUMN source_revision_key,
--     DROP COLUMN identity_backfill_pending;
--   ALTER TABLE events DROP COLUMN base_ref, DROP COLUMN source_revision_key,
--     DROP COLUMN identity_backfill_pending;

ALTER TABLE observations ADD COLUMN IF NOT EXISTS base_ref TEXT;
ALTER TABLE observations ADD COLUMN IF NOT EXISTS source_revision_key BYTEA;
ALTER TABLE observations ADD COLUMN IF NOT EXISTS identity_backfill_pending BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE observations ALTER COLUMN identity_backfill_pending SET DEFAULT false;

ALTER TABLE events ADD COLUMN IF NOT EXISTS base_ref TEXT;
ALTER TABLE events ADD COLUMN IF NOT EXISTS source_revision_key BYTEA;
ALTER TABLE events ADD COLUMN IF NOT EXISTS identity_backfill_pending BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE events ALTER COLUMN identity_backfill_pending SET DEFAULT false;

CREATE TABLE IF NOT EXISTS typed_row_identity_backfill (
	table_name TEXT PRIMARY KEY CHECK (table_name IN ('observations', 'events')),
	cursor     TEXT NOT NULL DEFAULT '',
	rows_done  BIGINT NOT NULL DEFAULT 0,
	done_at    TIMESTAMPTZ,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The split, as ParseRevisionQualifiedRef: the LAST "@r" followed by 1-9 digits (> 0) and
-- an optional non-empty "#<source revision>".
CREATE OR REPLACE FUNCTION typed_row_identity_split() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
	m TEXT[];
	srev TEXT;
BEGIN
	m := regexp_match(NEW.source_ref, '^(.+)@r([0-9]{1,9})(#(.+))?$');
	IF m IS NOT NULL AND m[2]::int > 0 THEN
		NEW.base_ref := m[1];
		srev := m[4];
	ELSE
		NEW.base_ref := NEW.source_ref;
		srev := NULL;
	END IF;
	NEW.source_revision_key := CASE WHEN srev ~ '^[0-9a-f]{64}$' THEN decode(srev, 'hex') END;
	NEW.identity_backfill_pending := false;
	RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS typed_row_identity_split ON observations;
CREATE TRIGGER typed_row_identity_split BEFORE INSERT ON observations
	FOR EACH ROW EXECUTE FUNCTION typed_row_identity_split();
DROP TRIGGER IF EXISTS typed_row_identity_split ON events;
CREATE TRIGGER typed_row_identity_split BEFORE INSERT ON events
	FOR EACH ROW EXECUTE FUNCTION typed_row_identity_split();
