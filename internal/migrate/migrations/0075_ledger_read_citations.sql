-- 0075_ledger_read_citations.sql — as-of citations on the run ledger and the
-- "inputs repaired" mark (ADR-0161 D10; ENG-2335, M1-T11).
-- cambrian:not-destructive: adds nullable columns and one new table; no row is changed or dropped.
-- ADDITIVE: older binaries never read or write them. IDEMPOTENT (IF NOT EXISTS).
-- Rollback: DROP TABLE IF EXISTS ledger_cited_revisions;
--   ALTER TABLE ledger_entries DROP COLUMN citations, DROP COLUMN inputs_repaired_at,
--   DROP COLUMN inputs_repaired_by;
--
-- ledger_entries.citations: the object reads an entry was built from (domain.LedgerReadCitation:
-- read, namespace, as_of, view, bound, entity ids), as the producer collected them.
-- ledger_entries.inputs_repaired_at / _by: set once, by the event store's superseded
-- retirement (a mapping repair), when a revision the entry cites was replaced.
--
-- ledger_cited_revisions: the (source, mapping revision) pairs each citation's inputs were
-- written by — those the answer stated plus those of the cited objects' rows that existed
-- when the entry was stored — keyed for the repair's lookup by (namespace, source, revision).
-- Deleted with the entry (retention purge, scratch cleanup, ADR-0137 erasure): ON DELETE CASCADE.

ALTER TABLE ledger_entries ADD COLUMN IF NOT EXISTS citations JSONB;
ALTER TABLE ledger_entries ADD COLUMN IF NOT EXISTS inputs_repaired_at TIMESTAMPTZ;
ALTER TABLE ledger_entries ADD COLUMN IF NOT EXISTS inputs_repaired_by TEXT;

CREATE TABLE IF NOT EXISTS ledger_cited_revisions (
    entry_id         TEXT NOT NULL REFERENCES ledger_entries(id) ON DELETE CASCADE,
    citation         INTEGER NOT NULL,
    namespace_id     TEXT NOT NULL,
    source           TEXT NOT NULL,
    mapping_revision INTEGER NOT NULL,
    PRIMARY KEY (entry_id, citation, namespace_id, source, mapping_revision)
);

CREATE INDEX IF NOT EXISTS idx_ledger_cited_revisions_revision
    ON ledger_cited_revisions (namespace_id, source, mapping_revision);
