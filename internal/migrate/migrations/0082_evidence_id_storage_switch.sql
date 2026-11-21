-- 0082_evidence_id_storage_switch.sql — evidence ids as uuid, evidence digests as bytea, step 3b
-- (ADR-0147 D17 option (a), owner decision 2026-11-21; ENG-2476).
-- cambrian:destructive
-- DESTRUCTIVE: rewrites evidence.id and every evidence-id column from "ev_<uuid>" text to
-- uuid (ALTER … TYPE), links.supporting_evidence to uuid[], and clears the hex text of
-- evidence content_hash / source_revision where 0081 stored the digest's bytes. The runner
-- snapshots a database with history first (AGENTS.md §2.8, migrate/destructive.go).
--
-- 0081 verified that every stored evidence id is "ev_<canonical lowercase uuid>"; this file
-- runs that report again (a binary of the previous release may have written in between)
-- and refuses the same way. Then, in one transaction:
--
--   1. every view that reads a table whose evidence-id column changes type is saved
--      (pg_get_viewdef) and dropped — a column a view reads cannot change type — and is
--      recreated at the end from the saved text (premium's ingress_studio_projections view
--      over ingress_studio_projection_sets is one; core names no plugin object, the set is
--      read from the catalog).
--   2. every foreign key that references evidence(id) — core's (evidence.revises_id,
--      evidence_outbox, knowledge_items, events, entities.first_seen_evidence, links) and any
--      plugin lane's (premium's ingress_studio_* tables) — is saved (pg_get_constraintdef),
--      dropped, its column converted to uuid with substr(col, 4)::uuid, and re-added as it
--      was. A constraint inherited by a partition is handled through its parent.
--   3. the evidence-id columns without a foreign key: evidence.id, evidence.derived_from,
--      observations.evidence_id ('' becomes NULL — every reader renders NULL as '' as
--      before), links.supporting_evidence (uuid[] through evidence_id_keys; its default and
--      its partial GIN index are recreated for the new type).
--   4. evidence content_hash_key / source_revision_key become NOT NULL DEFAULT '' (empty =
--      no digest), the text keeps only non-digest strings, and the replay key
--      evidence_source_revision_unique is re-created on (namespace_id, source_id, source_key,
--      source_revision_key, source_revision) under the same name, so the writers'
--      ON CONFLICT ON CONSTRAINT target is unchanged.
--
-- Columns that hold an evidence id beside other values or an '' sentinel stay text in the
-- external form: typed_row_retirements / _log.retired_by, conformance_evaluations.evidence_id
-- (part of a unique index, '' = none), and plugin columns without a foreign key (premium's
-- identity_producer_alias_keys.evidence_id, ingress_studio_repairs cursors). They compare to
-- a uuid column through evidence_id_key() or a rendered "ev_" || id::text.
--
-- Rollback (when a snapshot restore is not wanted): the reverse ALTER … TYPE text USING
-- 'ev_' || col::text over the same columns (foreign keys dropped and re-added the same way),
-- supporting_evidence through an array map, content_hash = encode(content_hash_key, 'hex')
-- and source_revision likewise where the key is non-empty, and the 0011 constraint — lossless
-- by the verification.

DO $$
DECLARE
	report text;
BEGIN
	SELECT string_agg(format('%s: %s (e.g. %s)', holder, bad, examples), '; ') INTO report
	FROM evidence_id_form_violations();
	IF report IS NOT NULL THEN
		RAISE EXCEPTION 'ADR-0147 D17 (migration 0082): evidence ids that are not ev_<uuid> are stored — %', report
			USING HINT = 'Nothing was written. Take a snapshot, remove or correct those rows (and the rows that cite them), and boot again.';
	END IF;
END $$;

-- The foreign keys that reference evidence(id), and the tables whose type changes.
CREATE TEMP TABLE evidence_id_fks ON COMMIT DROP AS
SELECT c.conrelid::regclass AS tbl, c.conname, pg_get_constraintdef(c.oid) AS def, a.attname AS col
FROM pg_constraint c
JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = c.conkey[1]
WHERE c.contype = 'f' AND c.confrelid = 'evidence'::regclass AND c.conparentid = 0
	AND cardinality(c.conkey) = 1;

CREATE TEMP TABLE evidence_id_tables ON COMMIT DROP AS
SELECT DISTINCT tbl::oid AS oid FROM evidence_id_fks
UNION SELECT 'evidence'::regclass::oid
UNION SELECT 'observations'::regclass::oid
UNION SELECT 'links'::regclass::oid;

-- 1. Views over those tables: saved, dropped, recreated at the end.
CREATE TEMP TABLE evidence_id_views ON COMMIT DROP AS
SELECT DISTINCT v.oid::regclass::text AS name, pg_get_viewdef(v.oid) AS def
FROM pg_depend d
JOIN pg_rewrite rw ON rw.oid = d.objid
JOIN pg_class v ON v.oid = rw.ev_class
WHERE d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass
	AND d.refobjid IN (SELECT oid FROM evidence_id_tables)
	AND v.oid <> d.refobjid AND v.relkind = 'v';

DO $$
DECLARE
	r record;
BEGIN
	FOR r IN SELECT name FROM evidence_id_views LOOP
		EXECUTE format('DROP VIEW IF EXISTS %s', r.name);
	END LOOP;
	-- 2. Foreign keys dropped, so the referenced and referencing columns can change together.
	FOR r IN SELECT tbl, conname FROM evidence_id_fks LOOP
		EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', r.tbl, r.conname);
	END LOOP;
END $$;

-- 3. The columns.
ALTER TABLE evidence
	ALTER COLUMN id TYPE uuid USING substr(id, 4)::uuid,
	ALTER COLUMN revises_id TYPE uuid USING substr(NULLIF(revises_id, ''), 4)::uuid,
	ALTER COLUMN derived_from TYPE uuid USING substr(NULLIF(derived_from, ''), 4)::uuid;

DO $$
DECLARE
	r record;
BEGIN
	FOR r IN SELECT DISTINCT tbl, col FROM evidence_id_fks WHERE NOT (tbl = 'evidence'::regclass AND col = 'revises_id') LOOP
		EXECUTE format('ALTER TABLE %s ALTER COLUMN %I TYPE uuid USING substr(NULLIF(%I, ''''), 4)::uuid',
			r.tbl, r.col, r.col);
	END LOOP;
END $$;

ALTER TABLE observations
	ALTER COLUMN evidence_id TYPE uuid USING substr(NULLIF(evidence_id, ''), 4)::uuid;

DROP INDEX IF EXISTS idx_links_supporting_evidence;
ALTER TABLE links ALTER COLUMN supporting_evidence DROP DEFAULT;
ALTER TABLE links
	ALTER COLUMN supporting_evidence TYPE uuid[] USING evidence_id_keys(supporting_evidence);
ALTER TABLE links ALTER COLUMN supporting_evidence SET DEFAULT '{}'::uuid[];
CREATE INDEX IF NOT EXISTS idx_links_supporting_evidence
	ON links USING GIN (supporting_evidence)
	WHERE supporting_evidence <> '{}'::uuid[];

DO $$
DECLARE
	r record;
BEGIN
	FOR r IN SELECT tbl, conname, def FROM evidence_id_fks LOOP
		EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s', r.tbl, r.conname, r.def);
	END LOOP;
	FOR r IN SELECT name, def FROM evidence_id_views LOOP
		EXECUTE format('CREATE VIEW %s AS %s', r.name, r.def);
	END LOOP;
END $$;

-- 4. Evidence digests: bytes when a digest, text otherwise. The 0011 replay key goes first:
-- clearing a digest revision to '' under (namespace_id, source_id, source_key, source_revision)
-- collides with a delivery of the same key that has no revision ('' already), which the new
-- key (with source_revision_key) keeps apart.
ALTER TABLE evidence DROP CONSTRAINT IF EXISTS evidence_source_revision_unique;
UPDATE evidence SET
	content_hash_key = CASE WHEN content_hash ~ '^[0-9a-f]{64}$' THEN decode(content_hash, 'hex') ELSE ''::bytea END
WHERE content_hash_key IS NULL;
UPDATE evidence SET
	source_revision_key = CASE WHEN source_revision ~ '^[0-9a-f]{64}$' THEN decode(source_revision, 'hex') ELSE ''::bytea END
WHERE source_revision_key IS NULL;
UPDATE evidence SET content_hash = '' WHERE octet_length(content_hash_key) > 0 AND content_hash <> '';
UPDATE evidence SET source_revision = '' WHERE octet_length(source_revision_key) > 0 AND source_revision <> '';
ALTER TABLE evidence
	ALTER COLUMN content_hash_key SET DEFAULT ''::bytea,
	ALTER COLUMN content_hash_key SET NOT NULL,
	ALTER COLUMN source_revision_key SET DEFAULT ''::bytea,
	ALTER COLUMN source_revision_key SET NOT NULL,
	ALTER COLUMN content_hash SET DEFAULT '';
ALTER TABLE evidence ADD CONSTRAINT evidence_source_revision_unique
	UNIQUE (namespace_id, source_id, source_key, source_revision_key, source_revision);

DROP FUNCTION IF EXISTS evidence_id_form_violations();
