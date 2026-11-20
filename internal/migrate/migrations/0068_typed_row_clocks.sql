-- 0068_typed_row_clocks.sql — typed-row clocks and identity columns (ADR-0161 D5, D11;
-- ENG-2319, M1-T2).
-- cambrian:not-destructive: adds columns and a log table; no row is changed or dropped.
-- ADDITIVE: an older binary neither writes nor reads the new columns; its inserts get
-- NULL clocks with clocks_backfill_pending = false, which reads as "unknown".
--
-- Until now a typed row's mapping and source revision lived only inside its source_ref
-- (`<base>@r<mapping revision>#<source revision>`, legacy `@r<n>`), and the time Cambrian
-- learned the value was only on the evidence row. ADR-0161 D5 makes them typed columns
-- on observations and events, so the as-of reads (D6) can filter on them:
--
--   mapping_revision    the ingress mapping revision that wrote the row (NULL: none or unknown)
--   source_revision     the evidence revision the row was projected from (NULL: unknown)
--   unit                observations only: the unit of the stored value; '' = the property
--                       declares no unit; NULL = written before this migration (unknown)
--   learned_at          when Cambrian received the value = evidence.ingested_at, set by the
--                       store inside the insert; NULL only on pre-migration rows whose
--                       evidence row is gone (unknown, never guessed)
--   source_recorded_at  when the SOURCE system recorded the value, where the mapping
--                       declares it (ADR-0161 revision 4); NULL when the source gives none
--   applied_at          is the existing created_at — no second column.
--
-- Existing rows get their clocks from a background backfill (D11), not from this file:
-- an UPDATE of the partitioned observations table inside a migration would hold the
-- boot lock for as long as the table is large. clocks_backfill_pending marks the rows the
-- backfill still owes: the column is added with DEFAULT true, so every EXISTING row
-- reads true (a catalog-only default, no rewrite), and the default is then switched to
-- false, so every row written from now on is complete at insert. The backfill walks
-- each table by primary key in batches and records its cursor in typed_row_clock_backfill,
-- so a restart resumes where it stopped.
--
-- Rollback: DROP TABLE typed_row_clock_backfill;
--   ALTER TABLE observations DROP COLUMN mapping_revision, DROP COLUMN source_revision,
--     DROP COLUMN unit, DROP COLUMN learned_at, DROP COLUMN source_recorded_at,
--     DROP COLUMN clocks_backfill_pending;
--   ALTER TABLE events DROP COLUMN mapping_revision, DROP COLUMN source_revision,
--     DROP COLUMN learned_at, DROP COLUMN source_recorded_at, DROP COLUMN clocks_backfill_pending;

ALTER TABLE observations ADD COLUMN IF NOT EXISTS mapping_revision INTEGER;
ALTER TABLE observations ADD COLUMN IF NOT EXISTS source_revision TEXT;
ALTER TABLE observations ADD COLUMN IF NOT EXISTS unit TEXT;
ALTER TABLE observations ADD COLUMN IF NOT EXISTS learned_at TIMESTAMPTZ;
ALTER TABLE observations ADD COLUMN IF NOT EXISTS source_recorded_at TIMESTAMPTZ;
ALTER TABLE observations ADD COLUMN IF NOT EXISTS clocks_backfill_pending BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE observations ALTER COLUMN clocks_backfill_pending SET DEFAULT false;

ALTER TABLE events ADD COLUMN IF NOT EXISTS mapping_revision INTEGER;
ALTER TABLE events ADD COLUMN IF NOT EXISTS source_revision TEXT;
ALTER TABLE events ADD COLUMN IF NOT EXISTS learned_at TIMESTAMPTZ;
ALTER TABLE events ADD COLUMN IF NOT EXISTS source_recorded_at TIMESTAMPTZ;
ALTER TABLE events ADD COLUMN IF NOT EXISTS clocks_backfill_pending BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE events ALTER COLUMN clocks_backfill_pending SET DEFAULT false;

-- The backfill's resumable cursor, one row per typed table: the last primary key it
-- finished (observations: the id as text; events: the id), and when it reached the end.
CREATE TABLE IF NOT EXISTS typed_row_clock_backfill (
	table_name TEXT PRIMARY KEY CHECK (table_name IN ('observations', 'events')),
	cursor     TEXT NOT NULL DEFAULT '',
	rows_done  BIGINT NOT NULL DEFAULT 0,
	done_at    TIMESTAMPTZ,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
