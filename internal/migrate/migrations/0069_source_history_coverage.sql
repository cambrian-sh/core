-- 0069_source_history_coverage.sql — the source history coverage store (ADR-0161 D7;
-- ENG-2326, M1-T13).
-- cambrian:not-destructive: one new table; nothing existing is changed or dropped.
-- ADDITIVE: older binaries never read or write it.
--
-- For every (source, kind, property) a mapping writes, how much of the property's past
-- the source keeps: kept · kept (log-recorded changes) · overwritten · partial_from
-- <date> · unknown, with the connection date from which Cambrian observed it. Premium
-- drafts the value from the connector; a person confirms it before the mapping
-- activates. The draft and the confirmation sit side by side:
--
--   coverage      the ADR-0161 D7 value (validated by domain.HistoryCoverage.Valid)
--   connected_at  the connection date: observed history starts here
--   known_gaps    what the coverage does not see ('' = none known)
--   drafted_by    the drafter (a connector, or the studio's mapping drafter)
--   confirmed_*   the PERSON who confirmed this exact value ('' / NULL = drafted only);
--                 a re-draft that changes coverage, connected_at or known_gaps clears it
--
-- kind '' = the mapping does not name the kind (entity ids taken verbatim).
--
-- IDEMPOTENT (IF NOT EXISTS). Rollback: DROP TABLE IF EXISTS source_history_coverage;

CREATE TABLE IF NOT EXISTS source_history_coverage (
    source_id           TEXT NOT NULL,
    kind                TEXT NOT NULL DEFAULT '',
    property            TEXT NOT NULL,
    coverage            TEXT NOT NULL,
    connected_at        TIMESTAMPTZ NOT NULL,
    known_gaps          TEXT NOT NULL DEFAULT '',
    drafted_by          TEXT NOT NULL DEFAULT '',
    drafted_at          TIMESTAMPTZ NOT NULL,
    confirmed_by        TEXT NOT NULL DEFAULT '',
    confirmed_by_kind   TEXT NOT NULL DEFAULT '',
    confirmed_at        TIMESTAMPTZ,
    PRIMARY KEY (source_id, kind, property)
);
