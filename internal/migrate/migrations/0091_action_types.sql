-- cambrian:not-destructive: adds a new append-only table; no existing row is changed or removed
-- 0091_action_types.sql — declared action types (ADR-0169 D1, D13; ENG-2609).
--
-- One row per (namespace, action type id, version): a company's declared
-- business contract for one action, validated by domain.ActionType.Validate
-- before it is written (internal/infrastructure/postgres/action_type_store.go).
--
--   body         the declaration as JSON (domain.ActionType's canonical form). JSON, not
--                JSONB: the text is kept as written, so a parameter schema reads back
--                byte for byte and its hash stays the declared one.
--   body_sha256  the hash of the canonical body; a second declaration of the
--                same version with a different hash is refused by the adapter
--                (a declared version never changes; a change is a new version).
--   author       the operator, approver or package installer that declared it.
--   pack         the `<package id>@<version>` it was installed from (ADR-0172
--                D2, D11), the same shape as ontology_declarations.pack; NULL
--                when not from a package.
--
-- Append-only like ontology_declarations (0040): every ActionRecord names the
-- (id, version) it ran under, so a version is never rewritten or removed —
-- removing a package keeps the versions it declared and their provenance.
--
-- Older binaries never read the table.
-- IDEMPOTENT. Rollback: DROP TABLE action_types; DROP FUNCTION action_types_append_only();

CREATE TABLE IF NOT EXISTS action_types (
    namespace_id TEXT        NOT NULL,
    type_id      TEXT        NOT NULL,
    version      INTEGER     NOT NULL,
    body         JSON        NOT NULL,
    body_sha256  TEXT        NOT NULL,
    author       TEXT        NOT NULL,
    pack         TEXT,
    declared_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (namespace_id, type_id, version),
    CONSTRAINT action_types_version_positive CHECK (version > 0),
    -- The same shape domain.ParsePackRef accepts (0089).
    CONSTRAINT action_types_pack_format
        CHECK (pack IS NULL OR pack ~ '^[a-z0-9][a-z0-9._-]{0,127}@[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$')
);

CREATE INDEX IF NOT EXISTS idx_action_types_pack
    ON action_types (pack) WHERE pack IS NOT NULL;

CREATE OR REPLACE FUNCTION action_types_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'action_types is append-only (ADR-0169 D1: a declared version never changes)';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_action_types_append_only ON action_types;
CREATE TRIGGER trg_action_types_append_only BEFORE UPDATE OR DELETE ON action_types
    FOR EACH ROW EXECUTE FUNCTION action_types_append_only();
