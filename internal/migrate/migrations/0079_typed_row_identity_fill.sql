-- 0079_typed_row_identity_fill.sql — typed-row identity as typed columns, step 2a
-- (ADR-0147 D17 option (a), owner decision 2026-11-21; ENG-2475).
-- cambrian:not-destructive: fills NULL identity and clock columns from each row's own source_ref and adds the retirement tables' identity columns; no stored value is changed or dropped.
--
-- 0078 added base_ref / source_revision_key to observations and events and filled new rows
-- through an insert trigger. This migration makes every row's identity parts complete and
-- verified, so 0080 can move the unique identity indexes and the retirement key onto them and
-- drop source_ref:
--
--   1. typed_row_identity_parts(ref) — domain.SplitTypedRowRef in SQL: the LAST "@r", a
--      canonical revision (1-9 digits, no leading zero, > 0), an optional non-empty
--      "#<source revision>", a lowercase 64-hex source revision as 32 bytes, anything else
--      as text; any other ref is a whole base. Output in the non-NULL form (revision 0, key
--      '', text '' for none) the retirement tables keep. 0080 drops it again.
--   2. 0068's clock backfill finished for rows it has not reached, and marked done (a fresh
--      database: marked done with nothing to do). Its Go walker
--      (postgres.PgTypedRowClockBackfill) then never touches a row again, which matters
--      because it parses source_ref and 0080 drops that column.
--   3. every typed row's base_ref and source_revision_key set from its source_ref where they
--      differ (rows 0078's background backfill never reached — when 0078 and this file ship
--      together, every row that existed before 0078 — and rows the 0078 trigger split
--      differently from the Go rule, whose regular expression could match an earlier "@r");
--      a revision-qualified row whose mapping_revision / source_revision clocks are NULL
--      (a writer that gave the ref but no clocks) gets them from the ref.
--   4. a verification pass that REFUSES the migration (nothing is written: the file runs in
--      one transaction) while any typed row's stored identity parts differ from its
--      source_ref's: a clock that contradicts the ref, a revision on a ref that is not
--      revision-qualified, a hex text that is not the key's. Such a row would change its
--      identity when source_ref is dropped; the refusal names counts and examples, and an
--      operator fixes or removes those rows (snapshot first) and boots again.
--   5. typed_row_retirements and typed_row_retirement_log gain the same identity columns
--      (NOT NULL, the non-NULL form, so the counted-read predicate stays one index probe),
--      filled from their source_ref. The log is append-only (0070's trigger); the fill is
--      a schema change, so the trigger is disabled for exactly that statement.
--
-- A single pass in the migration's transaction, not a background walker: 0080 needs every
-- row complete before the kernel serves, and on a database whose 0078 backfill finished it
-- rewrites no row (step 3 and the clock step match nothing). When 0078 ships in the same
-- release it rewrites every pre-0078 typed row once, at boot.
--
-- Rollback: ALTER TABLE typed_row_retirements DROP COLUMN base_ref, DROP COLUMN mapping_revision,
--   DROP COLUMN source_revision_key, DROP COLUMN source_revision_text; the same for
--   typed_row_retirement_log; DROP FUNCTION typed_row_identity_parts(text). The filled typed-row
--   columns are harmless to an older binary.

CREATE OR REPLACE FUNCTION typed_row_identity_parts(ref text,
	OUT base_ref text, OUT mapping_revision integer, OUT source_revision_key bytea, OUT source_revision_text text)
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
	tail    text;
	digits  text;
	srev    text;
	hashpos integer;
	baselen integer;
BEGIN
	base_ref := ref;
	mapping_revision := 0;
	source_revision_key := ''::bytea;
	source_revision_text := '';
	IF strpos(ref, '@r') = 0 THEN
		RETURN;
	END IF;
	-- Greedy: everything through the LAST "@r" (strings.LastIndex in Go).
	tail := regexp_replace(ref, '^.*@r', '');
	baselen := length(ref) - length(tail) - 2;
	IF baselen <= 0 THEN
		RETURN;
	END IF;
	hashpos := strpos(tail, '#');
	IF hashpos > 0 THEN
		digits := left(tail, hashpos - 1);
		srev := substr(tail, hashpos + 1);
		IF srev = '' THEN
			RETURN;
		END IF;
	ELSE
		digits := tail;
		srev := '';
	END IF;
	-- Canonical: what strconv.Itoa renders back (QualifySourceRef(parts) = ref).
	IF digits !~ '^[1-9][0-9]{0,8}$' THEN
		RETURN;
	END IF;
	base_ref := left(ref, baselen);
	mapping_revision := digits::integer;
	IF srev ~ '^[0-9a-f]{64}$' THEN
		source_revision_key := decode(srev, 'hex');
	ELSE
		source_revision_text := srev;
	END IF;
END $$;

-- 2. 0068's clocks, for rows its background walker has not reached (the same rule it applies).
UPDATE observations t SET
	mapping_revision = NULLIF(p.mapping_revision, 0),
	source_revision  = CASE WHEN p.mapping_revision > 0
		THEN COALESCE(encode(NULLIF(p.source_revision_key, ''::bytea), 'hex'), NULLIF(p.source_revision_text, '')) END,
	learned_at = (SELECT ev.ingested_at FROM evidence ev WHERE ev.id = t.evidence_id),
	clocks_backfill_pending = false
FROM observations o CROSS JOIN LATERAL typed_row_identity_parts(o.source_ref) p
WHERE o.clocks_backfill_pending AND t.id = o.id AND t.occurred_at = o.occurred_at;

UPDATE events t SET
	mapping_revision = NULLIF(p.mapping_revision, 0),
	source_revision  = CASE WHEN p.mapping_revision > 0
		THEN COALESCE(encode(NULLIF(p.source_revision_key, ''::bytea), 'hex'), NULLIF(p.source_revision_text, '')) END,
	learned_at = (SELECT ev.ingested_at FROM evidence ev WHERE ev.id = t.evidence_id),
	clocks_backfill_pending = false
FROM events o CROSS JOIN LATERAL typed_row_identity_parts(o.source_ref) p
WHERE o.clocks_backfill_pending AND t.id = o.id;

INSERT INTO typed_row_clock_backfill (table_name, done_at) VALUES ('observations', now()), ('events', now())
ON CONFLICT (table_name) DO UPDATE SET done_at = COALESCE(typed_row_clock_backfill.done_at, now()), updated_at = now();

-- 3. The identity parts, where they differ from the ref's.
UPDATE observations t SET
	base_ref = p.base_ref,
	source_revision_key = NULLIF(p.source_revision_key, ''::bytea),
	mapping_revision = COALESCE(t.mapping_revision, NULLIF(p.mapping_revision, 0)),
	source_revision = CASE WHEN t.source_revision IS NULL AND p.source_revision_text <> ''
		THEN p.source_revision_text ELSE t.source_revision END,
	identity_backfill_pending = false
FROM observations o CROSS JOIN LATERAL typed_row_identity_parts(o.source_ref) p
WHERE t.id = o.id AND t.occurred_at = o.occurred_at
  AND (o.identity_backfill_pending
	OR o.base_ref IS DISTINCT FROM p.base_ref
	OR o.source_revision_key IS DISTINCT FROM NULLIF(p.source_revision_key, ''::bytea)
	OR (o.mapping_revision IS NULL AND p.mapping_revision > 0)
	OR (o.source_revision IS NULL AND p.source_revision_text <> ''));

UPDATE events t SET
	base_ref = p.base_ref,
	source_revision_key = NULLIF(p.source_revision_key, ''::bytea),
	mapping_revision = COALESCE(t.mapping_revision, NULLIF(p.mapping_revision, 0)),
	source_revision = CASE WHEN t.source_revision IS NULL AND p.source_revision_text <> ''
		THEN p.source_revision_text ELSE t.source_revision END,
	identity_backfill_pending = false
FROM events o CROSS JOIN LATERAL typed_row_identity_parts(o.source_ref) p
WHERE t.id = o.id
  AND (o.identity_backfill_pending
	OR o.base_ref IS DISTINCT FROM p.base_ref
	OR o.source_revision_key IS DISTINCT FROM NULLIF(p.source_revision_key, ''::bytea)
	OR (o.mapping_revision IS NULL AND p.mapping_revision > 0)
	OR (o.source_revision IS NULL AND p.source_revision_text <> ''));

-- 4. Verification: every row's stored parts, in the non-NULL form the identity indexes use
-- (objects.IdentityRevision / IdentityKey / IdentityRevisionText), are its ref's.
DO $$
DECLARE
	bad_obs bigint;
	bad_ev  bigint;
	ex_obs  text;
	ex_ev   text;
BEGIN
	SELECT count(*), string_agg(ref, ', ') FILTER (WHERE rn <= 5) INTO bad_obs, ex_obs FROM (
		SELECT o.source_ref AS ref, row_number() OVER () AS rn
		FROM observations o CROSS JOIN LATERAL typed_row_identity_parts(o.source_ref) p
		WHERE o.base_ref IS DISTINCT FROM p.base_ref
		   OR COALESCE(o.mapping_revision, 0) <> p.mapping_revision
		   OR COALESCE(o.source_revision_key, ''::bytea) <> p.source_revision_key
		   OR (CASE WHEN o.source_revision_key IS NULL THEN COALESCE(o.source_revision, '') ELSE '' END) <> p.source_revision_text
		   OR (o.source_revision_key IS NOT NULL AND o.source_revision IS NOT NULL
			   AND o.source_revision <> encode(o.source_revision_key, 'hex'))) bad;
	SELECT count(*), string_agg(ref, ', ') FILTER (WHERE rn <= 5) INTO bad_ev, ex_ev FROM (
		SELECT o.source_ref AS ref, row_number() OVER () AS rn
		FROM events o CROSS JOIN LATERAL typed_row_identity_parts(o.source_ref) p
		WHERE o.base_ref IS DISTINCT FROM p.base_ref
		   OR COALESCE(o.mapping_revision, 0) <> p.mapping_revision
		   OR COALESCE(o.source_revision_key, ''::bytea) <> p.source_revision_key
		   OR (CASE WHEN o.source_revision_key IS NULL THEN COALESCE(o.source_revision, '') ELSE '' END) <> p.source_revision_text
		   OR (o.source_revision_key IS NOT NULL AND o.source_revision IS NOT NULL
			   AND o.source_revision <> encode(o.source_revision_key, 'hex'))) bad;
	IF bad_obs > 0 OR bad_ev > 0 THEN
		RAISE EXCEPTION 'ADR-0147 D17 (migration 0079): % observation and % event rows store identity columns that contradict their source_ref (observations e.g. [%]; events e.g. [%])',
			bad_obs, bad_ev, COALESCE(ex_obs, ''), COALESCE(ex_ev, '')
			USING HINT = 'Nothing was written. Their mapping_revision / source_revision clocks disagree with the revision-qualified ref, '
				|| 'or a ref that is not revision-qualified carries a revision; dropping source_ref (0080) would change their identity. '
				|| 'Take a snapshot, correct or remove those rows, and boot again.';
	END IF;
END $$;

-- 5. The retirement tables, keyed the same way from 0080 on.
ALTER TABLE typed_row_retirements ADD COLUMN IF NOT EXISTS base_ref TEXT;
ALTER TABLE typed_row_retirements ADD COLUMN IF NOT EXISTS mapping_revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE typed_row_retirements ADD COLUMN IF NOT EXISTS source_revision_key BYTEA NOT NULL DEFAULT ''::bytea;
ALTER TABLE typed_row_retirements ADD COLUMN IF NOT EXISTS source_revision_text TEXT NOT NULL DEFAULT '';
UPDATE typed_row_retirements r SET (base_ref, mapping_revision, source_revision_key, source_revision_text) =
	(SELECT p.base_ref, p.mapping_revision, p.source_revision_key, p.source_revision_text
	 FROM typed_row_identity_parts(r.source_ref) p)
WHERE r.base_ref IS NULL;

ALTER TABLE typed_row_retirement_log ADD COLUMN IF NOT EXISTS base_ref TEXT;
ALTER TABLE typed_row_retirement_log ADD COLUMN IF NOT EXISTS mapping_revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE typed_row_retirement_log ADD COLUMN IF NOT EXISTS source_revision_key BYTEA NOT NULL DEFAULT ''::bytea;
ALTER TABLE typed_row_retirement_log ADD COLUMN IF NOT EXISTS source_revision_text TEXT NOT NULL DEFAULT '';
ALTER TABLE typed_row_retirement_log DISABLE TRIGGER typed_row_retirement_log_no_update;
UPDATE typed_row_retirement_log l SET (base_ref, mapping_revision, source_revision_key, source_revision_text) =
	(SELECT p.base_ref, p.mapping_revision, p.source_revision_key, p.source_revision_text
	 FROM typed_row_identity_parts(l.source_ref) p)
WHERE l.base_ref IS NULL;
ALTER TABLE typed_row_retirement_log ENABLE TRIGGER typed_row_retirement_log_no_update;
