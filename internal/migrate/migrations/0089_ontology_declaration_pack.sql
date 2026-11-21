-- 0089_ontology_declaration_pack.sql — package provenance on ontology declarations (ADR-0172 D11, ENG-2559).
-- cambrian:not-destructive: adds one nullable column, its check and an index; no existing row is changed.
-- ADDITIVE: an older binary never reads or writes the column; its inserts leave it NULL.
--
-- pack is the `<package id>@<version>` a declarations version was installed from (ADR-0172 D2, D3).
-- NULL = not from a package: a boot base row, an operator's change or an approved agent draft.
-- ontology_declarations stays append-only (0040), so removing a package never removes or rewrites
-- a row: the declarations it installed keep their provenance. Rows validated against a version
-- (decl_version on knowledge_items, events, observations, links, the change outbox) reach the
-- package through that version; they carry no copy that could disagree.
--
-- ALTER TABLE ... ADD COLUMN fires no row trigger, so the append-only trigger does not refuse it.
-- IDEMPOTENT. Rollback: DROP INDEX IF EXISTS idx_ontology_declarations_pack;
--   ALTER TABLE ontology_declarations DROP CONSTRAINT IF EXISTS ontology_declarations_pack_format;
--   ALTER TABLE ontology_declarations DROP COLUMN IF EXISTS pack;

ALTER TABLE ontology_declarations ADD COLUMN IF NOT EXISTS pack TEXT;

DO $$
BEGIN
    -- conrelid, not the name alone: a test's scratch schema has its own table (pgscratch).
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ontology_declarations_pack_format'
                   AND conrelid = 'ontology_declarations'::regclass) THEN
        -- The same shape domain.ParsePackRef accepts.
        ALTER TABLE ontology_declarations ADD CONSTRAINT ontology_declarations_pack_format
            CHECK (pack IS NULL OR pack ~ '^[a-z0-9][a-z0-9._-]{0,127}@[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$');
    END IF;
END
$$;

CREATE INDEX IF NOT EXISTS idx_ontology_declarations_pack
    ON ontology_declarations (pack, version) WHERE pack IS NOT NULL;
