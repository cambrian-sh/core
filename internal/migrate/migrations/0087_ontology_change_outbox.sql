-- 0087_ontology_change_outbox.sql — the ontology change event outbox (ADR-0168 D1, ENG-2513).
-- cambrian:not-destructive: adds one table; no existing row is changed or dropped.
-- ADDITIVE: an older binary never reads or writes it.
--
-- Every evidence-backed write (typed rows from ingest, committed knowledge, an approval resolution,
-- an action record transition) inserts one row per object it changed, IN ITS OWN TRANSACTION, so a
-- rolled-back write leaves no event and a committed one exactly one. The relay
-- (internal/ontologyevents) delivers rows in id order to the reactive engine's durable intake and
-- deletes each delivered row in the same transaction: the table holds only what is still pending.
--
-- event_key is the event's deterministic identity (the writer's natural key plus the object,
-- AGENTS.md §2.6): a retried write inserts nothing. The row names what changed, never values, and
-- carries no evidence id (the erasure cascade has nothing to find here).

CREATE TABLE IF NOT EXISTS ontology_change_outbox (
	id                 BIGSERIAL PRIMARY KEY,
	event_key          TEXT NOT NULL UNIQUE,
	namespace_id       TEXT NOT NULL,
	object_id          TEXT NOT NULL,
	kind               TEXT NOT NULL,
	changed_properties TEXT[] NOT NULL DEFAULT '{}',
	logical_source     TEXT NOT NULL,
	origin             TEXT NOT NULL CHECK (origin IN ('live', 'fill', 'repair')),
	event_time         TIMESTAMPTZ NOT NULL,
	learned_at         TIMESTAMPTZ NOT NULL,
	decl_version       BIGINT NOT NULL DEFAULT 0,
	created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
