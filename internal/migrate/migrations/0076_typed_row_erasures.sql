-- 0076_typed_row_erasures.sql — the content-free trace an erased typed row leaves, so as-of
-- answers report erased inputs as erased (ADR-0161 D12; ENG-2336, M1-T12).
-- cambrian:not-destructive: one new table; nothing existing is changed or dropped.
-- ADDITIVE: older binaries never read or write it. IDEMPOTENT (IF NOT EXISTS).
-- Rollback: DROP TABLE IF EXISTS typed_row_erasures;
--
-- typed_row_erasures: one row per (erased observation or event, entity it described), written by
-- the ADR-0137 erase transaction before the row goes. It keeps NO erased data — no value, no
-- source_ref, no evidence id: the entity id, the property (an observation's predicate, an
-- event's type: schema), the row kind, its source and mapping revision, the clocks that decide
-- whether a history view admitted it at T (applied_at, learned_at), the classification the row
-- was fenced by (so the report is shown only to a reader who could have seen the row) and the
-- erasure's request id and time. An as-of read reports the entries its view admits at T
-- (domain.ObjectView.ErasedInputs): the answer is exact except there.

CREATE TABLE IF NOT EXISTS typed_row_erasures (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id       TEXT NOT NULL,
    namespace_id     TEXT NOT NULL,
    entity_id        TEXT NOT NULL,
    row_kind         TEXT NOT NULL,
    property         TEXT NOT NULL,
    source           TEXT NOT NULL DEFAULT '',
    mapping_revision INTEGER,
    applied_at       TIMESTAMPTZ NOT NULL,
    learned_at       TIMESTAMPTZ NOT NULL,
    tags             TEXT[] NOT NULL DEFAULT '{}',
    parties          TEXT[] NOT NULL DEFAULT '{}',
    row_tags         TEXT[] NOT NULL DEFAULT '{}',
    erased_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_typed_row_erasures_entity
    ON typed_row_erasures (namespace_id, entity_id, applied_at);
