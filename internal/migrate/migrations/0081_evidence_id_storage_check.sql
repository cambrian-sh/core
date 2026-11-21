-- 0081_evidence_id_storage_check.sql — evidence ids as uuid, evidence digests as bytea, step 3a
-- (ADR-0147 D17 option (a), owner decision 2026-11-21; ENG-2476).
-- cambrian:not-destructive: adds helper functions and two nullable bytea columns on evidence and fills them from the hex text, which stays; no stored value is changed or dropped.
--
-- Evidence ids are "ev_<uuid>" text today (39 B in every typed row, link, outbox item and
-- index entry). From 0082 on the database stores the uuid alone (16 B) and every SQL site
-- renders "ev_" || id::text on the way out and strips the prefix on the way in
-- (domain.EvidenceStorageKey, objects.EvidenceIDSQL). Evidence content_hash and
-- source_revision, lowercase 64-hex SHA-256 digests in practice, are stored as their
-- 32 bytes (content_hash_key, source_revision_key) with the text column kept for any other
-- string (an ADR-0162 change id, a test hash) — domain.SplitEvidenceDigest.
--
-- This file changes nothing a reader sees:
--
--   1. evidence_id_key(text) → uuid: the uuid of "ev_<canonical lowercase uuid>", NULL for
--      anything else (domain.EvidenceStorageKey in SQL). It stays: read filters strip the
--      prefix through it (col = evidence_id_key($n): an id without a storage form names no
--      row and matches nothing), and text columns that hold an evidence id among other
--      values (typed_row_retirement_log.retired_by names a tombstone evidence or
--      "mapping_revision:<n>") compare through it. Writers bind the Go-side key instead, so
--      a malformed id is an error, never a silent NULL.
--   2. evidence_id_keys(text[]) → uuid[]: the same per element, order kept, elements without
--      a storage form dropped; read filters use it for id lists (col = ANY(evidence_id_keys(
--      $n::text[]))), and 0082 converts links.supporting_evidence through it (ALTER … USING
--      admits no subquery; the report below guarantees no element is dropped there but '').
--   3. evidence_id_form_violations(): the D17 precondition, a report of every stored evidence
--      id that is not "ev_<uuid>": evidence.id (every foreign key to it, core's and plugin
--      lanes', holds only its values), and the columns that hold evidence ids without a
--      foreign key — evidence.derived_from, observations.evidence_id (partitioned, no FK)
--      and the elements of links.supporting_evidence ('' counts as none). Ids are minted only
--      as "ev_" + uuid (postgres.insertEvidence → domain.NewEvidenceID); a caller-supplied id
--      of another form can exist only from tests or hand-written rows. Such ids are NEVER
--      rewritten: this migration REFUSES (nothing is written — one transaction) and names
--      counts and examples; an operator removes or fixes those rows (snapshot first) and boots
--      again. 0082 runs the report again and drops it.
--   4. evidence.content_hash_key / source_revision_key (BYTEA, nullable here) filled from
--      the lowercase 64-hex text. Rerunnable: only rows whose key is still NULL are touched.
--
-- Rollback: DROP the three functions and the two columns (0082 drops the report; the other two
-- functions stay).

CREATE OR REPLACE FUNCTION evidence_id_key(v text) RETURNS uuid
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $f$
	SELECT CASE WHEN v ~ '^ev_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
		THEN substr(v, 4)::uuid END
$f$;

CREATE OR REPLACE FUNCTION evidence_id_keys(v text[]) RETURNS uuid[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $f$
	SELECT COALESCE(array_agg(evidence_id_key(x) ORDER BY n), '{}'::uuid[])
	FROM unnest(v) WITH ORDINALITY AS t(x, n)
	WHERE evidence_id_key(x) IS NOT NULL
$f$;

CREATE OR REPLACE FUNCTION evidence_id_form_violations()
RETURNS TABLE (holder text, bad bigint, examples text)
LANGUAGE sql STABLE AS $f$
	SELECT 'evidence.id', count(*), string_agg(v, ', ') FILTER (WHERE rn <= 5)
	FROM (SELECT id AS v, row_number() OVER () AS rn FROM evidence
		WHERE evidence_id_key(id) IS NULL) b
	HAVING count(*) > 0
	UNION ALL
	SELECT 'evidence.derived_from', count(*), string_agg(v, ', ') FILTER (WHERE rn <= 5)
	FROM (SELECT derived_from AS v, row_number() OVER () AS rn FROM evidence
		WHERE derived_from <> '' AND evidence_id_key(derived_from) IS NULL) b
	HAVING count(*) > 0
	UNION ALL
	SELECT 'observations.evidence_id', count(*), string_agg(v, ', ') FILTER (WHERE rn <= 5)
	FROM (SELECT evidence_id AS v, row_number() OVER () AS rn FROM observations
		WHERE evidence_id <> '' AND evidence_id_key(evidence_id) IS NULL) b
	HAVING count(*) > 0
	UNION ALL
	SELECT 'links.supporting_evidence', count(*), string_agg(v, ', ') FILTER (WHERE rn <= 5)
	FROM (SELECT s.v, row_number() OVER () AS rn FROM links l CROSS JOIN LATERAL unnest(l.supporting_evidence) AS s(v)
		WHERE s.v <> '' AND evidence_id_key(s.v) IS NULL) b
	HAVING count(*) > 0
$f$;

DO $$
DECLARE
	report text;
BEGIN
	SELECT string_agg(format('%s: %s (e.g. %s)', holder, bad, examples), '; ') INTO report
	FROM evidence_id_form_violations();
	IF report IS NOT NULL THEN
		RAISE EXCEPTION 'ADR-0147 D17 (migration 0081): evidence ids that are not ev_<uuid> are stored — %', report
			USING HINT = 'Nothing was written. Evidence ids are stored as uuid from migration 0082 on and are never rewritten; '
				|| 'only ev_<lowercase uuid> has a storage form. Take a snapshot, remove or correct those rows '
				|| '(and the rows that cite them), and boot again.';
	END IF;
END $$;

ALTER TABLE evidence ADD COLUMN IF NOT EXISTS content_hash_key BYTEA;
ALTER TABLE evidence ADD COLUMN IF NOT EXISTS source_revision_key BYTEA;

UPDATE evidence SET
	content_hash_key = CASE WHEN content_hash ~ '^[0-9a-f]{64}$' THEN decode(content_hash, 'hex') ELSE ''::bytea END,
	source_revision_key = CASE WHEN source_revision ~ '^[0-9a-f]{64}$' THEN decode(source_revision, 'hex') ELSE ''::bytea END
WHERE content_hash_key IS NULL OR source_revision_key IS NULL;
