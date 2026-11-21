-- 0086_knowledge_citations_and_batches.sql — span citations on knowledge items and batch reviews of the
-- knowledge-commit bridge (ADR-0166 D2, D3, D10; ENG-2386).
-- cambrian:not-destructive: adds two tables; no existing row is changed or dropped.
-- ADDITIVE: an older binary never reads or writes them.
--
-- knowledge_item_citations: the spans a knowledge item stands on — each an evidence row and a span
-- reference inside it ("PFMEA!B7:B9"), in the order the item lists them. A child of the item like
-- statement_values (deleted with it). Every cited evidence id joins the ADR-0137 erasure cascade
-- (ADR-0166 D11), so the evidence column is indexed.
--
-- knowledge_commit_batches: one review of one knowledge set (keep / fix / reject per candidate), recorded
-- before its single approval is raised, because approval arguments are not persisted and the handler
-- reads the decisions after a restart. At most one review of a set is pending at a time.

CREATE TABLE IF NOT EXISTS knowledge_item_citations (
	item_id     TEXT NOT NULL REFERENCES knowledge_items(id) ON DELETE CASCADE,
	ord         INT NOT NULL,
	evidence_id UUID NOT NULL,
	span        TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (item_id, ord)
);
CREATE INDEX IF NOT EXISTS idx_knowledge_item_citations_evidence ON knowledge_item_citations (evidence_id);

CREATE TABLE IF NOT EXISTS knowledge_commit_batches (
	id                   TEXT PRIMARY KEY,
	namespace_id         TEXT NOT NULL,
	set_id               TEXT NOT NULL,
	decisions            JSONB NOT NULL,
	classification_floor TEXT[] NOT NULL DEFAULT '{}',
	requested_by         TEXT NOT NULL,
	approval_id          TEXT NOT NULL DEFAULT '',
	state                TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'applied', 'failed')),
	detail               TEXT NOT NULL DEFAULT '',
	created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_knowledge_commit_batches_pending
	ON knowledge_commit_batches (namespace_id, set_id) WHERE state = 'pending';
